package main

// The set-up tests talk to a stand-in for GitHub on this computer, and never to the real one.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

var fake struct {
	once sync.Once
	body []byte
	err  error
}

// fakeTool is a small program that answers as whichever tool it is named after.
func fakeTool(t *testing.T) []byte {
	t.Helper()
	fake.once.Do(func() {
		dir, err := os.MkdirTemp("", "bobbin-fake-")
		if err != nil {
			fake.err = err
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, exe("fake"))
		if out, err := exec.Command("go", "build", "-o", path, filepath.Join("testdata", "faketool.go")).CombinedOutput(); err != nil {
			fake.err = fmt.Errorf("%w: %s", err, out)
			return
		}
		fake.body, fake.err = os.ReadFile(path)
	})
	if fake.err != nil {
		t.Fatal(fake.err)
	}
	return fake.body
}

func zipOf(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for name, body := range files {
		f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		f.Write(body)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// github is the stand-in. Tests change its fields between runs.
type github struct {
	*httptest.Server
	mu     sync.Mutex
	latest string            // the newest yt-dlp
	files  map[string][]byte // path to contents
	asked  []string          // path, with the Range header when there was one
	before func(w http.ResponseWriter, r *http.Request) bool
}

func (g *github) requests(part string) (n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, a := range g.asked {
		if strings.Contains(a, part) {
			n++
		}
	}
	return n
}

func (g *github) publishYTDLP(t *testing.T, version string) {
	z := zipOf(t, map[string][]byte{exe("yt-dlp"): fakeTool(t), "version.txt": []byte(version), "_internal/base.dat": []byte("x")})
	g.mu.Lock()
	defer g.mu.Unlock()
	g.latest = version
	g.files["/yt-dlp/yt-dlp/releases/download/"+version+"/yt-dlp_win.zip"] = z
	g.files["/yt-dlp/yt-dlp/releases/download/"+version+"/SHA2-256SUMS"] = []byte(strings.Repeat("0", 64) + "  yt-dlp.exe\n" + sum(z) + "  yt-dlp_win.zip\n")
}

func startGitHub(t *testing.T) (*github, []source) {
	t.Helper()
	g := &github{files: map[string][]byte{}}
	g.publishYTDLP(t, "2026.12.12")
	ff := zipOf(t, map[string][]byte{
		"ffmpeg-9.1/bin/" + exe("ffmpeg"): fakeTool(t), "ffmpeg-9.1/bin/" + exe("ffprobe"): fakeTool(t), "ffmpeg-9.1/bin/" + exe("ffplay"): fakeTool(t),
		"ffmpeg-9.1/bin/version.txt": []byte("9.1"), "ffmpeg-9.1/LICENSE": []byte("GPL"), "ffmpeg-9.1/doc/ffmpeg.html": []byte("words"),
	})
	deno := zipOf(t, map[string][]byte{exe("deno"): fakeTool(t), "version.txt": []byte("2.9.10")})
	g.files["/GyanD/codexffmpeg/releases/download/9.1/ffmpeg-9.1-essentials_build.zip"] = ff
	g.files["/denoland/deno/releases/download/v2.9.10/deno-x86_64-pc-windows-msvc.zip"] = deno

	g.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.asked = append(g.asked, strings.TrimSpace(r.URL.Path+" "+r.Header.Get("Range")))
		body, ok := g.files[r.URL.Path]
		latest, before := g.latest, g.before
		g.mu.Unlock()
		if before != nil && before(w, r) {
			return
		}
		if name, found := strings.CutPrefix(r.URL.Path, "/yt-dlp/yt-dlp/releases/latest/download/"); found {
			http.Redirect(w, r, "/yt-dlp/yt-dlp/releases/download/"+latest+"/"+name, http.StatusFound)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(g.Close)

	list := windowsSources()
	for i := range list {
		switch s := &list[i]; s.folder {
		case "yt-dlp":
			s.program = exe("yt-dlp")
		case "ffmpeg":
			s.program, s.sha256, s.size = exe("ffmpeg"), sum(ff), int64(len(ff))
			keep := s.keep
			s.keep = func(name string) string {
				if name == "ffmpeg-9.1/bin/version.txt" {
					return "version.txt"
				}
				if runtime.GOOS != "windows" && strings.Contains(name, "/bin/") {
					return strings.TrimSuffix(keep(name+".exe"), ".exe")
				}
				return keep(name)
			}
		case "deno":
			s.program, s.sha256, s.size = exe("deno"), sum(deno), int64(len(deno))
			s.keep = func(name string) string { return name }
		}
	}
	return g, list
}

// newSetup is a Bobbin on a computer that has none of the programs.
func newSetup(t *testing.T, change func(*Config)) (*toolbox, *github) {
	t.Helper()
	g, list := startGitHub(t) // builds the stand-ins while Go is still on the path
	t.Setenv("PATH", t.TempDir())
	cfg := Config{YTDLP: "yt-dlp", FFmpeg: "ffmpeg", JSRuntime: "auto", Setup: true, ToolsDir: filepath.Join(t.TempDir(), "tools")}
	if change != nil {
		change(&cfg)
	}
	b := newToolbox(cfg, testLog(t))
	b.sources = list
	b.web = fetcher{github: g.URL, client: g.Client(), allowed: func(u *url.URL) bool { return "https://"+u.Host == g.URL }, stall: 5 * time.Second, pause: time.Millisecond}
	b.web.client.CheckRedirect = b.web.checkRedirect
	return b, g
}

// testLog shows what the set-up logged when a test fails.
func testLog(t *testing.T) *log.Logger { return log.New(t.Output(), "", log.Lmicroseconds) }

func folders(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "setup.lock" {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestSetupFetchesWhatIsMissing(t *testing.T) {
	b, g := newSetup(t, nil)
	if v := b.view(); v.State != setupChecking {
		t.Errorf("before it looked: %+v", v)
	}
	b.run(t.Context())
	v, tools := b.view(), b.Tools()
	if v.State != setupDone || v.Error != nil || !tools.Ready() || len(tools.Problems()) > 0 {
		t.Fatalf("after: %+v %+v %+v", v, v.Error, tools)
	}
	if got, want := folders(t, b.cfg.ToolsDir), []string{"deno-2.9.10", "ffmpeg-9.1", "yt-dlp-2026.12.12"}; !slices.Equal(got, want) {
		t.Errorf("folders %v, want %v", got, want)
	}
	if got, want := folders(t, filepath.Join(b.cfg.ToolsDir, "ffmpeg-9.1")), []string{"LICENSE", exe("ffmpeg"), exe("ffprobe"), "version.txt"}; !slices.Equal(got, want) {
		t.Errorf("FFmpeg's folder holds %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(b.cfg.ToolsDir, "yt-dlp-2026.12.12", "_internal", "base.dat")); err != nil {
		t.Error("yt-dlp's own files are missing:", err)
	}
	if tools.YTDLP != filepath.Join(b.cfg.ToolsDir, "yt-dlp-2026.12.12", exe("yt-dlp")) || tools.YTDLPVersion != "2026.12.12" || !strings.HasPrefix(tools.JS, "deno:"+b.cfg.ToolsDir) {
		t.Errorf("tools %+v", tools)
	}

	// The next start finds them and only asks whether yt-dlp is still the newest.
	before := g.requests(".zip")
	again := newToolbox(b.cfg, testLog(t))
	again.sources, again.web = b.sources, b.web
	again.run(t.Context())
	if !again.Tools().Ready() || g.requests(".zip") != before {
		t.Errorf("the second start fetched again: %v", g.asked)
	}
}

func TestSetupShowsProgress(t *testing.T) {
	b, g := newSetup(t, nil)
	half, goOn := make(chan struct{}), make(chan struct{})
	g.before = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "ffmpeg") {
			return false
		}
		body := g.files[r.URL.Path]
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.Write(body[:len(body)/2])
		w.(http.Flusher).Flush()
		close(half)
		<-goOn
		w.Write(body[len(body)/2:])
		return true
	}
	done := make(chan struct{})
	go func() { b.run(t.Context()); close(done) }()
	<-half
	deadline := time.Now().Add(20 * time.Second)
	for {
		v := b.view()
		if v.State == setupFetching && len(v.Items) == 3 && v.Items[0].State == "ready" && v.Items[1].State == "downloading" && v.Items[2].State == "ready" && v.Percent > 50 && v.Percent < 100 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never half way: %+v", v)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if b.Tools().Ready() {
		t.Error("ready before FFmpeg was there")
	}
	close(goOn)
	<-done
	if v := b.view(); v.State != setupDone {
		t.Errorf("after: %+v", v)
	}
}

func TestSetupLeavesInstalledProgramsAlone(t *testing.T) {
	b, g := newSetup(t, nil)
	b.run(t.Context())
	path := []string{filepath.Dir(b.Tools().YTDLP), filepath.Dir(b.Tools().FFmpeg), filepath.Join(b.cfg.ToolsDir, "deno-2.9.10")}

	g.asked = nil
	cfg := b.cfg
	cfg.ToolsDir = filepath.Join(t.TempDir(), "none")
	t.Setenv("PATH", strings.Join(path, string(os.PathListSeparator)))
	other := newToolbox(cfg, testLog(t))
	other.sources, other.web = b.sources, b.web
	other.run(t.Context())
	if !other.Tools().Ready() || g.requests(".zip") > 0 {
		t.Errorf("fetched programs that were installed: %v", g.asked)
	}
}

func TestSetupKeepsYTDLPFresh(t *testing.T) {
	b, g := newSetup(t, nil)
	b.run(t.Context())
	start := func() *toolbox {
		next := newToolbox(b.cfg, testLog(t))
		next.sources, next.web = b.sources, b.web
		return next
	}
	g.publishYTDLP(t, "2026.12.20")
	next := start()
	next.run(t.Context())
	if v := next.Tools().YTDLPVersion; v != "2026.12.20" {
		t.Errorf("still on %s", v)
	}
	if !slices.Contains(folders(t, b.cfg.ToolsDir), "yt-dlp-2026.12.12") {
		t.Error("the old one went while a download could be using it")
	}
	// The start after that clears the old one, and works without a connection.
	g.Close()
	last := start()
	last.run(t.Context())
	if v := last.view(); v.State != setupDone || !last.Tools().Ready() {
		t.Errorf("offline: %+v", v)
	}
	if got := folders(t, b.cfg.ToolsDir); slices.Contains(got, "yt-dlp-2026.12.12") || !slices.Contains(got, "yt-dlp-2026.12.20") {
		t.Errorf("left over: %v", got)
	}
}

func TestSetupRefusesDamagedDownloads(t *testing.T) {
	b, g := newSetup(t, nil)
	name := "/denoland/deno/releases/download/v2.9.10/deno-x86_64-pc-windows-msvc.zip"
	good := g.files[name]
	g.files[name] = append(bytes.Clone(good[:len(good)-1]), good[len(good)-1]^1)
	b.run(t.Context())
	v := b.view()
	if v.State != setupFailed || v.Error == nil || v.Error.Code != "setup_damaged" || !strings.Contains(v.Error.Message, "Deno") {
		t.Fatalf("got %+v %+v", v, v.Error)
	}
	if got := folders(t, b.cfg.ToolsDir); !slices.Equal(got, []string{"ffmpeg-9.1", "yt-dlp-2026.12.12"}) {
		t.Errorf("kept %v", got)
	}
	// Try again fetches only what is still missing.
	g.files[name] = good
	before := g.requests("ffmpeg")
	b.run(t.Context())
	if v := b.view(); v.State != setupDone || b.Tools().JS == "" || g.requests("ffmpeg") != before {
		t.Errorf("second try: %+v", v)
	}
}

func TestSetupContinuesABrokenDownload(t *testing.T) {
	b, g := newSetup(t, nil)
	var cut atomic.Bool
	g.before = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "ffmpeg") || cut.Swap(true) {
			return false
		}
		body := g.files[r.URL.Path]
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.Write(body[:len(body)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // the line goes dead
	}
	b.run(t.Context())
	if v := b.view(); v.State != setupDone {
		t.Fatalf("got %+v %+v", v, v.Error)
	}
	if g.requests("bytes=") != 1 {
		t.Errorf("it started over: %v", g.asked)
	}
}

// A Bobbin that was closed while unpacking finds its downloads complete.
func TestSetupUsesWhatIsAlreadyThere(t *testing.T) {
	b, g := newSetup(t, nil)
	os.MkdirAll(b.cfg.ToolsDir, 0o755)
	os.WriteFile(filepath.Join(b.cfg.ToolsDir, "ffmpeg-9.1.part"), g.files["/GyanD/codexffmpeg/releases/download/9.1/ffmpeg-9.1-essentials_build.zip"], 0o600)
	b.run(t.Context())
	if v := b.view(); v.State != setupDone || v.Items[1].got != v.Items[1].size {
		t.Errorf("got %+v", v)
	}
}

func TestSetupGivesUpOnADeadLine(t *testing.T) {
	b, g := newSetup(t, nil)
	b.web.stall = 30 * time.Millisecond
	g.before = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "ffmpeg") {
			return false
		}
		<-r.Context().Done()
		return true
	}
	b.run(t.Context())
	if v := b.view(); v.State != setupFailed || v.Error.Code != "setup_network" || !strings.Contains(v.Error.Message, "FFmpeg") {
		t.Errorf("got %+v %+v", v, v.Error)
	}
}

func TestSetupNamesAMissingRelease(t *testing.T) {
	b, g := newSetup(t, nil)
	delete(g.files, "/GyanD/codexffmpeg/releases/download/9.1/ffmpeg-9.1-essentials_build.zip")
	b.run(t.Context())
	if v := b.view(); v.State != setupFailed || v.Error.Code != "setup_gone" || g.requests("ffmpeg") != 1 {
		t.Errorf("got %+v %+v %v", v, v.Error, g.asked)
	}
}

func TestSetupStaysOnGitHub(t *testing.T) {
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("another site was contacted") }))
	defer elsewhere.Close()
	b, g := newSetup(t, nil)
	g.before = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, elsewhere.URL+"/file.zip", http.StatusFound)
		return true
	}
	b.run(t.Context())
	if v := b.view(); v.State != setupFailed {
		t.Errorf("got %+v", v)
	}
	for raw, want := range map[string]bool{
		"https://github.com/a/b": true, "https://release-assets.githubusercontent.com/x?y": true, "http://github.com/a": false,
		"https://github.com.example.net/a": false, "https://githubusercontent.com.example.net/a": false, "https://u@github.com/a": false, "https://github.com:8443/a": false,
	} {
		u, _ := url.Parse(raw)
		if onGitHub(u) != want {
			t.Errorf("onGitHub(%s) != %v", raw, want)
		}
	}
}

