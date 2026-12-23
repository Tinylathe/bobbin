package main

// On Windows, Bobbin fetches the programs it needs by itself the first time it starts, each from its
// own project's releases on GitHub, and later keeps that yt-dlp up to date.

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// source is one program and where it comes from.
type source struct {
	name, task string // as the page shows them
	folder     string // Bobbin's copy lives in <folder>-<version>
	program    string // the file to run
	problem    string // the code of the problem that this program solves

	repo, tag, file string
	version, sha256 string // both empty for yt-dlp: the newest release is found when it is needed
	size            int64  // bytes to download

	// keep gives a file in the archive its name in our folder. "" leaves it out.
	keep func(name string) string
}

// windowsSources lists what Bobbin fetches. FFmpeg and Deno are fixed versions whose checksums are
// part of Bobbin. YouTube changes too often for that to work for yt-dlp: its newest release is used,
// checked against the checksums published with it.
func windowsSources() []source {
	return []source{
		{
			name: "yt-dlp", task: "Reads the video from YouTube", folder: "yt-dlp", program: "yt-dlp.exe", problem: "no_ytdlp",
			repo: "yt-dlp/yt-dlp", file: "yt-dlp_win.zip", size: 23971608,
			keep: func(name string) string { return name },
		},
		{
			// One of the two Windows builds that ffmpeg.org links to.
			name: "FFmpeg", task: "Makes the MP4 or MP3 file", folder: "ffmpeg", program: "ffmpeg.exe", problem: "no_ffmpeg",
			repo: "GyanD/codexffmpeg", tag: "9.1", file: "ffmpeg-9.1-essentials_build.zip", version: "9.1", size: 119467219,
			sha256: "b9bbbb3acece000cbeec994f856649354e52c773807841e78908374b24d658fd",
			keep: func(name string) string {
				_, inside, _ := strings.Cut(name, "/") // everything is in one folder
				switch inside {
				case "bin/ffmpeg.exe", "bin/ffprobe.exe", "LICENSE":
					return path.Base(inside)
				}
				return ""
			},
		},
		{
			name: "Deno", task: "Runs the script YouTube’s player needs", folder: "deno", program: "deno.exe", problem: "js_runtime",
			repo: "denoland/deno", tag: "v2.9.10", file: "deno-x86_64-pc-windows-msvc.zip", version: "2.9.10", size: 44231544,
			sha256: "a450f28de01bcad49005eb4a1963883e871c19a0a1f642292882e5d079f3482d",
			keep:   func(name string) string { return name },
		},
	}
}

const (
	setupChecking = "checking" // looking at what is installed
	setupFetching = "fetching"
	setupFailed   = "failed"
	setupDone     = "done"
)

type setupItem struct {
	Name  string `json:"name"`
	Task  string `json:"task"`
	State string `json:"state"` // waiting, downloading, unpacking or ready

	got, size int64
}

// setupView is what the page shows while Bobbin gets itself ready.
type setupView struct {
	State   string      `json:"state"`
	Percent int         `json:"percent"`
	Got     int64       `json:"got"`
	Total   int64       `json:"total"`
	Items   []setupItem `json:"items"`
	Error   *Problem    `json:"error,omitempty"`
}

// toolbox knows which programs Bobbin works with. They can change while it runs.
type toolbox struct {
	cfg     Config
	log     *log.Logger
	sources []source
	web     fetcher

	mu    sync.Mutex
	tools Tools
	state string
	items []setupItem
	err   *Problem

	ctx     context.Context
	cancel  context.CancelFunc
	running bool
	wg      sync.WaitGroup
}

func newToolbox(cfg Config, logger *log.Logger) *toolbox {
	b := &toolbox{cfg: cfg, log: logger, state: setupChecking, web: newFetcher()}
	if cfg.Setup {
		b.sources = windowsSources()
	}
	return b
}

// Tools returns the programs in use right now.
func (b *toolbox) Tools() Tools {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tools
}

