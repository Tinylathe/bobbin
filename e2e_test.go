package main

// End to end: the real server, real yt-dlp and real FFmpeg on media made here.
// testdata/shim.py stands in for yt-dlp so that YouTube is never contacted.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var media struct {
	once sync.Once
	dir  string
	err  error
}

func TestMain(m *testing.M) {
	if dir := os.Getenv("BOBBIN_TEST_TREE"); dir != "" {
		growTree(dir)
	}
	code := m.Run()
	if media.dir != "" {
		os.RemoveAll(media.dir)
	}
	os.Exit(code)
}

func makeMedia() (string, error) {
	media.once.Do(func() {
		media.dir, media.err = os.MkdirTemp("", "bobbin-media-")
		picture := func(size string) []string {
			return []string{"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=25:duration=10"}
		}
		sound := []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=10"}
		h264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p"}
		vp9 := []string{"-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-b:v", "700k", "-pix_fmt", "yuv420p"}
		for name, args := range map[string][]string{
			"v360.mp4":   append(picture("640x360"), h264...),
			"v720.mp4":   append(picture("1280x720"), h264...),
			"v720.webm":  append(picture("1280x720"), vp9...),
			"v1080.webm": append(picture("1920x1080"), vp9...),
			"audio.m4a":  append(sound, "-c:a", "aac", "-b:a", "128k"),
			"audio.webm": append(sound, "-c:a", "libopus"),
			"thumb.jpg":  {"-f", "lavfi", "-i", "testsrc2=size=1280x720", "-frames:v", "1"},
		} {
			args = append(append([]string{"-loglevel", "error", "-y"}, args...), filepath.Join(media.dir, name))
			if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil && media.err == nil {
				media.err = &exec.Error{Name: string(out), Err: err}
			}
		}
	})
	return media.dir, media.err
}

type testApp struct {
	t     *testing.T
	srv   *server
	base  string
	cfg   Config
	shim  string // the shim's log
	media *httptest.Server
}

// need skips without the programs, unless CI insists with BOBBIN_E2E=required.
func need(t *testing.T) (realYTDLP string) {
	t.Helper()
	realYTDLP = os.Getenv("BOBBIN_TEST_YTDLP")
	if realYTDLP == "" {
		realYTDLP = "yt-dlp"
	}
	for _, p := range []string{realYTDLP, "ffmpeg", "ffprobe", python()} {
		full, err := exec.LookPath(p)
		if err != nil {
			if os.Getenv("BOBBIN_E2E") == "required" {
				t.Fatalf("%s is needed: %v", p, err)
			}
			t.Skipf("%s is not installed", p)
		}
		if p == realYTDLP {
			realYTDLP = full
		}
	}
	return realYTDLP
}

func python() string {
	if runtime.GOOS == "windows" {
		return "python"
	}
	return "python3"
}

var launcher struct {
	once sync.Once
	path string
	err  error
}

// shimPath is what Bobbin runs as yt-dlp. Windows cannot run a script directly, so there a small program does it.
func shimPath(t *testing.T) string {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("testdata", "shim.py"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		return script
	}
	t.Setenv("BOBBIN_SHIM_SCRIPT", script)
	launcher.once.Do(func() {
		launcher.path = filepath.Join(media.dir, "shim.exe")
		if out, err := exec.Command("go", "build", "-o", launcher.path, filepath.Join("testdata", "launch.go")).CombinedOutput(); err != nil {
			launcher.err = &exec.Error{Name: string(out), Err: err}
		}
	})
	if launcher.err != nil {
		t.Fatal(launcher.err)
	}
	return launcher.path
}