func TestSetupRespectsChosenPaths(t *testing.T) {
	b, g := newSetup(t, func(c *Config) { c.YTDLP, c.FFmpeg, c.JSRuntime = "/nonexistent/yt-dlp", "/nonexistent/ffmpeg", "none" })
	b.run(t.Context())
	if v := b.view(); v.State != setupDone || len(b.Tools().Problems()) != 2 || len(g.asked) > 0 {
		t.Errorf("got %+v, asked %v", v, g.asked)
	}
}

func TestSetupCanBeTurnedOff(t *testing.T) {
	b, g := newSetup(t, func(c *Config) { c.Setup = false })
	b.run(t.Context())
	if v := b.view(); v.State != setupDone || len(b.Tools().Problems()) != 3 || len(g.asked) > 0 {
		t.Errorf("got %+v, asked %v", v, g.asked)
	}
	if _, err := os.Stat(b.cfg.ToolsDir); err == nil {
		t.Error("it made a folder anyway")
	}
}

func TestSetupWaitsForAnotherBobbin(t *testing.T) {
	b, g := newSetup(t, nil)
	os.MkdirAll(b.cfg.ToolsDir, 0o755)
	unlock, err := lockFile(filepath.Join(b.cfg.ToolsDir, "setup.lock"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { b.run(t.Context()); close(done) }()
	time.Sleep(300 * time.Millisecond)
	if g.requests(".zip") > 0 {
		t.Error("both fetched at the same time")
	}
	unlock()
	<-done
	if !b.Tools().Ready() {
		t.Errorf("after its turn: %+v", b.view())
	}
}

func TestSetupStopsWithBobbin(t *testing.T) {
	b, g := newSetup(t, nil)
	started := make(chan struct{}, 1)
	g.before = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "ffmpeg") {
			started <- struct{}{}
			<-r.Context().Done()
			return true
		}
		return false
	}
	b.start(t.Context())
	<-started
	stopped := make(chan struct{})
	go func() { b.stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("still running")
	}
}