// unready says why downloads cannot start, or nil when they can.
func (b *toolbox) unready() *Problem {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.state == setupChecking || b.state == setupFetching:
		return problem("setting_up")
	case b.tools.YTDLP == "":
		return problem("no_ytdlp")
	case b.tools.FFmpeg == "":
		return problem("no_ffmpeg")
	}
	return nil
}

func (b *toolbox) view() setupView {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := setupView{State: b.state, Items: slices.Clone(b.items), Error: b.err}
	for _, it := range b.items {
		v.Got += it.got
		v.Total += it.size
	}
	if v.Total > 0 {
		v.Percent = int(v.Got * 100 / v.Total)
	}
	return v
}

// start gets the programs ready in the background, so that the page can show how far it is.
func (b *toolbox) start(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ctx, b.cancel = context.WithCancel(ctx)
	b.launch()
}

// retry has another go after a failure.
func (b *toolbox) retry() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == setupFailed && !b.running && b.ctx != nil {
		b.state, b.err = setupChecking, nil
		b.launch()
	}
}

func (b *toolbox) launch() {
	b.running = true
	b.wg.Go(func() {
		b.run(b.ctx)
		b.mu.Lock()
		b.running = false
		b.mu.Unlock()
	})
}

// stop ends a set-up that is still running.
func (b *toolbox) stop() {
	b.mu.Lock()
	if b.cancel != nil {
		b.cancel()
	}
	b.mu.Unlock()
	b.wg.Wait()
}

func (b *toolbox) run(ctx context.Context) {
	tools := b.look(ctx)
	missing := b.missing(tools)
	if len(missing) > 0 {
		var p *Problem
		if tools, p = b.fetchMissing(ctx, missing); ctx.Err() != nil {
			return
		}
		b.settle(tools, p)
		return
	}
	b.settle(tools, nil)
	b.freshen(ctx, tools)
}

func (b *toolbox) settle(tools Tools, p *Problem) {
	b.mu.Lock()
	b.tools, b.err, b.state = tools, p, setupDone
	if p != nil {
		b.state = setupFailed
	}
	b.mu.Unlock()
	if p != nil {
		b.log.Printf("warning: %s %s %s", p.Message, p.Hint, p.Details)
		return
	}
	for _, p := range tools.Problems() {
		b.log.Printf("warning: %s %s", p.Message, p.Hint)
	}
	if tools.Ready() {
		b.log.Printf("ready, with yt-dlp %s, FFmpeg %s and %s", tools.YTDLPVersion, tools.FFmpegVersion, tools.JSVersion)
	}
}

// managed lists the programs Bobbin may fetch: those the settings do not name a path for.
func (b *toolbox) managed() (list []source) {
	for _, s := range b.sources {
		if b.cfg.Setup && map[string]bool{
			"no_ytdlp": b.cfg.YTDLP == "yt-dlp", "no_ffmpeg": b.cfg.FFmpeg == "ffmpeg", "js_runtime": b.cfg.JSRuntime == "auto",
		}[s.problem] {
			list = append(list, s)
		}
	}
	return list
}

func (b *toolbox) missing(tools Tools) (list []source) {
	for _, s := range b.managed() {
		if slices.ContainsFunc(tools.problems, func(p *Problem) bool { return p.Code == s.problem }) {
			list = append(list, s)
		}
	}
	return list
}

// copies lists the versions of a program in Bobbin's own folder, the newest first.
func (b *toolbox) copies(s source) (versions []string) {
	found, _ := filepath.Glob(filepath.Join(b.cfg.ToolsDir, s.folder+"-*", s.program))
	for _, f := range found {
		versions = append(versions, strings.TrimPrefix(filepath.Base(filepath.Dir(f)), s.folder+"-"))
	}
	slices.SortFunc(versions, func(x, y string) int {
		switch {
		case older(x, y):
			return 1
		case older(y, x):
			return -1
		}
		return 0
	})
	return versions
}

func (b *toolbox) path(s source, version string) string {
	return filepath.Join(b.cfg.ToolsDir, s.folder+"-"+version, s.program)
}

