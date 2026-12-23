package main

import (
	"regexp"
	"strings"
)

// Problem is an error as the page shows it: what happened, what to do, and the raw text.
type Problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
	Details string `json:"details,omitempty"`
}

func (p *Problem) Error() string { return p.Code }

var sentences = map[string][2]string{
	"invalid_url":   {"That does not look like a video link.", "Copy the address of one YouTube video and paste it here."},
	"not_youtube":   {"Bobbin only works with YouTube links.", "Paste a link from youtube.com or youtu.be."},
	"playlist":      {"That link is a playlist, not one video.", "Open a video in the playlist and copy that video's link."},
	"channel":       {"That link is a channel, not one video.", "Open one of its videos and copy that video's link."},
	"no_video":      {"That link does not point to a video.", "Open the video on YouTube and copy the address from there."},
	"private":       {"This video is private.", "Bobbin does not sign in. If the video is yours, make it unlisted in YouTube Studio and try again."},
	"removed":       {"This video has been removed or is not available.", "Check the link in your browser. If it does not play there, it cannot be downloaded."},
	"age":           {"This video is age-restricted.", "YouTube shows it only to signed-in adults, and Bobbin does not sign in. If it is yours, download it from YouTube Studio."},
	"members":       {"This video is only for members or paying viewers.", "Bobbin does not sign in, so it cannot download it."},
	"region":        {"This video is blocked in the country you are connecting from.", "Bobbin does not get around region blocks."},
	"live":          {"This live stream has not finished.", "Wait until it has ended and YouTube has processed it, then try again."},
	"upcoming":      {"This video has not started yet.", "Try again after it has been shown."},
	"bot":           {"YouTube asked for proof that you are not a bot.", "Wait a while and try again, ideally from a home internet connection. Bobbin does not sign in or work around this check."},
	"rate":          {"YouTube is refusing requests because there have been too many.", "Wait an hour or so before trying again."},
	"drm":           {"This video is protected by DRM, so Bobbin will not download it.", "Bobbin never removes copy protection."},
	"no_quality":    {"That quality is not available for this video.", "Look the link up again and choose another quality."},
	"too_long":      {"This video is longer than Bobbin is set to accept.", "To allow longer videos, start Bobbin with a larger --max-length."},
	"too_large":     {"This download is larger than Bobbin is set to accept.", "Choose a lower quality, or start Bobbin with a larger --max-size."},
	"disk_full":     {"There is not enough free disk space.", "Free some space on this computer, then try again."},
	"network":       {"Bobbin could not reach YouTube.", "Check your internet connection, then try again."},
	"tls":           {"The secure connection to YouTube failed.", "A proxy or antivirus program may be inspecting traffic. Check it, and check this computer's date and time."},
	"outdated":      {"yt-dlp could not read this video. It is probably out of date.", "Update yt-dlp, restart Bobbin and try again."},
	"forbidden":     {"YouTube refused to send the video.", "Try again. If it keeps happening, update yt-dlp and restart Bobbin."},
	"js_runtime":    {"yt-dlp needs a JavaScript runtime to read YouTube.", "Install Deno, then restart Bobbin."},
	"no_ytdlp":      {"Bobbin cannot run yt-dlp.", "Install the latest yt-dlp, then restart Bobbin."},
	"no_ffmpeg":     {"Bobbin cannot run FFmpeg.", "Install FFmpeg (with ffprobe), then restart Bobbin."},
	"setting_up":    {"Bobbin is still getting ready.", "Wait until it has finished, then try again."},
	"setup_network": {"Bobbin could not download %s.", "Check your internet connection, then try again. Bobbin goes on from where it stopped."},
	"setup_damaged": {"%s did not arrive in one piece, so Bobbin threw it away.", "Try again. If it keeps happening, an antivirus program or proxy may be changing downloads."},
	"setup_gone":    {"GitHub no longer has the %s that this Bobbin asks for.", "Get the newest Bobbin from its download page, then start that one."},
	"setup_blocked": {"%s was downloaded, but Windows does not run it.", "An antivirus program may have blocked it. Look there, then try again."},
	"setup_folder":  {"Bobbin could not save %s on this computer.", "Details shows what Windows said. An antivirus program may be holding on to the files. Try again."},
	"timeout":       {"YouTube took too long to answer.", "Check your connection and try again."},
	"job_timeout":   {"The download took longer than the time limit.", "Choose a lower quality, or start Bobbin with a larger --job-timeout."},
	"busy":          {"Bobbin is busy with other requests.", "Wait for one to finish, then try again."},
	"failed":        {"The download did not work.", "Try again. Details shows what yt-dlp reported."},
	"bad_request":   {"Bobbin did not understand that request.", "Reload the page and try again."},
	"not_found":     {"Bobbin no longer has that download.", "Look the link up and start it again."},
	"forbidden_app": {"Bobbin refused this request.", "Open Bobbin at its own address and try again."},
}