func TestUnpackStaysInItsFolder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.zip")
	os.WriteFile(path, zipOf(t, map[string][]byte{"../outside.txt": []byte("x")}), 0o600)
	into := filepath.Join(dir, "into")
	os.Mkdir(into, 0o755)
	if err := unpack(path, into, func(n string) string { return n }); err == nil {
		t.Error("a path out of the folder was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "outside.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a file landed outside")
	}
}

func TestWindowsSources(t *testing.T) {
	keep := map[string]map[string]string{
		"yt-dlp": {"yt-dlp.exe": "yt-dlp.exe", "_internal/base_library.zip": "_internal/base_library.zip"},
		"ffmpeg": {"ffmpeg-9.1-essentials_build/bin/ffmpeg.exe": "ffmpeg.exe", "ffmpeg-9.1-essentials_build/bin/ffprobe.exe": "ffprobe.exe", "ffmpeg-9.1-essentials_build/LICENSE": "LICENSE",
			"ffmpeg-9.1-essentials_build/bin/ffplay.exe": "", "ffmpeg-9.1-essentials_build/doc/ffmpeg.html": "", "ffmpeg-9.1-essentials_build/README.txt": ""},
		"deno": {"deno.exe": "deno.exe"},
	}
	for _, s := range windowsSources() {
		for in, want := range keep[s.folder] {
			if got := s.keep(in); got != want {
				t.Errorf("%s: %s becomes %q, want %q", s.folder, in, got, want)
			}
		}
		if s.folder != "yt-dlp" && (len(s.sha256) != 64 || s.version == "") {
			t.Errorf("%s must be a fixed version with its checksum", s.name)
		}
	}
}