// look finds the programs: those on the computer, and Bobbin's own where they are missing or older.
func (b *toolbox) look(ctx context.Context) Tools {
	own := Config{JSRuntime: "none"}
	for _, s := range b.managed() {
		if v := b.copies(s); len(v) > 0 {
			p := b.path(s, v[0])
			switch s.problem {
			case "no_ytdlp":
				own.YTDLP = p
			case "no_ffmpeg":
				own.FFmpeg = p
			case "js_runtime":
				own.JSRuntime = "deno:" + p
			}
		}
	}
	var theirs, ours Tools
	var wg sync.WaitGroup
	wg.Go(func() { theirs = findTools(ctx, b.cfg) })
	if own.YTDLP != "" || own.FFmpeg != "" || own.JSRuntime != "none" {
		wg.Go(func() { ours = findTools(ctx, own) })
	}
	wg.Wait()
	return theirs.or(ours)
}

// or fills in from Bobbin's own copies. For yt-dlp the newer one wins, because an old one stops working.
func (t Tools) or(own Tools) Tools {
	solved := map[string]bool{}
	if own.YTDLP != "" && (t.YTDLP == "" || older(t.YTDLPVersion, own.YTDLPVersion)) {
		t.YTDLP, t.YTDLPVersion, solved["no_ytdlp"] = own.YTDLP, own.YTDLPVersion, true
	}
	if own.FFmpeg != "" && t.FFmpeg == "" {
		t.FFmpeg, t.FFmpegVersion, solved["no_ffmpeg"] = own.FFmpeg, own.FFmpegVersion, true
	}
	if own.JS != "" && t.JS == "" {
		t.JS, t.JSVersion, solved["js_runtime"] = own.JS, own.JSVersion, true
	}
	t.problems = slices.DeleteFunc(slices.Clone(t.problems), func(p *Problem) bool { return solved[p.Code] })
	return t
}

// lock lets one Bobbin at a time change the folder. It returns nil when its turn did not come.
func (b *toolbox) lock(ctx context.Context, patience time.Duration) (unlock func()) {
	if os.MkdirAll(b.cfg.ToolsDir, 0o755) != nil {
		return nil
	}
	unlock, _ = waitForLock(ctx, filepath.Join(b.cfg.ToolsDir, "setup.lock"), patience)
	return unlock
}