func problem(code string) *Problem {
	s, ok := sentences[code]
	if !ok {
		code, s = "failed", sentences["failed"]
	}
	return &Problem{Code: code, Message: s[0], Hint: s[1]}
}

// rules match lower-cased yt-dlp output. The first match wins, so narrow causes come first.
var rules = []struct {
	code  string
	needs []string
}{
	{"bot", []string{"not a bot", "captcha challenge"}},
	{"rate", []string{"http error 429", "too many requests", "rate-limited", "rate limited"}},
	{"drm", []string{"drm protected", "drm-protected", "drm protection", "is drm"}},
	{"age", []string{"confirm your age", "age-restricted", "age restricted", "inappropriate for some users"}},
	{"members", []string{"members-only", "members only", "channel's members", "join this channel", "members on level", "requires payment", "premium members"}},
	{"private", []string{"private video", "video is private"}},
	{"bot", []string{"please sign in"}},
	{"region", []string{"in your country", "geo restrict", "geo-restrict", "from your location"}},
	{"upcoming", []string{"live event will begin", "premieres in", "premiere will begin"}},
	{"live", []string{"live stream recording is not available", "is a live stream", "live event has ended"}},
	{"disk_full", []string{"no space left", "not enough space on the disk", "errno 28", "disk quota exceeded"}},
	{"removed", []string{"video unavailable", "video is unavailable", "video is not available", "has been removed", "no longer available", "has been terminated", "does not exist", "http error 404", "http error 410"}},
	{"no_ffmpeg", []string{"ffmpeg not found", "ffmpeg is not installed", "ffprobe not found", "ffprobe and ffmpeg not found"}},
	{"js_runtime", []string{"no supported javascript runtime"}},
	{"tls", []string{"certificate_verify_failed", "certificate verify failed", "[ssl:"}},
	{"network", []string{"getaddrinfo", "name or service not known", "temporary failure in name resolution", "nodename nor servname", "network is unreachable", "connection refused", "connection reset", "no route to host", "failed to resolve", "remote end closed connection", "unable to connect to proxy", "tunnel connection failed", "transporterror", "did not get any data"}},
	{"timeout", []string{"timed out"}},
	{"outdated", []string{"nsig", "n challenge", "signature extraction", "signature solving", "only images are available"}},
	{"forbidden", []string{"http error 403"}},
	{"no_quality", []string{"requested format is not available"}},
	{"network", []string{"unable to download webpage", "unable to download api page", "unable to download video data"}},
	{"outdated", []string{"unable to extract", "failed to extract", "please report this issue"}},
}

func matchRule(text string) string {
	low := strings.ToLower(text)
	for _, r := range rules {
		for _, n := range r.needs {
			if strings.Contains(low, n) {
				return r.code
			}
		}
	}
	return ""
}

// classify turns yt-dlp's stderr into a Problem. ERROR lines decide; warnings only
// help when the error itself is vague, such as a missing format caused by no runtime.
func classify(output string) *Problem {
	var errs []string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "ERROR:") {
			errs = append(errs, line)
		}
	}
	code := matchRule(strings.Join(errs, "\n"))
	if code == "" || code == "no_quality" {
		if c := matchRule(output); c == "js_runtime" || c == "outdated" || code == "" {
			if c != "" {
				code = c
			}
		}
	}
	if code == "" {
		code = "failed"
	}
	return problem(code)
}

var (
	// yt-dlp suggests handing over cookies, which Bobbin does not do.
	cookieHintRe = regexp.MustCompile(`(?m)[ \t]*(Use --cookies|See +https://github\.com/yt-dlp/yt-dlp/wiki/FAQ#how-do-i-pass-cookies)[^\n]*`)
	urlQueryRe   = regexp.MustCompile(`(https?://[^\s?'"]+)\?[^\s'"]+`)
	absPathRe    = regexp.MustCompile(`(^|[\s'"=(\[])(?:[A-Za-z]:\\|/)(?:[^\s'":/\\)\]]+[/\\])+[^\s'":)\]]*`)
)

// scrub removes folder names and signed query strings before text reaches the page.
func scrub(text string, known ...string) string {
	for _, k := range known {
		if len(k) > 1 {
			text = strings.ReplaceAll(text, k, "…")
		}
	}
	text = cookieHintRe.ReplaceAllString(text, "")
	text = urlQueryRe.ReplaceAllString(text, "$1?…")
	text = absPathRe.ReplaceAllString(text, "${1}…")
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > 1500 {
		text = "…" + string(r[len(r)-1500:])
	}
	return text
}