func TestSetupOverHTTP(t *testing.T) {
	b, g := newSetup(t, nil)
	good := g.files
	g.files = map[string][]byte{}
	app := newServer(b.cfg, b, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, quiet())
	defer app.close()
	defer b.stop()
	ask := func(method, path, body string) (int, map[string]any) {
		r := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, strings.NewReader(body))
		r.Header.Set("Origin", "http://127.0.0.1:8080")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		app.handler().ServeHTTP(w, r)
		return w.Code, decode[map[string]any](t, w.Body.Bytes())
	}
	state := func() string {
		_, s := ask("GET", "/api/status", "")
		return s["setup"].(map[string]any)["state"].(string)
	}
	for path, body := range map[string]string{"/api/lookup": `{"url":"https://youtu.be/aaaaaaaaaaa"}`, "/api/jobs": `{"url":"https://youtu.be/aaaaaaaaaaa","format":"mp3","quality":"best"}`} {
		if code, got := ask("POST", path, body); code != 503 || got["error"].(map[string]any)["code"] != "setting_up" {
			t.Errorf("%s before it is ready: %d %v", path, code, got)
		}
	}
	reach := func(want string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); state() != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("still %s, want %s", state(), want)
			}
		}
	}
	b.start(t.Context())
	reach(setupFailed)
	b.wg.Wait()
	g.mu.Lock()
	g.files = good
	g.mu.Unlock()
	if code, _ := ask("POST", "/api/setup", "{}"); code != 200 {
		t.Errorf("trying again: %d", code)
	}
	reach(setupDone)
	if _, s := ask("GET", "/api/status", ""); s["ready"] != true || s["setup"].(map[string]any)["error"] != nil {
		t.Errorf("after: %v", s)
	}
}

