package main

import (
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// fixed and settled stand in for a set-up that has finished.
func fixed(tools Tools) func() Tools { return func() Tools { return tools } }

func settled(cfg Config, tools Tools) *toolbox {
	b := newToolbox(cfg, quiet())
	b.settle(tools, nil)
	return b
}

func quiet() *log.Logger { return log.New(io.Discard, "", 0) }

func TestParseVideoURL(t *testing.T) {
	const id = "dQw4w9WgXcQ"
	good := []string{
		"https://www.youtube.com/watch?v=" + id,
		"http://youtube.com/watch?v=" + id + "&t=42s&list=PL123",
		"youtube.com/watch?feature=share&v=" + id,
		"  https://m.youtube.com/watch?v=" + id + "\n",
		"https://music.youtube.com/watch?v=" + id,
		"https://youtu.be/" + id + "?si=abc",
		"youtu.be/" + id,
		"https://www.youtube.com/shorts/" + id,
		"https://www.youtube.com/live/" + id + "?feature=share",
		"https://www.youtube.com/embed/" + id,
		"https://www.youtube-nocookie.com/embed/" + id,
		"HTTPS://WWW.YOUTUBE.COM/watch?v=" + id,
		"https://www.youtube.com:443/watch?v=" + id,
		"https://www.youtube.com./watch?v=" + id,
		"//youtu.be/" + id,
	}
	for _, in := range good {
		if got, p := parseVideoURL(in); p != nil || got != id {
			t.Errorf("%q: got %q, %v", in, got, p)
		}
	}

	bad := map[string]string{
		"":                                       "invalid_url",
		"hello":                                  "invalid_url",
		"hello world":                            "invalid_url",
		"--exec=rm":                              "invalid_url",
		"file:///etc":                            "invalid_url",
		"ftp://youtube.com/watch?v=" + id:        "invalid_url",
		"https://user@youtube.com/watch?v=" + id: "invalid_url",
		"https://youtube.com:8080/watch?v=" + id: "invalid_url",
		"https://youtube.com\\@evil.com/watch":   "invalid_url",
		"https://vimeo.com/123":                  "not_youtube",
		"https://youtube.com.evil.com/watch?v=" + id:  "not_youtube",
		"https://evil-youtube.com/watch?v=" + id:      "not_youtube",
		"http://127.0.0.1/watch?v=" + id:              "not_youtube",
		"https://www.youtube.com/playlist?list=PL1":   "playlist",
		"https://www.youtube.com/embed/videoseries":   "playlist",
		"https://www.youtube.com/@somebody":           "channel",
		"https://www.youtube.com/channel/UC123":       "channel",
		"https://www.youtube.com/c/name":              "channel",
		"https://www.youtube.com/user/name":           "channel",
		"https://www.youtube.com/":                    "no_video",
		"https://www.youtube.com/results?q=x":         "no_video",
		"https://www.youtube.com/watch":               "no_video",
		"https://www.youtube.com/watch?v=short":       "no_video",
		"https://www.youtube.com/watch?v=" + id + "x": "no_video",
		"https://youtu.be/-e%20--fo":                  "no_video",
		"https://youtu.be/" + id + "/more":            "no_video",
	}
	for in, want := range bad {
		got, p := parseVideoURL(in)
		if p == nil || p.Code != want {
			t.Errorf("%q: got id %q problem %v, want %s", in, got, p, want)
		}
	}
}

func TestArgumentsKeepUserTextAfterDashes(t *testing.T) {
	y := &ytdlp{tools: fixed(Tools{YTDLP: "/x/yt-dlp", FFmpeg: "/x/ffmpeg", JS: "node:/x/node"}), cacheDir: "/x/cache"}
	id := "-abcdefghij" // a real id can start with a dash
	for name, args := range map[string][]string{
		"lookup": y.lookupArgs(id),
		"mp3":    y.downloadArgs(id, "mp3", "192", 1000),
		"mp4":    y.downloadArgs(id, "mp4", "720", 0),
	} {
		cut := slices.Index(args, "--")
		if cut != len(args)-2 || args[len(args)-1] != "https://www.youtube.com/watch?v="+id {
			t.Errorf("%s: the URL must be the only thing after --: %q", name, args)
		}
		for _, must := range []string{"--ignore-config", "--no-playlist", "--no-cookies", "--no-cookies-from-browser", "--no-plugin-dirs", "node:/x/node", "youtube:player_client=default,-web_embedded"} {
			if !slices.Contains(args[:cut], must) {
				t.Errorf("%s: missing %s", name, must)
			}
		}
		for _, a := range args {
			if a == "--cookies" || a == "--cookies-from-browser" || a == "--proxy" || a == "--exec" || a == "--allow-unplayable-formats" || a == "--no-check-certificates" {
				t.Errorf("%s: forbidden option %s", name, a)
			}
		}
	}
	mp3 := strings.Join(y.downloadArgs(id, "mp3", "192", 1000), " ")
	for _, must := range []string{"--audio-quality 192K", "--audio-format mp3", "--embed-metadata", "--embed-thumbnail", "--max-filesize 1000"} {
		if !strings.Contains(mp3, must) {
			t.Errorf("mp3: missing %q", must)
		}
	}
	if best := strings.Join(y.downloadArgs(id, "mp3", "best", 0), " "); !strings.Contains(best, "--audio-quality 0 ") || strings.Contains(best, "--max-filesize") {
		t.Errorf("best: %q", best)
	}
	sel := formatSelector(1080)
	if !strings.HasPrefix(sel, "bv[height=1080][width>=1080][vcodec^=avc1]+ba[acodec^=mp4a]/bv[width=1080][height>1080][vcodec^=avc1]") {
		t.Errorf("selector should try H.264 and AAC first: %s", sel)
	}
}

func TestValidChoice(t *testing.T) {
	for _, c := range [][2]string{{"mp3", "best"}, {"mp3", "320"}, {"mp4", "144"}, {"mp4", "4320"}} {
		if !validChoice(c[0], c[1]) {
			t.Errorf("%v should be accepted", c)
		}
	}
	for _, c := range [][2]string{{"mp3", "64"}, {"mp4", "best"}, {"mp4", "0720"}, {"mp4", "720]/b"}, {"mp4", "9999"}, {"webm", "720"}, {"", ""}} {
		if validChoice(c[0], c[1]) {
			t.Errorf("%v should be refused", c)
		}
	}
}

func TestProgressLines(t *testing.T) {
	codec, d, ok := parseDownload(`bobbin-dl avc1.64001f {"status": "downloading", "downloaded_bytes": 250, "total_bytes": 1000, "speed": 12.5, "eta": 3}`)
	if !ok || codec != "avc1.64001f" || d.fraction() != 0.25 || d.Speed != 12.5 || d.ETA != 3 {
		t.Errorf("got %q %+v %v", codec, d, ok)
	}
	_, d, _ = parseDownload(`bobbin-dl none {"status": "downloading", "downloaded_bytes": 10, "total_bytes": null, "total_bytes_estimate": 40.5, "speed": null}`)
	if f := d.fraction(); f < 0.24 || f > 0.25 {
		t.Errorf("estimate: %v", f)
	}
	_, d, _ = parseDownload(`bobbin-dl none {"status": "downloading", "downloaded_bytes": 10, "fragment_index": 3, "fragment_count": 4}`)
	if d.fraction() != 0.75 {
		t.Errorf("fragments: %v", d.fraction())
	}
	for _, line := range []string{"[download] 10%", "bobbin-dl", "bobbin-dl avc1 not-json"} {
		if _, _, ok := parseDownload(line); ok {
			t.Errorf("%q should not parse", line)
		}
	}
	for line, want := range map[string]string{
		"bobbin-pp started Merger":              "joining",
		"bobbin-pp started ExtractAudio":        "converting",
		"bobbin-pp started EmbedThumbnail":      "finishing",
		"bobbin-pp started ThumbnailsConvertor": "",
		"bobbin-pp finished Merger":             "",
	} {
		if got := stageFor(line); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
	m := &manager{}
	j := &job{kind: "mp4", changed: make(chan struct{})}
	m.progress(j, 80, `bobbin-dl avc1 {"downloaded_bytes": 50, "total_bytes": 100}`)
	m.progress(j, 80, `bobbin-dl none {"downloaded_bytes": 0, "total_bytes": 100}`)
	if j.stage != "audio" || j.percent != 80 {
		t.Errorf("after audio starts: %s %v", j.stage, j.percent)
	}
	m.progress(j, 80, `bobbin-dl avc1 {"downloaded_bytes": 1, "total_bytes": 100}`)
	if j.percent != 80 {
		t.Errorf("the bar went backwards: %v", j.percent)
	}
}

// yt-dlp can get past some age checks by itself. Bobbin says it does not, so both guards have to hold.
func TestAgeChecksAreRespected(t *testing.T) {
	in := info{Title: "x", AgeLimit: 18, Formats: []format{{VCodec: "avc1", ACodec: "mp4a", Height: 360}}}
	if _, _, p := describe("abcdefghijk", in); p == nil || p.Code != "age" {
		t.Errorf("an age-restricted video must be refused: %v", p)
	}
	in.AgeLimit = 0
	if _, _, p := describe("abcdefghijk", in); p != nil {
		t.Errorf("an ordinary video: %v", p)
	}
}

func TestMissingRuntimeIsNamed(t *testing.T) {
	vague := []byte("ERROR: [youtube] x: Requested format is not available.")
	if p := (&ytdlp{tools: fixed(Tools{})}).failure(vague); p.Code != "js_runtime" {
		t.Errorf("without a runtime: %s", p.Code)
	}
	if p := (&ytdlp{tools: fixed(Tools{JS: "deno:/x"})}).failure(vague); p.Code != "no_quality" {
		t.Errorf("with a runtime: %s", p.Code)
	}
}

func TestWorkFolderHasOneOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bobbin.lock")
	unlock, err := lockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockFile(path); err == nil {
		t.Error("two copies got the same folder")
	}
	unlock()
	again, err := lockFile(path)
	if err != nil {
		t.Fatalf("after the first copy stopped: %v", err)
	}
	again()
	a, b := defaultDir(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}), defaultDir(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 8080})
	if a == b || filepath.Base(a) != "work-127.0.0.1-8080" || filepath.Base(defaultDir(&net.TCPAddr{IP: net.IPv6loopback, Port: 80})) != "work-1-80" {
		t.Errorf("default folders: %s %s", a, b)
	}
}