func startApp(t *testing.T, addr string, change func(*Config)) *testApp {
	t.Helper()
	real := need(t)
	dir, err := makeMedia()
	if err != nil {
		t.Fatal(err)
	}
	if picture := os.Getenv("BOBBIN_UI_PICTURE"); picture != "" {
		b, err := os.ReadFile(picture)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "thumb.jpg"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(files.Close)

	shimLog := filepath.Join(t.TempDir(), "shim.log")
	t.Setenv("BOBBIN_SHIM_REAL", real)
	t.Setenv("BOBBIN_SHIM_MEDIA", files.URL)
	t.Setenv("BOBBIN_SHIM_LOG", shimLog)
	// A dead proxy for everything but this computer: a mistake cannot reach the internet.
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(k, "http://127.0.0.1:9")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	cfg := Config{
		Listen: "127.0.0.1:0", YTDLP: shimPath(t), FFmpeg: "ffmpeg", JSRuntime: "auto", Dir: t.TempDir(),
		MaxJobs: 2, MaxQueue: 5, MaxLength: 3 * time.Hour, MaxSize: 4 << 30, MinFree: 1 << 20,
		JobTimeout: time.Minute, Keep: time.Minute, KeepAfterSave: time.Minute, LookupTimeout: 30 * time.Second,
	}
	if change != nil {
		change(&cfg)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	app := newServer(cfg, settled(cfg, findTools(t.Context(), cfg)), ln.Addr(), quiet())
	mediaHost := strings.TrimPrefix(files.URL, "http://")
	app.thumbAllowed = func(u *url.URL) bool { return u.Host == mediaHost }

	ts := httptest.NewUnstartedServer(app.handler())
	ts.Listener.Close()
	ts.Listener = ln
	ts.Config.WriteTimeout = 60 * time.Second
	ts.Start()
	t.Cleanup(func() {
		app.close()
		ts.Close()
	})
	return &testApp{t: t, srv: app, base: ts.URL, cfg: cfg, shim: shimLog, media: files}
}

func (a *testApp) call(method, path string, body any) (int, []byte, http.Header) {
	a.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.base+path, r)
	if method != "GET" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", a.base)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		a.t.Fatal(err)
	}
	return res.StatusCode, b, res.Header
}

func link(id string) string { return "https://youtu.be/" + id }

func decode[T any](t *testing.T, b []byte) (v T) {
	t.Helper()
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return v
}

type apiError struct{ Error Problem }

func (a *testApp) start(id, format, quality string) jobView {
	a.t.Helper()
	code, b, _ := a.call("POST", "/api/jobs", map[string]any{"url": link(id), "format": format, "quality": quality})
	if code != 201 {
		a.t.Fatalf("start %s: %d %s", id, code, b)
	}
	return decode[jobView](a.t, b)
}

// follow reads the event stream until stop says so or the job ends, returning every update.
func (a *testApp) follow(id string, stop func(jobView) bool) []jobView {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", a.base+"/api/jobs/"+id+"/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" {
		a.t.Fatalf("not a stream: %v", res.Header)
	}
	var seen []jobView
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		v := decode[jobView](a.t, []byte(data))
		seen = append(seen, v)
		if stop != nil && stop(v) {
			return seen
		}
	}
	if len(seen) == 0 || seen[len(seen)-1].State == stateRunning {
		a.t.Fatalf("the stream ended early: %v %+v", sc.Err(), seen)
	}
	return seen
}

func (a *testApp) finish(id string) (jobView, []jobView) {
	a.t.Helper()
	seen := a.follow(id, nil)
	last := seen[len(seen)-1]
	if last.State != stateDone {
		a.t.Fatalf("job ended %s: %+v", last.State, last.Error)
	}
	return last, seen
}

func (a *testApp) save(job jobView) (string, string) {
	a.t.Helper()
	code, b, h := a.call("GET", "/api/jobs/"+job.ID+"/file", nil)
	if code != 200 || int64(len(b)) != job.File.Size {
		a.t.Fatalf("file: %d, %d bytes of %d", code, len(b), job.File.Size)
	}
	_, params, err := mime.ParseMediaType(h.Get("Content-Disposition"))
	if err != nil || params["filename"] != job.File.Name {
		a.t.Fatalf("disposition %q, want name %q (%v)", h.Get("Content-Disposition"), job.File.Name, err)
	}
	path := filepath.Join(a.t.TempDir(), "saved"+filepath.Ext(job.File.Name))
	if err := os.WriteFile(path, b, 0o600); err != nil {
		a.t.Fatal(err)
	}
	return path, h.Get("Content-Type")
}

