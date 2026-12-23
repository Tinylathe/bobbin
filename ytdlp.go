package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Video is what the page shows after a look-up.
type Video struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Title     string    `json:"title"`
	Channel   string    `json:"channel"`
	Duration  int       `json:"duration"`
	Thumbnail string    `json:"thumbnail"`
	MP4       []Quality `json:"mp4"`
	Audio     bool      `json:"audio"`
}

// Quality is one MP4 choice. Q is the shorter side of the picture in pixels.
type Quality struct {
	Q          int    `json:"q"`
	Label      string `json:"label"`
	Codec      string `json:"codec"` // h264, vp9, av1 or other
	AudioCodec string `json:"audioCodec"`
	Size       int64  `json:"size,omitempty"` // estimate, 0 when yt-dlp does not know
	videoSize  int64
	audioSize  int64
}

type info struct {
	Type       string  `json:"_type"`
	Title      string  `json:"title"`
	Channel    string  `json:"channel"`
	Uploader   string  `json:"uploader"`
	Duration   float64 `json:"duration"`
	IsLive     bool    `json:"is_live"`
	LiveStatus string  `json:"live_status"`
	Thumbnail  string  `json:"thumbnail"`
	Thumbnails []struct {
		URL   string `json:"url"`
		Width int    `json:"width"`
	} `json:"thumbnails"`
	AgeLimit int      `json:"age_limit"`
	Formats  []format `json:"formats"`
}

type format struct {
	VCodec         string  `json:"vcodec"`
	ACodec         string  `json:"acodec"`
	Width          int     `json:"width"`
	Height         int     `json:"height"`
	Filesize       float64 `json:"filesize"`
	FilesizeApprox float64 `json:"filesize_approx"`
	TBR            float64 `json:"tbr"`
	Protocol       string  `json:"protocol"`
	FormatNote     string  `json:"format_note"`
	HasDRM         any     `json:"has_drm"` // true, false, or "maybe"
}

// size is what the file will weigh, or 0 when nobody can tell. For a stream in pieces, TBR is the
// highest bit rate and not the average, so it says nothing about the size.
func (f format) size(duration float64) int64 {
	switch {
	case f.Filesize > 0:
		return int64(f.Filesize)
	case f.FilesizeApprox > 0:
		return int64(f.FilesizeApprox)
	case strings.HasPrefix(f.Protocol, "m3u8") || strings.Contains(f.Protocol, "dash"):
		return 0
	}
	return int64(f.TBR * 1000 / 8 * duration)
}

var labelRe = regexp.MustCompile(`^(\d{3,4}p)`)

func codecName(v string) string {
	switch {
	case strings.HasPrefix(v, "avc1") || strings.HasPrefix(v, "h264"):
		return "h264"
	case strings.HasPrefix(v, "vp9") || strings.HasPrefix(v, "vp09"):
		return "vp9"
	case strings.HasPrefix(v, "av01"):
		return "av1"
	}
	return "other"
}

// codecRank mirrors the order of the format selector: what plays most widely comes first.
var codecRank = map[string]int{"h264": 3, "vp9": 2, "av1": 1, "other": 0}

