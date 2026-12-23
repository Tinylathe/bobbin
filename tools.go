package main

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Versions below these lack options Bobbin relies on, or are too old for yt-dlp.
const minYTDLP = "2025.11.12"

var runtimeNames = []struct{ name, binary, min string }{
	{"deno", "deno", "2.3.0"},
	{"node", "node", "22.0.0"},
	{"bun", "bun", "1.2.11"},
	{"quickjs", "qjs", "2023.12.9"},
}

// Tools is what was found at start-up.
type Tools struct {
	YTDLP, FFmpeg string // absolute paths, empty when unusable
	JS            string // value for --js-runtimes, empty when there is none

	YTDLPVersion, FFmpegVersion, JSVersion string

	problems []*Problem
}

var (
	quickjsRe   = regexp.MustCompile(`\d{4}-\d\d-\d\d`)
	quickjsNGRe = regexp.MustCompile(`(?i)quickjs-ng version (\d+\.\d+\.\d+)`)
)

// quickjsVersion reads the help text of either QuickJS project and says whether yt-dlp can use it.
func quickjsVersion(help string) (version string, ok bool) {
	if m := quickjsNGRe.FindStringSubmatch(help); m != nil {
		return m[1], true
	}
	version = strings.ReplaceAll(quickjsRe.FindString(help), "-", ".")
	return version, version != "" && !older(version, "2023.12.9")
}

// Problems lists what is missing, in the words the page and the log both use.
func (t Tools) Problems() []*Problem { return t.problems }

// Ready reports whether downloads can work at all.
func (t Tools) Ready() bool { return t.YTDLP != "" && t.FFmpeg != "" }

var versionRe = regexp.MustCompile(`\d+(\.\d+)+`)

func lookPath(name string) string {
	p, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(p) // children run in the job folder
	if err != nil {
		return ""
	}
	return abs
}

func output(ctx context.Context, path string, args ...string) (string, error) {
	// The first start of yt-dlp on Windows is slow: it unpacks itself while the virus scanner looks on.
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout = &out
	cmd.WaitDelay = 3 * time.Second
	err := runTree(cmd)
	return out.String(), err
}

// older compares dotted version numbers field by field.
func older(v, min string) bool {
	a, b := strings.Split(v, "."), strings.Split(min, ".")
	for i := 0; i < len(b); i++ {
		x, y := 0, leadingInt(b[i])
		if i < len(a) {
			x = leadingInt(a[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func leadingInt(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// findTools looks for all three programs at the same time, because each one can be slow to answer.
func findTools(ctx context.Context, cfg Config) Tools {
	var y, f, js Tools
	var wg sync.WaitGroup
	wg.Go(func() { findYTDLP(ctx, cfg, &y) })
	wg.Go(func() { findFFmpeg(ctx, cfg, &f) })
	wg.Go(func() { findRuntime(ctx, cfg.JSRuntime, &js) })
	wg.Wait()
	return Tools{
		YTDLP: y.YTDLP, YTDLPVersion: y.YTDLPVersion,
		FFmpeg: f.FFmpeg, FFmpegVersion: f.FFmpegVersion,
		JS: js.JS, JSVersion: js.JSVersion,
		problems: slices.Concat(y.problems, f.problems, js.problems),
	}
}

func (t *Tools) add(code, message, hint string) {
	p := problem(code)
	if message != "" {
		p.Message = message
	}
	if hint != "" {
		p.Hint = hint
	}
	t.problems = append(t.problems, p)
}

func findYTDLP(ctx context.Context, cfg Config, t *Tools) {
	if p := lookPath(cfg.YTDLP); p == "" {
		t.add("no_ytdlp", "Bobbin cannot find yt-dlp.", "")
	} else if out, err := output(ctx, p, "--ignore-config", "--version"); err != nil {
		t.add("no_ytdlp", "", "")
	} else if v := strings.TrimSpace(out); older(v, minYTDLP) {
		t.add("no_ytdlp", "This yt-dlp ("+v+") is too old for Bobbin.", "Update yt-dlp, then restart Bobbin.")
	} else {
		t.YTDLP, t.YTDLPVersion = p, v
	}
}

func findFFmpeg(ctx context.Context, cfg Config, t *Tools) {
	if p := lookPath(cfg.FFmpeg); p == "" {
		t.add("no_ffmpeg", "Bobbin cannot find FFmpeg.", "")
	} else {
		probe := "ffprobe"
		if runtime.GOOS == "windows" {
			probe += ".exe"
		}
		version, err1 := output(ctx, p, "-hide_banner", "-version")
		encoders, err2 := output(ctx, p, "-hide_banner", "-encoders")
		_, err3 := output(ctx, filepath.Join(filepath.Dir(p), probe), "-hide_banner", "-version")
		switch {
		case err1 != nil || err2 != nil:
			t.add("no_ffmpeg", "", "")
		case err3 != nil:
			t.add("no_ffmpeg", "Bobbin cannot find ffprobe next to FFmpeg.", "")
		case !strings.Contains(encoders, "libmp3lame"):
			t.add("no_ffmpeg", "This FFmpeg cannot write MP3 files.", "Install a full FFmpeg build that includes libmp3lame, then restart Bobbin.")
		default:
			t.FFmpeg = p
			if f := strings.Fields(version); len(f) > 2 {
				t.FFmpegVersion = f[2]
			}
		}
	}

}

func findRuntime(ctx context.Context, want string, t *Tools) {
	if want == "none" {
		return
	}
	name, path, _ := strings.Cut(want, ":")
	tooOld := ""
	for _, r := range runtimeNames {
		if name != "auto" && name != r.name {
			continue
		}
		bin := path
		if bin == "" {
			bin = r.binary
		}
		p := lookPath(bin)
		if p == "" {
			continue
		}
		arg := "--version"
		if r.name == "quickjs" {
			arg = "--help" // it has no version flag and exits with an error
		}
		out, err := output(ctx, p, arg)
		v := versionRe.FindString(out)
		ok := err == nil && v != "" && !older(v, r.min)
		if r.name == "quickjs" {
			v, ok = quickjsVersion(out)
		}
		if !ok {
			tooOld = r.name + " " + v + " is too old. Version " + r.min + " or newer is needed."
			continue
		}
		t.JS, t.JSVersion = r.name+":"+p, r.name+" "+v
		return
	}
	p := problem("js_runtime")
	if tooOld != "" {
		p.Message, p.Hint = "The JavaScript runtime cannot be used: "+tooOld, "Install a current Deno, then restart Bobbin."
	} else {
		p.Message = "Bobbin cannot find a JavaScript runtime, so most YouTube videos will not work."
	}
	t.problems = append(t.problems, p)
}