type probe struct {
	Streams []struct {
		Type    string `json:"codec_type"`
		Codec   string `json:"codec_name"`
		Height  int    `json:"height"`
		BitRate string `json:"bit_rate"`
	} `json:"streams"`
	Format struct {
		Duration string            `json:"duration"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
}

func ffprobe(t *testing.T, path string) probe {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_streams", "-show_format", "-of", "json", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	// Decoding every frame is the real test that a player could play it.
	if msg, err := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil || len(msg) > 0 {
		t.Fatalf("does not decode cleanly: %v %s", err, msg)
	}
	return decode[probe](t, out)
}

func (p probe) describe() string {
	var s []string
	for _, st := range p.Streams {
		d := st.Type + ":" + st.Codec
		if st.Height > 0 {
			d += ":" + strconv.Itoa(st.Height)
		}
		s = append(s, d)
	}
	return strings.Join(s, " ")
}

func TestE2ELookup(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	code, b, _ := a.call("GET", "/api/status", nil)
	if code != 200 || !strings.Contains(string(b), `"ready":true`) {
		t.Fatalf("status: %d %s", code, b)
	}
	code, b, _ = a.call("POST", "/api/lookup", map[string]string{"url": link("goodvideo00")})
	if code != 200 {
		t.Fatalf("lookup: %d %s", code, b)
	}
	v := decode[Video](t, b)
	var got []string
	for _, c := range v.MP4 {
		got = append(got, c.Label+" "+c.Codec+" "+c.AudioCodec)
	}
	if want := []string{"1080p vp9 aac", "720p h264 aac", "360p h264 aac"}; !slices.Equal(got, want) || !v.Audio || v.Duration != 10 || v.URL != canonicalURL("goodvideo00") {
		t.Errorf("got %q %+v", got, v)
	}
	code, b, h := a.call("GET", v.Thumbnail, nil)
	if code != 200 || h.Get("Content-Type") != "image/jpeg" || len(b) < 1000 {
		t.Errorf("thumbnail: %d %s %d", code, h.Get("Content-Type"), len(b))
	}
	if code, _, _ := a.call("GET", "/api/thumb/neverseen00", nil); code != 404 {
		t.Errorf("a thumbnail for an unknown video: %d", code)
	}
}

func TestE2EMP4(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	for _, c := range []struct{ quality, want, name string }{
		{"360", "video:h264:360 audio:aac", "(360p).mp4"},
		{"720", "video:h264:720 audio:aac", "(720p).mp4"},
		{"1080", "video:vp9:1080 audio:aac", "(1080p).mp4"}, // only VP9 exists: copied, not re-encoded
	} {
		job, _ := a.finish(a.start("goodvideo00", "mp4", c.quality).ID)
		path, kind := a.save(job)
		p := ffprobe(t, path)
		if p.describe() != c.want || kind != "video/mp4" {
			t.Errorf("%s: got %q %s", c.quality, p.describe(), kind)
		}
		if d, _ := strconv.ParseFloat(p.Format.Duration, 64); d < 9.8 || d > 10.3 {
			t.Errorf("duration %v", d)
		}
		if !strings.HasPrefix(job.File.Name, "Lathe test 10 seconds squares café, Привет, 日本語") || !strings.HasSuffix(job.File.Name, c.name) {
			t.Errorf("name %q", job.File.Name)
		}
		if p.Format.Tags["artist"] != "Test Workshop" {
			t.Errorf("tags %v", p.Format.Tags)
		}
	}
}

func TestE2EMP3(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	for _, rate := range []string{"128", "192", "320", "best"} {
		job, _ := a.finish(a.start("goodvideo00", "mp3", rate).ID)
		path, kind := a.save(job)
		p := ffprobe(t, path)
		if p.describe() != "audio:mp3 video:mjpeg:720" || kind != "audio/mpeg" { // the second stream is the cover
			t.Errorf("%s: got %q %s", rate, p.describe(), kind)
		}
		if rate != "best" && p.Streams[0].BitRate != rate+"000" {
			t.Errorf("%s: bit rate %s", rate, p.Streams[0].BitRate)
		}
		if p.Format.Tags["title"] != `Lathe test: 10 seconds / "squares" | café, Привет, 日本語` || p.Format.Tags["artist"] != "Test Workshop" {
			t.Errorf("tags %v", p.Format.Tags)
		}
		if p.Format.Tags["major_brand"] != "" {
			t.Errorf("container leftovers in tags: %v", p.Format.Tags)
		}
	}
}

func TestE2EProgressMoves(t *testing.T) {
	t.Setenv("BOBBIN_SHIM_RATE", "3M")
	a := startApp(t, "127.0.0.1:0", nil)
	_, seen := a.finish(a.start("slowvideo00", "mp4", "720").ID)
	var percents []float64
	var stages []string
	speed := 0.0
	for _, v := range seen {
		if len(percents) > 0 && v.Percent < percents[len(percents)-1] {
			t.Errorf("went backwards: %v after %v", v.Percent, percents)
		}
		if len(percents) == 0 || v.Percent != percents[len(percents)-1] {
			percents = append(percents, v.Percent)
		}
		if v.Stage != "" && !slices.Contains(stages, v.Stage) {
			stages = append(stages, v.Stage)
		}
		speed = max(speed, v.Speed)
	}
	if len(percents) < 6 || speed <= 0 || !slices.Contains(stages, "video") {
		t.Errorf("percents %v stages %v speed %v", percents, stages, speed)
	}
	t.Logf("percent: %v", percents)
	t.Logf("stages: %v", stages)
}

func TestE2EJoiningProgress(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	_, seen := a.finish(a.start("joinslowly0", "mp4", "720").ID)
	var joining []float64
	for _, v := range seen {
		if v.Stage == "joining" && (len(joining) == 0 || v.Percent != joining[len(joining)-1]) {
			joining = append(joining, v.Percent)
		}
	}
	if len(joining) < 4 || joining[len(joining)-1] <= 94 {
		t.Errorf("the bar should move while joining: %v", joining)
	}
	t.Logf("joining: %v", joining)
}

// needProcesses skips where the tests cannot see what is running.
func needProcesses(t *testing.T) {
	if _, err := os.Stat("/proc/self/cwd"); err != nil && runtime.GOOS != "windows" {
		t.Skip("needs /proc")
	}
}

// tasks asks Windows which programs run, as name and process id.
func tasks(filter ...string) (names []string) {
	out, _ := exec.Command("tasklist", append([]string{"/NH", "/FO", "CSV"}, filter...)...).Output()
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Split(line, `","`); len(f) > 2 {
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(f[0], `"`), ".exe"))
		}
	}
	return names
}