// summarise reduces yt-dlp's format list to the choices Bobbin offers. The list is in yt-dlp's own order,
// the best last, so among equals the later one is what a download gets.
func summarise(in info) (mp4 []Quality, hasAudio, allDRM bool) {
	var drm, open int
	var audio *format
	audioIsAAC := false
	type pick struct {
		f     format
		video bool // video-only, so audio is downloaded separately
	}
	best := map[int]pick{}
	for _, f := range in.Formats {
		if f.HasDRM == true {
			drm++
			continue
		}
		v := f.VCodec != "none" && f.Height > 0
		a := f.ACodec != "none" && f.ACodec != ""
		if !v && !a {
			continue // storyboards
		}
		open++
		if a {
			hasAudio = true
		}
		if a && !v {
			aac := strings.HasPrefix(f.ACodec, "mp4a")
			if audio == nil || (aac && !audioIsAAC) || aac == audioIsAAC {
				c := f
				audio, audioIsAAC = &c, aac
			}
		}
		if !v {
			continue
		}
		q := f.Height
		if f.Width > 0 && f.Width < f.Height {
			q = f.Width
		}
		if q < 144 {
			continue
		}
		cand := pick{f, !a}
		old, ok := best[q]
		rank := func(p pick) [2]int {
			sep := 0
			if p.video {
				sep = 1
			}
			return [2]int{sep, codecRank[codecName(p.f.VCodec)]}
		}
		if ok {
			n, o := rank(cand), rank(old)
			if n[0] < o[0] || n[0] == o[0] && n[1] < o[1] {
				continue
			}
		}
		best[q] = cand
	}

	for q, p := range best {
		c := Quality{Q: q, Label: strconv.Itoa(q) + "p", Codec: codecName(p.f.VCodec)}
		if m := labelRe.FindString(p.f.FormatNote); m != "" {
			c.Label = m
		}
		c.videoSize = p.f.size(in.Duration)
		acodec := p.f.ACodec
		if p.video && audio != nil {
			acodec = audio.ACodec
			c.audioSize = audio.size(in.Duration)
		}
		switch {
		case strings.HasPrefix(acodec, "mp4a") || acodec == "aac":
			c.AudioCodec = "aac"
		case strings.HasPrefix(acodec, "opus"):
			c.AudioCodec = "opus"
		case acodec == "none" || acodec == "":
			c.AudioCodec = "none"
		default:
			c.AudioCodec = "other"
		}
		if c.videoSize > 0 {
			c.Size = c.videoSize + c.audioSize
		}
		mp4 = append(mp4, c)
	}
	sort.Slice(mp4, func(i, j int) bool { return mp4[i].Q > mp4[j].Q })
	return mp4, hasAudio, drm > 0 && open == 0
}

// formatSelector asks for H.264 with AAC first and settles for less only when there is no other way.
func formatSelector(q int) string {
	wide := fmt.Sprintf("[height=%d][width>=%d]", q, q)
	tall := fmt.Sprintf("[width=%d][height>%d]", q, q)
	var s []string
	for _, pair := range [][2]string{
		{"[vcodec^=avc1]", "[acodec^=mp4a]"}, {"[vcodec^=avc1]", ""},
		{"[vcodec^=vp]", "[acodec^=mp4a]"}, {"[vcodec^=vp]", ""},
		{"", "[acodec^=mp4a]"}, {"", ""},
	} {
		s = append(s, "bv"+wide+pair[0]+"+ba"+pair[1], "bv"+tall+pair[0]+"+ba"+pair[1])
	}
	// A file that already holds both, then a silent video. The last two are for sources without a width.
	s = append(s, "b"+wide, "b"+tall, "bv"+wide, "bv"+tall, fmt.Sprintf("b[height=%d]", q), fmt.Sprintf("bv[height=%d]", q))
	return strings.Join(s, "/")
}

// ytdlp knows how to call the program and remembers recent look-ups.
type ytdlp struct {
	tools    func() Tools
	cacheDir string
	timeout  time.Duration
	fresh    bool // Bobbin keeps yt-dlp up to date itself

	mu    sync.Mutex
	cache map[string]*cached
}

type cached struct {
	video    Video
	thumbURL string
	thumb    []byte
	thumbTyp string
	at       time.Time
}

const (
	cacheTTL  = time.Hour
	cacheSize = 64
)

// commonArgs keep the user's own yt-dlp setup, plugins and cookies out of the run.
func (y *ytdlp) commonArgs() []string {
	a := []string{
		"--ignore-config", "--no-plugin-dirs", "--no-cookies", "--no-cookies-from-browser",
		"--no-playlist", "--color", "never", "--encoding", "utf-8",
		"--cache-dir", y.cacheDir,
		"--socket-timeout", "30", "--retries", "3", "--fragment-retries", "3", "--extractor-retries", "1",
		// By default yt-dlp answers YouTube's age and sign-in checks by asking again as an embedded
		// player, which gets past some of them. Bobbin takes no for an answer.
		"--extractor-args", "youtube:player_client=default,-web_embedded",
	}
	if js := y.tools().JS; js != "" {
		a = append(a, "--no-js-runtimes", "--js-runtimes", js)
	}
	return a
}