// Windows refuses to delete a file that a program holds. The folder has to go a little later.
func TestHeldFolderIsRemovedLater(t *testing.T) {
	m := &manager{}
	dir := filepath.Join(t.TempDir(), "job")
	os.MkdirAll(dir, 0o700)
	f, err := os.Create(filepath.Join(dir, "media.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	m.discard(dir)
	if _, err := os.Stat(dir); runtime.GOOS == "windows" && err != nil {
		t.Log("Windows let go of an open file")
	}
	f.Close()
	m.sweep(time.Now())
	if _, err := os.Stat(dir); !os.IsNotExist(err) || len(m.trash) > 0 {
		t.Errorf("still there: %v %v", err, m.trash)
	}
}

func TestClassify(t *testing.T) {
	for output, want := range map[string]string{
		"ERROR: [youtube] x: Sign in to confirm you’re not a bot. Use --cookies":                                          "bot",
		"ERROR: [youtube] x: Please sign in. Use --cookies":                                                               "bot",
		"ERROR: [youtube] x: Sign in to confirm your age. This video may be inappropriate for some users.":                "age",
		"ERROR: [youtube] x: Private video. Sign in if you've been granted access":                                        "private",
		"ERROR: [youtube] x: Video unavailable. This video is private":                                                    "private",
		"ERROR: [youtube] x: Video unavailable":                                                                           "removed",
		"ERROR: [youtube] x: This video is not available.":                                                                "removed",
		"ERROR: [youtube] x: This video is no longer available due to a copyright claim by someone":                       "removed",
		"ERROR: [youtube] x: Video unavailable. The uploader has not made this video available in your country":           "region",
		"ERROR: [youtube] x: This video is available to this channel's members on level: Gold.":                           "members",
		"ERROR: [youtube] x: This video requires payment to watch.":                                                       "members",
		"ERROR: [youtube] x: Premieres in 3 hours":                                                                        "upcoming",
		"ERROR: [youtube] x: This live stream recording is not available.":                                                "live",
		"ERROR: [youtube] x: This video is DRM protected":                                                                 "drm",
		"ERROR: unable to download video data: HTTP Error 429: Too Many Requests":                                         "rate",
		"ERROR: [youtube] x: The current session has been rate-limited by YouTube for up to an hour.":                     "rate",
		"ERROR: unable to download video data: HTTP Error 403: Forbidden":                                                 "forbidden",
		"ERROR: [youtube] x: Unable to download webpage: <urlopen error [Errno -3] Temporary failure in name resolution>": "network",
		"ERROR: [youtube] x: Unable to download webpage: The read operation timed out":                                    "timeout",
		"ERROR: [youtube] x: Unable to download API page: [SSL: CERTIFICATE_VERIFY_FAILED]":                               "tls",
		"ERROR: unable to write data: [Errno 28] No space left on device":                                                 "disk_full",
		"ERROR: [youtube] x: nsig extraction failed":                                                                      "outdated",
		"ERROR: [youtube] x: Unable to extract initial data; please report this issue":                                    "outdated",
		"ERROR: Postprocessing: ffprobe and ffmpeg not found. Please install":                                             "no_ffmpeg",
		"ERROR: [youtube] x: Requested format is not available":                                                           "no_quality",
		"WARNING: No supported JavaScript runtime could be found.\nERROR: x: Requested format is not available":           "js_runtime",
		"WARNING: n challenge solving failed\nERROR: x: Requested format is not available":                                "outdated",
		"WARNING: something timed out once\nERROR: [youtube] x: Private video":                                            "private",
		"Traceback (most recent call last):\n  boom":                                                                      "failed",
		"": "failed",
	} {
		if got := classify(output).Code; got != want {
			t.Errorf("%q: got %s, want %s", output, got, want)
		}
	}
	for code, s := range sentences {
		if s[0] == "" || s[1] == "" || !strings.HasSuffix(s[0], ".") || !strings.HasSuffix(s[1], ".") {
			t.Errorf("%s needs two full sentences", code)
		}
	}
	for _, r := range rules {
		if _, ok := sentences[r.code]; !ok {
			t.Errorf("rule %s has no sentence", r.code)
		}
	}
}

func TestScrub(t *testing.T) {
	in := "ERROR: '/home/alice/.cache/bobbin/work-1/job-ab/media.part' and C:\\Users\\Alice Smith\\x\\y.part\n" +
		`  File "/usr/lib/python3/yt_dlp/x.py", line 2` + "\nGET https://host.example/videoplayback?ip=203.0.113.7&sig=abc failed (/srv/data/x)"
	out := scrub(in, "/home/alice")
	for _, leak := range []string{"alice", "/usr/lib", "203.0.113.7", "sig=abc", "/srv/data", "python3/"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q still shows in %q", leak, out)
		}
	}
	if !strings.Contains(out, "https://host.example/videoplayback?…") {
		t.Errorf("address lost: %q", out)
	}
	if out := scrub("ERROR: x: Private video. Use --cookies-from-browser or --cookies for the authentication\nnext"); out != "ERROR: x: Private video.\nnext" {
		t.Errorf("cookie advice: %q", out)
	}
	if n := utf8.RuneCountInString(scrub(strings.Repeat("é", 5000))); n > 1501 {
		t.Errorf("not cut: %d", n)
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"Plain title":             "Plain title.mp4",
		`a/b\c:d*e?f"g<h>i|j`:     "a b c d e f g h i j.mp4",
		"../../etc/passwd":        "etc passwd.mp4",
		"  ...hidden...  ":        "hidden.mp4",
		"line\nbreak\ttab\x00nul": "line break tabnul.mp4",
		"evil\u202egpj.exe":       "evilgpj.exe.mp4",
		"CON":                     "_CON.mp4",
		"nul.txt":                 "_nul.txt.mp4",
		"com1 ":                   "_com1.mp4",
		"Console":                 "Console.mp4",
		"":                        "video.mp4",
		"???":                     "video.mp4",
		"Привет 日本語 مرحبا":        "Привет 日本語 مرحبا.mp4",
		"family 👨\u200d👩\u200d👧":  "family 👨\u200d👩\u200d👧.mp4",
	} {
		if got := safeName(in, "", "mp4"); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	long := safeName(strings.Repeat("語", 500), "1080p", "mp4")
	if len(long) > 255 || !utf8.ValidString(long) || !strings.HasSuffix(long, " (1080p).mp4") {
		t.Errorf("long name: %d bytes %q", len(long), long)
	}
}

func TestContentDisposition(t *testing.T) {
	got := contentDisposition(`Zoë's "100%" 日.mp3`)
	want := `attachment; filename="Zo_'s _100__ _.mp3"; filename*=UTF-8''Zo%C3%AB%27s%20%22100%25%22%20%E6%97%A5.mp3`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if strings.ContainsAny(contentDisposition("a\r\nSet-Cookie: x"), "\r\n") {
		t.Error("line breaks must never reach a header")
	}
}

func TestConfig(t *testing.T) {
	env := map[string]string{"BOBBIN_MAX_SIZE": "500MB", "BOBBIN_MAX_JOBS": "4", "BOBBIN_KEEP": "5m", "BOBBIN_ALLOW_HOST": "a.example, b.example"}
	get := func(k string) string { return env[k] }
	cfg, _, err := parseConfig([]string{"--max-length", "10m", "--max-jobs", "3"}, get, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxSize != 500<<20 || cfg.MaxJobs != 3 || cfg.Keep != 5*time.Minute || cfg.MaxLength != 10*time.Minute ||
		!slices.Equal(cfg.AllowHosts, []string{"a.example", "b.example"}) || cfg.Listen != "127.0.0.1:8080" {
		t.Errorf("got %+v", cfg)
	}
	for _, args := range [][]string{{"--max-jobs", "0"}, {"--max-size", "lots"}, {"--keep", "0s"}, {"--max-queue", "-1"}, {"--max-size", "-1"}, {"--max-size", "NaN"}, {"--js-runtime", "python"}, {"stray"}} {
		if _, _, err := parseConfig(args, func(string) string { return "" }, io.Discard); err == nil {
			t.Errorf("%v should be refused", args)
		}
	}
	env = map[string]string{"BOBBIN_MAX_JOBS": "many"}
	if _, _, err := parseConfig(nil, get, io.Discard); err == nil {
		t.Error("a bad environment variable should be reported")
	}
	for in, want := range map[string]int64{"0": 0, "1234": 1234, "1KB": 1024, "1.5G": 3 << 29, "2GiB": 2 << 30, " 4 GB ": 4 << 30} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("%q: %d %v", in, got, err)
		}
	}
}

func TestSummarise(t *testing.T) {
	in := info{Duration: 100, Formats: []format{
		{VCodec: "none", ACodec: "none", Height: 27},
		{VCodec: "none", ACodec: "mp4a.40.2", TBR: 128},
		{VCodec: "none", ACodec: "opus", TBR: 160},
		{VCodec: "vp9", ACodec: "none", Width: 3840, Height: 2160, TBR: 9000, FormatNote: "2160p"},
		{VCodec: "av01.0", ACodec: "none", Width: 1920, Height: 1080, TBR: 3000},
		{VCodec: "avc1.64", ACodec: "none", Width: 1920, Height: 800, Filesize: 1000, FormatNote: "1080p"},
		{VCodec: "vp9", ACodec: "none", Width: 1920, Height: 800, TBR: 99999},
		{VCodec: "avc1.64", ACodec: "none", Width: 720, Height: 1280, TBR: 2000},
		{VCodec: "avc1.42", ACodec: "mp4a.40.2", Width: 640, Height: 360, TBR: 500},
		{VCodec: "avc1.64", ACodec: "none", Width: 1280, Height: 960, TBR: 1, HasDRM: true},
	}}
	got, audio, drm := summarise(in)
	var labels []string
	for _, c := range got {
		labels = append(labels, c.Label+" "+c.Codec+" "+c.AudioCodec)
	}
	want := []string{"2160p vp9 aac", "1080p av1 aac", "1080p h264 aac", "720p h264 aac", "360p h264 aac"}
	if !slices.Equal(labels, want) || !audio || drm {
		t.Errorf("got %q audio=%v drm=%v", labels, audio, drm)
	}
	if got[2].Q != 800 || got[2].Size != 1000+1600000 || got[3].Q != 720 {
		t.Errorf("sizes and keys: %+v %+v", got[2], got[3])
	}
	if _, _, drm := summarise(info{Formats: []format{{VCodec: "avc1", Height: 720, HasDRM: true}}}); !drm {
		t.Error("only protected formats means DRM")
	}
}

func TestThumbnailAddresses(t *testing.T) {
	s := &server{thumbAllowed: youtubeImage}
	for _, raw := range []string{"http://i.ytimg.com/a.jpg", "https://ytimg.com.evil.example/a.jpg", "https://evilytimg.com/a.jpg",
		"https://127.0.0.1/a.jpg", "https://i.ytimg.com:8443/a.jpg", "https://u@i.ytimg.com/a.jpg", "file:///etc/passwd"} {
		if _, _, err := s.fetchImage(t.Context(), raw); err == nil || err.Error() != "address not allowed" {
			t.Errorf("%s should be refused, got %v", raw, err)
		}
	}
}

func TestHostAndOrigin(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Dir: dir, MaxJobs: 1, Keep: time.Minute, KeepAfterSave: time.Minute, JobTimeout: time.Minute,
		Listen: "127.0.0.1:8080", AllowHosts: []string{"bobbin.example"}}
	app := newServer(cfg, settled(cfg, Tools{}), &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080}, quiet())
	defer app.close()
	h := app.handler()

	ask := func(method, host, origin, contentType string) int {
		r := httptest.NewRequest(method, "/api/jobs", strings.NewReader(`{}`))
		if method == "GET" {
			r = httptest.NewRequest(method, "/api/status", nil)
		}
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, host := range []string{"127.0.0.1:8080", "localhost:8080", "LOCALHOST", "[::1]:8080", "bobbin.example", "bobbin.example:8443"} {
		if code := ask("GET", host, "", ""); code != 200 {
			t.Errorf("host %s: %d", host, code)
		}
	}
	for _, host := range []string{"evil.example", "evil.example:8080", "127.0.0.1.evil.example", "192.168.1.5:8080", ""} {
		if code := ask("GET", host, "", ""); code != http.StatusMisdirectedRequest {
			t.Errorf("host %q should be refused: %d", host, code)
		}
	}
	const j = "application/json"
	if code := ask("POST", "localhost:8080", "http://localhost:8080", j+"; charset=utf-8"); code != 422 {
		t.Errorf("same origin should get as far as the body: %d", code)
	}
	if code := ask("POST", "bobbin.example", "https://bobbin.example", j); code != 422 {
		t.Errorf("behind a proxy: %d", code)
	}
	for _, c := range [][3]string{
		{"localhost:8080", "", j},
		{"localhost:8080", "null", j},
		{"localhost:8080", "https://evil.example", j},
		{"localhost:8080", "http://localhost:3000", j},
		{"localhost:8080", "http://localhost:8080", "text/plain"},
		{"localhost:8080", "http://localhost:8080", "application/x-www-form-urlencoded"},
		{"localhost:8080", "http://localhost:8080", ""},
	} {
		for _, method := range []string{"POST", "DELETE"} {
			if code := ask(method, c[0], c[1], c[2]); code != 403 {
				t.Errorf("%s %v should be refused: %d", method, c, code)
			}
		}
	}

	// On the network, an address is fine but an unknown name is still refused.
	lan := newHostPolicy(&net.TCPAddr{IP: net.IPv4zero, Port: 8080}, "0.0.0.0:8080", nil)
	if !lan.allows("192.168.1.5:8080") || !lan.allows("[fe80::1]:8080") || lan.allows("evil.example:8080") {
		t.Error("policy when listening on the network")
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.Host = "localhost"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	csp := w.Header().Get("Content-Security-Policy")
	if w.Code != 200 || !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("page headers: %d %v", w.Code, w.Header())
	}
}