// processesIn lists programs still running with the job folder as theirs.
// Windows does not tell the folder, so there it lists every yt-dlp and FFmpeg.
func processesIn(dir string) (names []string) {
	if runtime.GOOS == "windows" {
		return slices.DeleteFunc(tasks(), func(n string) bool { return n != "ffmpeg" && n != "yt-dlp" && n != "shim" })
	}
	all, _ := filepath.Glob("/proc/[0-9]*")
	for _, p := range all {
		if cwd, err := os.Readlink(p + "/cwd"); err == nil && strings.HasPrefix(cwd, dir) {
			comm, _ := os.ReadFile(p + "/comm")
			names = append(names, strings.TrimSpace(string(comm)))
		}
	}
	return names
}

func alive(pid int) bool {
	if runtime.GOOS == "windows" {
		return len(tasks("/FI", "PID eq "+strconv.Itoa(pid))) > 0
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	_, after, _ := strings.Cut(string(b), ") ")
	return !strings.HasPrefix(after, "Z")
}

func (a *testApp) helperPID() int {
	a.t.Helper()
	b, _ := os.ReadFile(a.shim)
	for _, line := range strings.Split(string(b), "\n") {
		var e struct{ Helper int }
		if json.Unmarshal([]byte(line), &e) == nil && e.Helper > 0 {
			return e.Helper
		}
	}
	a.t.Fatal("the shim started no helper")
	return 0
}

func (a *testApp) assertGone(jobID string, helper int) {
	a.t.Helper()
	dir := filepath.Join(a.cfg.Dir, "job-"+jobID)
	deadline := time.Now().Add(5 * time.Second)
	for (len(processesIn(dir)) > 0 || alive(helper)) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if left := processesIn(dir); len(left) > 0 || alive(helper) {
		a.t.Errorf("still running: %v, helper alive: %v", left, alive(helper))
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		a.t.Errorf("job folder left behind: %v", err)
	}
}

func TestE2ECancelDownload(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	needProcesses(t)
	job := a.start("slowvideo00", "mp4", "720")
	a.follow(job.ID, func(v jobView) bool { return v.Stage == "video" && v.Percent > 0 })
	helper := a.helperPID()
	before := processesIn(filepath.Join(a.cfg.Dir, "job-"+job.ID))
	if len(before) < 2 || !alive(helper) {
		t.Fatalf("expected yt-dlp and its helper, got %v", before)
	}
	code, b, _ := a.call("POST", "/api/jobs/"+job.ID+"/cancel", nil)
	if code != 200 || decode[jobView](t, b).State != stateCancelled {
		t.Fatalf("cancel: %d %s", code, b)
	}
	t.Logf("running before cancel: %v", before)
	a.assertGone(job.ID, helper)
}

func TestE2EConversionProgressAndCancel(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	needProcesses(t)
	job := a.start("slowconvert", "mp3", "192")
	seen := a.follow(job.ID, func(v jobView) bool { return v.Stage == "converting" && v.Percent > 70 })
	last := seen[len(seen)-1]
	if last.ETA <= 0 {
		t.Errorf("no time left while converting: %+v", last)
	}
	helper := a.helperPID()
	before := processesIn(filepath.Join(a.cfg.Dir, "job-"+job.ID))
	if !slices.Contains(before, "ffmpeg") {
		t.Fatalf("FFmpeg should be running: %v", before)
	}
	t.Logf("converting at %v%%, running before cancel: %v", last.Percent, before)
	if code, b, _ := a.call("DELETE", "/api/jobs/"+job.ID, nil); code != 204 {
		t.Fatalf("delete: %d %s", code, b)
	}
	a.assertGone(job.ID, helper)
	if code, _, _ := a.call("GET", "/api/jobs/"+job.ID, nil); code != 404 {
		t.Errorf("a deleted job should be forgotten: %d", code)
	}
}

func TestE2EShutdownKillsAndCleans(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	needProcesses(t)
	done, _ := a.finish(a.start("goodvideo00", "mp3", "128").ID)
	job := a.start("slowvideo00", "mp4", "720")
	a.follow(job.ID, func(v jobView) bool { return v.Percent > 0 })
	helper := a.helperPID()
	a.srv.close()
	a.assertGone(job.ID, helper)
	left, _ := os.ReadDir(a.cfg.Dir)
	if len(left) != 0 {
		t.Errorf("left in the work folder after shutdown: %v (finished job %s)", left, done.ID)
	}
}

func TestE2EStartupCleansOnlyItsOwn(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"job-0123456789abcdef0123456789abcdef", "holiday photos", "cache", "job-applications"} {
		os.MkdirAll(filepath.Join(dir, name), 0o700)
	}
	startApp(t, "127.0.0.1:0", func(c *Config) { c.Dir = dir })
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"cache", "holiday photos", "job-applications", "yt-dlp-cache"}; !slices.Equal(names, want) {
		t.Errorf("got %v", names)
	}
}