func (y *ytdlp) lookupArgs(id string) []string {
	return append(y.commonArgs(), "--dump-single-json", "--", canonicalURL(id))
}

const (
	dlMark = "bobbin-dl "
	ppMark = "bobbin-pp "
)

func (y *ytdlp) downloadArgs(id, kind, quality string, maxSize int64) []string {
	a := append(y.commonArgs(),
		"--newline", "--progress", "--no-mtime",
		"--ffmpeg-location", y.tools().FFmpeg,
		"--progress-template", "download:"+dlMark+"%(info.vcodec)s %(progress.{status,downloaded_bytes,total_bytes,total_bytes_estimate,speed,eta,fragment_index,fragment_count})j",
		"--progress-template", "postprocess:"+ppMark+"%(progress.status)s %(progress.postprocessor)s",
		"--embed-metadata",
	)
	if maxSize > 0 {
		a = append(a, "--max-filesize", strconv.FormatInt(maxSize, 10))
	}
	if kind == "mp3" {
		rate := quality + "K"
		if quality == "best" {
			rate = "0" // highest variable bit rate
		}
		a = append(a, "-f", "ba/b", "-x", "--audio-format", "mp3", "--audio-quality", rate,
			"--embed-thumbnail", "--convert-thumbnails", "jpg",
			// The progress file is how Bobbin follows a conversion; -map_metadata drops container leftovers.
			"--postprocessor-args", "ExtractAudio+ffmpeg_o:-progress "+progressFile+" -map_metadata -1")
	} else {
		q, _ := strconv.Atoi(quality)
		a = append(a, "-f", formatSelector(q), "--merge-output-format", "mp4", "--remux-video", "mp4",
			"--postprocessor-args", "Merger+ffmpeg_o:-progress "+progressFile)
	}
	return append(a, "-o", "media.%(ext)s", "--", canonicalURL(id))
}

const progressFile = "ffmpeg.progress"

// command prepares a child that can be stopped along with everything it starts.
func (y *ytdlp) command(ctx context.Context, dir string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, y.tools().YTDLP, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8", "PYTHONUTF8=1", "PYTHONUNBUFFERED=1", "DENO_NO_UPDATE_CHECK=1")
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// tail keeps the end of a stream, which is where yt-dlp puts its errors.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 64<<10 {
		t.b = append(t.b[:0], t.b[len(t.b)-32<<10:]...)
	}
	return len(p), nil
}

type capped struct {
	bytes.Buffer
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if c.Len()+len(p) > 32<<20 {
		c.over = true
		return len(p), nil
	}
	return c.Buffer.Write(p)
}

func (y *ytdlp) scrub(s string) string {
	home, _ := os.UserHomeDir()
	return scrub(s, filepath.Dir(y.cacheDir), home)
}

// failure explains a run that ended badly.
func (y *ytdlp) failure(stderr []byte) *Problem {
	p := classify(string(stderr))
	if y.tools().JS == "" && (p.Code == "no_quality" || p.Code == "outdated") {
		p = problem("js_runtime") // the likeliest reason, and yt-dlp does not always say it
	}
	p.Details = y.scrub(string(stderr))
	return y.advise(p)
}

// advise replaces "update yt-dlp" where Bobbin does that by itself.
func (y *ytdlp) advise(p *Problem) *Problem {
	if y.fresh && (p.Code == "outdated" || p.Code == "forbidden") {
		p.Hint = "Close Bobbin and start it again: it gets the newest yt-dlp when it starts. If that does not help, YouTube has probably changed something. A fix usually takes a few days."
	}
	return p
}

func (y *ytdlp) get(id string) (cached, bool) {
	y.mu.Lock()
	defer y.mu.Unlock()
	c, ok := y.cache[id]
	if !ok || time.Since(c.at) > cacheTTL {
		return cached{}, false
	}
	return *c, true
}