// waitForLock does not give up at once: on Windows a virus scanner may have the file open for a moment.
func waitForLock(ctx context.Context, path string, patience time.Duration) (unlock func(), err error) {
	for end := time.Now().Add(patience); ; {
		if unlock, err = lockFile(path); err == nil || time.Now().After(end) {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (b *toolbox) fetchMissing(ctx context.Context, missing []source) (Tools, *Problem) {
	b.show(missing)
	if err := os.MkdirAll(b.cfg.ToolsDir, 0o755); err != nil {
		return b.look(ctx), setupProblem(missing[0], err)
	}
	unlock := b.lock(ctx, 24*time.Hour)
	if unlock == nil {
		return Tools{}, nil // Bobbin is stopping
	}
	defer unlock()
	tools := b.look(ctx) // another Bobbin may have fetched them meanwhile
	if missing = b.missing(tools); len(missing) == 0 {
		return tools, nil
	}
	b.show(missing)

	var need int64
	for _, s := range missing {
		need += 4 * s.size // the archive, and what comes out of it
	}
	if free, err := freeBytes(b.cfg.ToolsDir); err == nil && free < need {
		p := problem("disk_full")
		p.Hint = fmt.Sprintf("Bobbin needs %d MB to set itself up. Free some space on this computer, then try again.", need/1e6)
		return tools, p
	}

	problems := make([]*Problem, len(missing))
	var wg sync.WaitGroup
	for i, s := range missing {
		wg.Go(func() {
			if err := b.install(ctx, s, func(change func(*setupItem)) {
				b.mu.Lock()
				defer b.mu.Unlock()
				change(&b.items[i])
			}); err != nil {
				problems[i] = setupProblem(s, err)
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return tools, nil
	}
	tools = b.look(ctx)
	if i := slices.IndexFunc(problems, func(p *Problem) bool { return p != nil }); i >= 0 {
		return tools, problems[i]
	}
	if left := b.missing(tools); len(left) > 0 {
		p := problem("setup_blocked")
		p.Message = fmt.Sprintf(p.Message, left[0].name)
		// Its folder is no use as it is, so the next try starts from nothing.
		for _, v := range b.copies(left[0]) {
			remove(ctx, filepath.Dir(b.path(left[0], v)))
		}
		return tools, p
	}
	return tools, nil
}

func (b *toolbox) show(list []source) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state, b.items = setupFetching, nil
	for _, s := range list {
		b.items = append(b.items, setupItem{Name: s.name, Task: s.task, State: "waiting", size: s.size})
	}
}

// install fetches one program into a folder of its own.
func (b *toolbox) install(ctx context.Context, s source, update func(func(*setupItem))) error {
	if s.version == "" {
		var err error
		if s.version, s.sha256, err = b.web.newest(ctx, s); err != nil {
			return err
		}
		s.tag = s.version
	}
	b.log.Printf("downloading %s %s, %d MB", s.name, s.version, s.size/1e6)
	update(func(it *setupItem) { it.State = "downloading" })
	archive := filepath.Join(b.cfg.ToolsDir, s.folder+"-"+s.version+".part")
	err := b.web.download(ctx, b.web.github+"/"+s.repo+"/releases/download/"+s.tag+"/"+s.file, s.sha256, archive, func(got, size int64) {
		update(func(it *setupItem) { it.got, it.size = got, size })
	})
	if err != nil {
		return err
	}
	update(func(it *setupItem) { it.State = "unpacking" })
	fresh, err := os.MkdirTemp(b.cfg.ToolsDir, "new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(fresh)
	if err := unpack(archive, fresh, s.keep); err != nil {
		return err
	}
	folder := filepath.Dir(b.path(s, s.version))
	remove(ctx, folder)
	if err := rename(ctx, fresh, folder, 10*time.Second); err != nil {
		return err
	}
	os.Remove(archive)
	b.log.Printf("%s %s is in place", s.name, s.version)
	update(func(it *setupItem) { it.State = "ready" })
	return nil
}

// freshen replaces what is out of date while Bobbin is already in use: yt-dlp when a newer one is out,
// and Bobbin's own FFmpeg or Deno when this Bobbin comes with a newer version of it.
func (b *toolbox) freshen(ctx context.Context, tools Tools) {
	list := b.managed()
	if len(list) == 0 {
		return
	}
	unlock := b.lock(ctx, 5*time.Second)
	if unlock == nil {
		b.log.Print("another Bobbin is looking after the programs, so this one does not")
		return
	}
	defer unlock()
	b.clean(ctx, tools)
	changed := false
	for _, s := range list {
		inUse := map[string]string{"no_ytdlp": tools.YTDLP, "no_ffmpeg": tools.FFmpeg, "js_runtime": strings.TrimPrefix(tools.JS, "deno:")}[s.problem]
		version, ours := b.versionOf(s, inUse)
		if s.version == "" {
			newest, _, err := b.web.newest(ctx, s)
			if err != nil {
				b.log.Printf("could not check for a newer %s: %v", s.name, err)
				continue
			}
			if !older(tools.YTDLPVersion, newest) {
				continue
			}
		} else if !ours || !older(version, s.version) {
			continue
		}
		if err := b.install(ctx, s, func(func(*setupItem)) {}); err != nil {
			b.log.Printf("could not update %s: %v", s.name, err)
			continue
		}
		changed = true
	}
	if !changed || ctx.Err() != nil {
		return
	}
	now := b.look(ctx)
	if ctx.Err() != nil {
		return
	}
	if len(b.missing(now)) == 0 {
		b.settle(now, nil)
		return
	}
	// The new one does not run here, so the one that does stays.
	for _, s := range b.missing(now) {
		if v := b.copies(s); len(v) > 1 {
			remove(ctx, filepath.Dir(b.path(s, v[0])))
		}
	}
	b.log.Print("the update does not run on this computer, so nothing changed")
}

// versionOf says which of Bobbin's own copies a path is, if it is one.
func (b *toolbox) versionOf(s source, path string) (string, bool) {
	for _, v := range b.copies(s) {
		if b.path(s, v) == path {
			return v, true
		}
	}
	return "", false
}

// clean removes what an earlier update or a broken download left behind. Nothing uses it any more:
// a download that was running with the old version has ended with the Bobbin that ran it.
func (b *toolbox) clean(ctx context.Context, tools Tools) {
	for _, pattern := range []string{"new-*", "*.part", "old-*"} {
		left, _ := filepath.Glob(filepath.Join(b.cfg.ToolsDir, pattern))
		for _, p := range left {
			os.RemoveAll(p)
		}
	}
	for _, s := range b.managed() {
		for i, v := range b.copies(s) {
			p := b.path(s, v)
			if i > 0 && p != tools.YTDLP && p != tools.FFmpeg && "deno:"+p != tools.JS {
				remove(ctx, filepath.Dir(p))
			}
		}
	}
}

// remove takes a folder away in one step, or not at all: Windows does not rename a folder whose
// programs are running, so nothing is left half deleted.
func remove(ctx context.Context, folder string) {
	old := filepath.Join(filepath.Dir(folder), "old-"+filepath.Base(folder))
	if rename(ctx, folder, old, 3*time.Second) == nil {
		os.RemoveAll(old)
	}
}

// rename waits a little when Windows says no: a virus scanner may still be reading the new files.
func rename(ctx context.Context, from, to string, patience time.Duration) error {
	for end := time.Now().Add(patience); ; {
		err := os.Rename(from, to)
		if err == nil || errors.Is(err, os.ErrNotExist) || time.Now().After(end) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

var (
	errDamaged = errors.New("the checksum does not match")
	errGone    = errors.New("GitHub does not have this file")
	errStalled = errors.New("the download stopped moving")
)

func setupProblem(s source, err error) *Problem {
	code := "setup_network"
	switch {
	case errors.Is(err, errDamaged) || errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum):
		code = "setup_damaged"
	case errors.Is(err, errGone):
		code = "setup_gone"
	default:
		var file *os.PathError
		var link *os.LinkError
		if errors.As(err, &file) || errors.As(err, &link) {
			code = "setup_folder"
		}
		if matchRule(err.Error()) == "disk_full" {
			return problem("disk_full")
		}
	}
	p := problem(code)
	p.Message = fmt.Sprintf(p.Message, s.name)
	home, _ := os.UserHomeDir()
	p.Details = scrub(err.Error(), home)
	return p
}

// fetcher downloads release files from GitHub and nowhere else.
type fetcher struct {
	github  string
	client  *http.Client
	allowed func(*url.URL) bool
	stall   time.Duration // how long nothing may arrive
	pause   time.Duration // between tries, and longer each time
}

func newFetcher() fetcher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	f := fetcher{github: "https://github.com", client: &http.Client{Transport: transport}, allowed: onGitHub, stall: 45 * time.Second, pause: time.Second}
	f.client.CheckRedirect = f.checkRedirect
	return f
}

func onGitHub(u *url.URL) bool {
	return u.Scheme == "https" && u.User == nil && u.Port() == "" && (u.Host == "github.com" || strings.HasSuffix(u.Host, ".githubusercontent.com"))
}

func (f fetcher) checkRedirect(r *http.Request, via []*http.Request) error {
	if len(via) > 4 || !f.allowed(r.URL) {
		return fmt.Errorf("redirect to %s refused", r.URL.Host)
	}
	return nil
}

func (f fetcher) get(ctx context.Context, address string, from int64) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "Bobbin/"+version)
	if from > 0 {
		r.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
	}
	return f.client.Do(r)
}

var releaseRe = regexp.MustCompile(`/releases/download/(\d{4}\.\d{1,2}\.\d{1,2}(?:\.\d+)?)/`)

// newest reads the checksums of the latest release. GitHub answers with that release's own address,
// which names the version.
func (f fetcher) newest(ctx context.Context, s source) (version, checksum string, err error) {
	ctx, cancel := context.WithTimeout(ctx, f.stall)
	defer cancel()
	res, err := f.get(ctx, f.github+"/"+s.repo+"/releases/latest/download/SHA2-256SUMS", 0)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("GitHub answered %s", res.Status)
	}
	for r := res.Request; r != nil && version == ""; {
		if m := releaseRe.FindStringSubmatch(r.URL.Path); m != nil {
			version = m[1]
		}
		if r.Response == nil {
			break
		}
		r = r.Response.Request
	}
	list, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return "", "", err
	}
	for line := range strings.Lines(string(list)) {
		if w := strings.Fields(line); len(w) == 2 && strings.TrimPrefix(w[1], "*") == s.file && len(w[0]) == 64 {
			checksum = strings.ToLower(w[0])
		}
	}
	if version == "" || checksum == "" {
		return "", "", errors.New("the latest release has no version or checksum")
	}
	return version, checksum, nil
}

// download puts a file at path once its checksum is right. It goes on from what an earlier try left there.
func (f fetcher) download(ctx context.Context, address, checksum, path string, progress func(got, size int64)) error {
	for try := 0; ; try++ {
		if err := f.transfer(ctx, address, path, progress); err != nil {
			return err
		}
		got, err := hashFile(path)
		if err != nil {
			return err
		}
		if got == checksum {
			return nil
		}
		os.Remove(path) // it may have gone wrong while joining two parts, so once more from the start
		if try > 0 {
			return errDamaged
		}
	}
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// transfer tries until the whole file is there. It gives up after five tries in a row that brought nothing.
func (f fetcher) transfer(ctx context.Context, address, path string, progress func(got, size int64)) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	for fails := 0; ; {
		have, err := file.Seek(0, io.SeekEnd)
		if err != nil {
			return err
		}
		err = f.attempt(ctx, address, file, have, progress)
		var disk *os.PathError
		if err == nil || errors.Is(err, errGone) || errors.As(err, &disk) {
			return err
		}
		if now, _ := file.Seek(0, io.SeekEnd); now > have {
			fails = 0
		}
		if fails++; fails >= 5 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.pause << (fails - 1)):
		}
	}
}