// Every kind of failure has to reach the page as the right sentence.
func TestE2EErrors(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	for id, want := range map[string]string{
		"private0000": "private", "removed0000": "removed", "agegate0000": "age", "members0000": "members",
		"region00000": "region", "upcoming000": "upcoming", "botcheck000": "bot", "ratelimit00": "rate",
		"drmdrm00000": "drm", "network0000": "network", "outdated000": "outdated", "diskfull000": "disk_full",
		"noruntime00": "js_runtime", "mystery0000": "failed", "toolong0000": "too_long", "livestream0": "live",
	} {
		code, b, _ := a.call("POST", "/api/lookup", map[string]string{"url": link(id)})
		p := decode[apiError](t, b).Error
		if code < 400 || p.Code != want {
			t.Errorf("%s: %d %s, want %s", id, code, b, want)
			continue
		}
		if want != "too_long" && p.Message != sentences[want][0] {
			t.Errorf("%s: sentence %q", id, p.Message)
		}
		if strings.Contains(p.Details, "/home/") || strings.Contains(p.Details, a.cfg.Dir) {
			t.Errorf("%s: a path reached the page: %q", id, p.Details)
		}
	}
	// Failures that only show up once the download has started.
	for id, want := range map[string]string{"dlforbidden": "forbidden", "dlnetwork00": "network", "hugevideo00": "too_large", "private0000": "private"} {
		seen := a.follow(a.start(id, "mp4", "720").ID, nil)
		last := seen[len(seen)-1]
		if last.State != stateError || last.Error.Code != want {
			t.Errorf("%s: %s %+v, want %s", id, last.State, last.Error, want)
		}
		if _, err := os.Stat(filepath.Join(a.cfg.Dir, "job-"+last.ID)); !os.IsNotExist(err) {
			t.Errorf("%s: folder left behind", id)
		}
	}
	seen := a.follow(a.start("goodvideo00", "mp4", "480").ID, nil)
	if last := seen[len(seen)-1]; last.Error == nil || last.Error.Code != "no_quality" {
		t.Errorf("a quality that does not exist: %+v", last)
	}
	code, b, _ := a.call("POST", "/api/lookup", map[string]string{"url": "https://www.youtube.com/playlist?list=PL1"})
	if code != 422 || decode[apiError](t, b).Error.Code != "playlist" {
		t.Errorf("playlist: %d %s", code, b)
	}
}