func (y *ytdlp) put(c *cached) {
	y.mu.Lock()
	defer y.mu.Unlock()
	if y.cache == nil {
		y.cache = map[string]*cached{}
	}
	if len(y.cache) >= cacheSize {
		oldest := ""
		for id, e := range y.cache {
			if oldest == "" || e.at.Before(y.cache[oldest].at) {
				oldest = id
			}
		}
		delete(y.cache, oldest)
	}
	y.cache[c.video.ID] = c
}

func (y *ytdlp) setThumb(id string, data []byte, typ string) {
	y.mu.Lock()
	defer y.mu.Unlock()
	if c, ok := y.cache[id]; ok {
		c.thumb, c.thumbTyp = data, typ
	}
}

// recent answers from memory when it can, so that a download does not ask YouTube twice.
func (y *ytdlp) recent(ctx context.Context, id string) (Video, *Problem) {
	if c, ok := y.get(id); ok {
		return c.video, nil
	}
	return y.lookup(ctx, id)
}

// lookup asks yt-dlp about one video.
func (y *ytdlp) lookup(ctx context.Context, id string) (Video, *Problem) {
	if y.tools().YTDLP == "" {
		return Video{}, problem("no_ytdlp")
	}
	tctx, cancel := context.WithTimeout(ctx, y.timeout)
	defer cancel()
	cmd := y.command(tctx, filepath.Dir(y.cacheDir), y.lookupArgs(id))
	var stdout capped
	var stderr tail
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := runTree(cmd)
	switch {
	case ctx.Err() != nil:
		return Video{}, problem("failed")
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		return Video{}, problem("timeout")
	case err != nil:
		return Video{}, y.failure(stderr.b)
	}
	var in info
	if stdout.over || json.Unmarshal(stdout.Bytes(), &in) != nil {
		p := problem("outdated")
		p.Details = y.scrub(string(stderr.b))
		return Video{}, y.advise(p)
	}
	v, thumb, p := describe(id, in)
	if p != nil {
		p.Details = y.scrub(string(stderr.b))
		return Video{}, y.advise(p)
	}
	y.put(&cached{video: v, thumbURL: thumb, at: time.Now()})
	return v, nil
}

// describe turns yt-dlp's answer into what the page needs, or says why it cannot be downloaded.
func describe(id string, in info) (Video, string, *Problem) {
	switch {
	case in.Type == "playlist" || in.Type == "multi_video":
		return Video{}, "", problem("playlist")
	case in.LiveStatus == "is_upcoming":
		return Video{}, "", problem("upcoming")
	case in.IsLive || in.LiveStatus == "is_live" || in.LiveStatus == "post_live":
		return Video{}, "", problem("live")
	case in.AgeLimit >= 18:
		return Video{}, "", problem("age")
	}
	v := Video{ID: id, URL: canonicalURL(id), Title: in.Title, Channel: in.Channel, Duration: int(math.Round(in.Duration))}
	if v.Title == "" {
		v.Title = "Untitled video"
	}
	if v.Channel == "" {
		v.Channel = in.Uploader
	}
	var allDRM bool
	v.MP4, v.Audio, allDRM = summarise(in)
	if allDRM {
		return Video{}, "", problem("drm")
	}
	if len(v.MP4) == 0 && !v.Audio {
		return Video{}, "", problem("outdated")
	}
	thumb := pickThumbnail(in)
	if thumb != "" {
		v.Thumbnail = "/api/thumb/" + id
	}
	return v, thumb, nil
}

// pickThumbnail takes the largest JPEG or WebP up to 1280 wide.
func pickThumbnail(in info) string {
	best, width := "", -1
	for _, t := range in.Thumbnails {
		u, err := url.Parse(t.URL)
		if err != nil || t.Width > 1280 || t.Width <= width {
			continue
		}
		if ext := strings.ToLower(filepath.Ext(u.Path)); ext == ".jpg" || ext == ".webp" {
			best, width = t.URL, t.Width
		}
	}
	if best == "" || width <= 0 {
		if in.Thumbnail != "" {
			return in.Thumbnail
		}
	}
	return best
}