func TestFindingARunningBobbin(t *testing.T) {
	cfg := Config{MaxJobs: 1, Keep: time.Minute, Dir: t.TempDir()}
	app := newServer(cfg, settled(cfg, Tools{}), &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, quiet())
	defer app.close()
	ours := httptest.NewServer(app.handler())
	defer ours.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	if !bobbinAt(ours.Listener.Addr().String()) || bobbinAt(other.Listener.Addr().String()) || bobbinAt("127.0.0.1:1") {
		t.Error("it cannot tell a Bobbin from another program")
	}
	busy := errors.New("busy")
	ln, err := listenNearby(other.Listener.Addr().String(), busy)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if _, err := listenNearby("nonsense", busy); err != busy {
		t.Errorf("got %v", err)
	}
}

func TestAdviceWhenBobbinUpdatesYTDLP(t *testing.T) {
	old := []byte("ERROR: [youtube] x: nsig extraction failed")
	if p := (&ytdlp{tools: fixed(Tools{JS: "deno:/x"})}).failure(old); !strings.Contains(p.Hint, "Update yt-dlp") {
		t.Errorf("by hand: %s", p.Hint)
	}
	if p := (&ytdlp{tools: fixed(Tools{JS: "deno:/x"}), fresh: true}).failure(old); !strings.Contains(p.Hint, "Close Bobbin and start it again") {
		t.Errorf("by itself: %s", p.Hint)
	}
}