func TestE2ELimits(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", func(c *Config) { c.MaxJobs, c.MaxQueue = 1, 1 })
	first := a.start("slowvideo00", "mp4", "720")
	second := a.start("goodvideo00", "mp3", "128")
	if second.State != stateQueued || second.Position != 1 {
		t.Errorf("second should wait: %+v", second)
	}
	code, b, _ := a.call("POST", "/api/jobs", map[string]any{"url": link("goodvideo00"), "format": "mp3", "quality": "128"})
	if code != 429 || decode[apiError](t, b).Error.Code != "busy" {
		t.Errorf("third: %d %s", code, b)
	}
	a.call("POST", "/api/jobs/"+first.ID+"/cancel", nil)
	a.finish(second.ID) // the queue moves on

	// Too big by the site's own numbers: refused before downloading.
	small := startApp(t, "127.0.0.1:0", func(c *Config) { c.MaxSize = 400 << 10 })
	seen := small.follow(small.start("goodvideo00", "mp3", "128").ID, nil)
	if last := seen[len(seen)-1]; last.State != stateDone {
		t.Errorf("an mp3 under the limit: %+v", last.Error)
	}
	seen = small.follow(small.start("goodvideo00", "mp4", "1080").ID, nil)
	if last := seen[len(seen)-1]; last.Error == nil || last.Error.Code != "too_large" {
		t.Errorf("over the limit: %+v", last)
	}
	// Bigger than promised: yt-dlp stops at the header, and failing that Bobbin stops it part way.
	for _, id := range []string{"liesmall000", "slowliar000"} {
		start := time.Now()
		job := small.start(id, "mp4", "720")
		seen = small.follow(job.ID, nil)
		if took := time.Since(start); took > 20*time.Second {
			t.Errorf("%s: stopped only after %v", id, took)
		}
		if last := seen[len(seen)-1]; last.Error == nil || last.Error.Code != "too_large" {
			t.Errorf("%s: %s %+v", id, last.State, last.Error)
		}
		if _, err := os.Stat(filepath.Join(small.cfg.Dir, "job-"+job.ID)); !os.IsNotExist(err) {
			t.Errorf("%s: folder left behind", id)
		}
	}

	full := startApp(t, "127.0.0.1:0", func(c *Config) { c.MinFree = 1 << 60 })
	seen = full.follow(full.start("goodvideo00", "mp3", "128").ID, nil)
	if last := seen[len(seen)-1]; last.Error == nil || last.Error.Code != "disk_full" {
		t.Errorf("no free space: %+v", last)
	}

	slow := startApp(t, "127.0.0.1:0", func(c *Config) { c.JobTimeout = 1500 * time.Millisecond })
	job := slow.start("slowvideo00", "mp4", "720")
	seen = slow.follow(job.ID, nil)
	if last := seen[len(seen)-1]; last.Error == nil || last.Error.Code != "job_timeout" {
		t.Errorf("over time: %+v", last)
	}
	slow.assertGone(job.ID, slow.helperPID())

	wait := startApp(t, "127.0.0.1:0", func(c *Config) { c.LookupTimeout = 500 * time.Millisecond })
	code, b, _ = wait.call("POST", "/api/lookup", map[string]string{"url": link("slowlookup0")})
	if code != 502 || decode[apiError](t, b).Error.Code != "timeout" {
		t.Errorf("slow look-up: %d %s", code, b)
	}
}

