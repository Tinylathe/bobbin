package main

import (
	"net/url"
	"regexp"
	"strings"
)

var videoIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

var youtubeHosts = map[string]bool{
	"youtube.com": true, "www.youtube.com": true, "m.youtube.com": true, "music.youtube.com": true,
	"youtu.be":             true,
	"youtube-nocookie.com": true, "www.youtube-nocookie.com": true,
}

// canonicalURL is the only form of a link that is ever handed to yt-dlp.
func canonicalURL(id string) string { return "https://www.youtube.com/watch?v=" + id }

// parseVideoURL takes what the user pasted and returns just the video id.
func parseVideoURL(raw string) (string, *Problem) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 2000 || strings.ContainsAny(s, " \t\r\n\\") {
		return "", problem("invalid_url")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + strings.TrimPrefix(s, "//")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Opaque != "" {
		return "", problem("invalid_url")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if !youtubeHosts[host] {
		if !strings.Contains(host, ".") {
			return "", problem("invalid_url")
		}
		return "", problem("not_youtube")
	}
	if p := u.Port(); p != "" && p != "443" && p != "80" {
		return "", problem("invalid_url")
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	id := ""
	switch {
	case host == "youtu.be":
		if len(parts) == 1 {
			id = parts[0]
		}
	case parts[0] == "watch" && len(parts) == 1 && !strings.HasSuffix(host, "nocookie.com"):
		id = u.Query().Get("v")
	case len(parts) == 2 && (parts[0] == "shorts" || parts[0] == "live" || parts[0] == "embed"):
		id = parts[1]
		if id == "videoseries" {
			return "", problem("playlist")
		}
	case parts[0] == "playlist":
		return "", problem("playlist")
	case strings.HasPrefix(parts[0], "@") || parts[0] == "channel" || parts[0] == "c" || parts[0] == "user":
		return "", problem("channel")
	default:
		return "", problem("no_video")
	}
	if !videoIDRe.MatchString(id) {
		return "", problem("no_video")
	}
	return id, nil
}