func TestToolVersions(t *testing.T) {
	for _, c := range []struct {
		v, min string
		old    bool
	}{{"2026.12.12", minYTDLP, false}, {"2025.11.12", minYTDLP, false}, {"2025.9.26", minYTDLP, true}, {"22.24.0", "22.0.0", false}, {"20.1.0", "22.0.0", true}, {"2.3", "2.3.0", false}} {
		if older(c.v, c.min) != c.old {
			t.Errorf("older(%s, %s) != %v", c.v, c.min, c.old)
		}
	}
	// The two QuickJS projects number their versions differently, and yt-dlp takes any QuickJS-NG.
	for help, want := range map[string]string{"QuickJS version 2025-09-13\nusage: qjs": "2025.09.13", "QuickJS version 2021-03-27": "", "QuickJS-ng version 0.18.0\nusage: qjs": "0.18.0", "usage": ""} {
		if v, ok := quickjsVersion(help); ok != (want != "") || ok && v != want {
			t.Errorf("quickjsVersion(%q) = %q, %v", help, v, ok)
		}
	}
	tools := findTools(t.Context(), Config{YTDLP: "/nonexistent/yt-dlp", FFmpeg: "/nonexistent/ffmpeg", JSRuntime: "none"})
	if tools.Ready() || len(tools.Problems()) != 2 || tools.Problems()[0].Code != "no_ytdlp" || tools.Problems()[1].Code != "no_ffmpeg" {
		t.Errorf("got %+v", tools.Problems())
	}
}

// YouTube offers the same picture as a plain file and as a stream in pieces (m3u8). For the second kind
// yt-dlp only knows the highest bit rate, which can be several times the average.
func TestSizeIgnoresPeakBitRates(t *testing.T) {
	stream := format{VCodec: "avc1.640028", ACodec: "none", Width: 1920, Height: 1080, TBR: 6050, Protocol: "m3u8_native"}
	file := format{VCodec: "avc1.640028", ACodec: "none", Width: 1920, Height: 1080, TBR: 1710, Protocol: "https", Filesize: 226e6}
	sound := format{VCodec: "none", ACodec: "mp4a.40.2", TBR: 129, Protocol: "https", Filesize: 17e6}
	for name, c := range map[string]struct {
		formats []format
		want    int64
	}{
		"both kinds":      {[]format{sound, stream, file}, 243e6},
		"only the stream": {[]format{sound, stream}, 0},
	} {
		if got, _, _ := summarise(info{Duration: 1058, Formats: c.formats}); len(got) != 1 || got[0].Size != c.want {
			t.Errorf("%s: %+v, want a size of %d", name, got, c.want)
		}
	}
}