// Looking a link up again has to ask again, or a list that went stale could never be replaced.
func TestE2ELookupIsFresh(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", nil)
	has720 := func() bool {
		code, b, _ := a.call("POST", "/api/lookup", map[string]string{"url": link("qualitygone")})
		if code != 200 {
			t.Fatalf("look-up: %d %s", code, b)
		}
		return slices.ContainsFunc(decode[Video](t, b).MP4, func(q Quality) bool { return q.Q == 720 })
	}
	if !has720() || has720() {
		t.Error("the second look-up should show the new list")
	}
}

func TestE2EExpiry(t *testing.T) {
	a := startApp(t, "127.0.0.1:0", func(c *Config) { c.Keep, c.KeepAfterSave = time.Minute, 400*time.Millisecond })
	job, _ := a.finish(a.start("goodvideo00", "mp3", "128").ID)
	if job.ExpiresIn < 50 {
		t.Errorf("kept for %d s", job.ExpiresIn)
	}
	// Part of the file is not a save.
	req, _ := http.NewRequest("GET", a.base+"/api/jobs/"+job.ID+"/file", nil)
	req.Header.Set("Range", "bytes=0-99")
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 206 {
		t.Fatal(res, err)
	}
	res.Body.Close()
	time.Sleep(700 * time.Millisecond)
	a.save(job)
	time.Sleep(900 * time.Millisecond)
	code, b, _ := a.call("GET", "/api/jobs/"+job.ID, nil)
	if code != 200 || decode[jobView](t, b).State != stateExpired {
		t.Errorf("after saving: %d %s", code, b)
	}
	if code, _, _ := a.call("GET", "/api/jobs/"+job.ID+"/file", nil); code != 404 {
		t.Errorf("expired file: %d", code)
	}
	if _, err := os.Stat(filepath.Join(a.cfg.Dir, "job-"+job.ID)); !os.IsNotExist(err) {
		t.Errorf("folder left behind: %v", err)
	}
}