const maxArchive = 1 << 30

func (f fetcher) attempt(ctx context.Context, address string, file *os.File, have int64, progress func(got, size int64)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watch := time.AfterFunc(f.stall, func() { cancel(errStalled) })
	defer watch.Stop()
	because := func(err error) error {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}
	res, err := f.get(ctx, address, have)
	if err != nil {
		return because(err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusPartialContent:
		if !strings.HasPrefix(res.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", have)) {
			return errors.New("GitHub sent another part of the file than Bobbin asked for")
		}
	case http.StatusOK:
		have = 0
		if err := file.Truncate(0); err != nil {
			return err
		}
	case http.StatusRequestedRangeNotSatisfiable:
		progress(have, have)
		return nil // all of it is here already. The checksum decides
	case http.StatusNotFound, http.StatusGone:
		return errGone
	default:
		return fmt.Errorf("GitHub answered %s", res.Status)
	}
	size := have + res.ContentLength
	if res.ContentLength < 0 || size > maxArchive {
		return errors.New("GitHub did not say how large the file is")
	}
	if _, err := file.Seek(have, io.SeekStart); err != nil {
		return err
	}
	buffer := make([]byte, 256<<10)
	for {
		n, err := res.Body.Read(buffer)
		if n > 0 {
			watch.Reset(f.stall)
			if _, err := file.Write(buffer[:n]); err != nil {
				return err
			}
			have += int64(n)
			progress(have, size)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return because(err)
		}
	}
}

// unpack writes the wanted files into dir. A root keeps every name inside it, whatever the archive says.
func unpack(archive, dir string, keep func(string) string) error {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range z.File {
		name := keep(f.Name)
		if name == "" || f.FileInfo().IsDir() {
			continue
		}
		if folder := path.Dir(name); folder != "." {
			if err := root.MkdirAll(filepath.FromSlash(folder), 0o755); err != nil {
				return err
			}
		}
		if err := unpackFile(f, root, filepath.FromSlash(name)); err != nil {
			return err
		}
	}
	return nil
}

func unpackFile(f *zip.File, root *os.Root, name string) error {
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