// serveSetup shows a first start to test/ui.mjs: slow, then a failure, then a second try that works.
func serveSetup(t *testing.T, addr string) {
	b, g := newSetup(t, nil)
	var failed atomic.Bool
	g.before = func(w http.ResponseWriter, r *http.Request) bool {
		body, ok := g.files[r.URL.Path]
		if !ok || !strings.HasSuffix(r.URL.Path, ".zip") {
			return false
		}
		if !failed.Load() && strings.Contains(r.URL.Path, "deno") {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		for part := range slices.Chunk(body, len(body)/20) {
			w.Write(part)
			w.(http.Flusher).Flush()
			time.Sleep(120 * time.Millisecond)
		}
		if strings.Contains(r.URL.Path, "ffmpeg") {
			failed.Store(true)
		}
		return true
	}
	b.web.pause = 50 * time.Millisecond
	b.cfg.Dir, b.cfg.MaxJobs, b.cfg.Keep, b.cfg.KeepAfterSave = t.TempDir(), 1, time.Minute, time.Minute
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	app := newServer(b.cfg, b, ln.Addr(), quiet())
	defer app.close()
	defer b.stop()
	b.start(t.Context())
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Handler: app.handler()}
	go srv.Serve(ln)
	<-ctx.Done()
	srv.Close()
}

// On Windows a folder cannot be moved while a virus scanner still looks at a program in it.
func TestRemoveWaitsForABusyFolder(t *testing.T) {
	dir := t.TempDir()
	folder, blocker := filepath.Join(dir, "yt-dlp-1"), filepath.Join(dir, "old-yt-dlp-1")
	os.MkdirAll(folder, 0o755)
	os.MkdirAll(filepath.Join(blocker, "busy"), 0o755) // moving fails for as long as this is there
	time.AfterFunc(300*time.Millisecond, func() { os.RemoveAll(blocker) })
	remove(t.Context(), folder)
	if got := folders(t, dir); len(got) > 0 {
		t.Errorf("left over: %v", got)
	}
}

func TestSetupClearsWhatABrokenCleanUpLeft(t *testing.T) {
	b, _ := newSetup(t, nil)
	b.run(t.Context())
	for _, p := range []string{"yt-dlp-2026.1.1", "old-yt-dlp-2026.1.1/_internal", "new-123"} {
		os.MkdirAll(filepath.Join(b.cfg.ToolsDir, p), 0o755)
	}
	os.WriteFile(filepath.Join(b.cfg.ToolsDir, "yt-dlp-2026.1.1", exe("yt-dlp")), nil, 0o755)
	b.clean(t.Context(), b.Tools())
	if got, want := folders(t, b.cfg.ToolsDir), []string{"deno-2.9.10", "ffmpeg-9.1", "yt-dlp-2026.12.12"}; !slices.Equal(got, want) {
		t.Errorf("left over: %v", got)
	}
}

// A virus scanner may hold the lock file for a moment, just like another Bobbin that has nothing to do.
func TestUpdateWaitsForABriefLock(t *testing.T) {
	b, g := newSetup(t, nil)
	b.run(t.Context())
	g.publishYTDLP(t, "2026.12.20")
	unlock, err := lockFile(filepath.Join(b.cfg.ToolsDir, "setup.lock"))
	for end := time.Now().Add(5 * time.Second); err != nil && time.Now().Before(end); unlock, err = lockFile(filepath.Join(b.cfg.ToolsDir, "setup.lock")) {
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(400*time.Millisecond, unlock)
	next := newToolbox(b.cfg, testLog(t))
	next.sources, next.web = b.sources, b.web
	next.run(t.Context())
	if v := next.Tools().YTDLPVersion; v != "2026.12.20" {
		t.Errorf("still on %s", v)
	}
}