// TestUIServer is not a test: it keeps an app running for test/ui.mjs.
func TestUIServer(t *testing.T) {
	addr := os.Getenv("BOBBIN_UI_ADDR")
	if addr == "" {
		t.Skip("set BOBBIN_UI_ADDR to serve the app with test media")
	}
	if os.Getenv("BOBBIN_UI_SETUP") != "" {
		serveSetup(t, addr)
		return
	}
	a := startApp(t, addr, func(c *Config) {
		c.JobTimeout, c.Keep, c.KeepAfterSave = time.Hour, 30*time.Minute, 2*time.Minute
		if os.Getenv("BOBBIN_UI_MISSING") != "" {
			c.YTDLP, c.FFmpeg = "/nonexistent/yt-dlp", "/nonexistent/ffmpeg"
		}
	})
	t.Logf("serving %s", a.base)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
}

// The size on a button belongs to the file that yt-dlp then downloads, so both must pick the same one.
func TestE2EEstimateIsForTheChosenFormat(t *testing.T) {
	real := need(t)
	const media = "http://127.0.0.1:9/"
	video := func(id, protocol, codec string, tbr, size int) map[string]any {
		f := map[string]any{"format_id": id, "url": media + id, "ext": "mp4", "protocol": protocol, "vcodec": codec, "acodec": "none", "width": 1920, "height": 1080, "fps": 30, "tbr": tbr, "source_preference": -1}
		if size > 0 {
			f["filesize"] = size
		} else {
			f["manifest_url"] = media + "list.m3u8"
		}
		return f
	}
	sound := func(id, codec string, tbr, size int) map[string]any {
		return map[string]any{"format_id": id, "url": media + id, "ext": "m4a", "protocol": "https", "vcodec": "none", "acodec": codec, "tbr": tbr, "abr": tbr, "filesize": size, "source_preference": -1}
	}
	b, err := json.Marshal(map[string]any{
		"_type": "video", "id": "aaaaaaaaaaa", "title": "x", "duration": 1058, "extractor": "youtube", "extractor_key": "Youtube", "webpage_url": "https://www.youtube.com/watch?v=aaaaaaaaaaa",
		"_format_sort_fields": []string{"quality", "res", "fps", "hdr:12", "source", "vcodec", "channels", "acodec", "lang", "proto"}, // as for YouTube
		"formats": []any{
			video("270", "m3u8_native", "avc1.640028", 6050, 0), video("137", "https", "avc1.640028", 1710, 226_000_000),
			video("248", "https", "vp09.00.40.08", 1200, 158_000_000), video("614", "m3u8_native", "vp09.00.40.08", 3000, 0),
			sound("140", "mp4a.40.2", 129, 17_000_000), sound("139", "mp4a.40.5", 49, 6_000_000), sound("251", "opus", 140, 18_000_000),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "info.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) []byte {
		t.Helper()
		out, err := exec.Command(real, append(args, "--ignore-config", "--simulate", "--load-info-json", path)...).Output()
		if err != nil {
			t.Fatalf("yt-dlp: %v", err)
		}
		return out
	}
	if got := strings.TrimSpace(string(run("-f", formatSelector(1080), "--print", "%(format_id)s"))); got != "137+140" {
		t.Errorf("yt-dlp picks %s", got)
	}
	mp4, _, _ := summarise(decode[info](t, run("--dump-single-json")))
	if len(mp4) != 1 || mp4[0].Codec != "h264" || mp4[0].Size != 243_000_000 {
		t.Errorf("Bobbin shows %+v, want the size of 137+140", mp4)
	}
}
