package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFiles embed.FS

type server struct {
	cfg   Config
	box   *toolbox
	y     *ytdlp
	jobs  *manager
	hosts hostPolicy

	lookups chan struct{}
	streams chan struct{}
	done    chan struct{}
	once    sync.Once

	// thumbAllowed limits which addresses the picture proxy may fetch.
	thumbAllowed func(*url.URL) bool
}

func newServer(cfg Config, box *toolbox, addr net.Addr, logger *log.Logger) *server {
	y := &ytdlp{tools: box.Tools, cacheDir: filepath.Join(cfg.Dir, "yt-dlp-cache"), timeout: cfg.LookupTimeout, fresh: cfg.Setup && cfg.YTDLP == "yt-dlp"}
	return &server{
		cfg: cfg, box: box, y: y,
		jobs:         newManager(cfg, y, logger),
		hosts:        newHostPolicy(addr, cfg.Listen, cfg.AllowHosts),
		lookups:      make(chan struct{}, 3),
		streams:      make(chan struct{}, 32),
		done:         make(chan struct{}),
		thumbAllowed: youtubeImage,
	}
}

func (s *server) stopStreams() { s.once.Do(func() { close(s.done) }) }

func (s *server) close() {
	s.stopStreams()
	s.jobs.close()
}

// hostPolicy stops DNS rebinding: a web page that points its own name at this
// computer still sends that name as Host, and is refused.
type hostPolicy struct {
	names map[string]bool
	anyIP bool // when listening on the network, an address in Host cannot be rebound
}

func hostName(hostport string) string {
	h := hostport
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		h = host
	}
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

func newHostPolicy(addr net.Addr, listen string, extra []string) hostPolicy {
	p := hostPolicy{names: map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}}
	if t, ok := addr.(*net.TCPAddr); ok && !t.IP.IsLoopback() {
		p.anyIP = true
	}
	for _, h := range append(extra, listen) {
		if n := hostName(h); n != "" && n != "0.0.0.0" && n != "::" {
			p.names[n] = true
		}
	}
	return p
}

func (p hostPolicy) allows(host string) bool {
	n := hostName(host)
	return p.names[n] || p.anyIP && net.ParseIP(n) != nil
}

// sameOrigin reports whether a change was asked for by Bobbin's own page.
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && strings.EqualFold(u.Host, host)
}

func (s *server) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Cache-Control", "no-store")

		if !s.hosts.allows(r.Host) {
			http.Error(w, "Bobbin does not answer to this host name. Start it with --allow-host to add one.", http.StatusMisdirectedRequest)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// A JSON content type cannot be sent across sites without permission we never give.
			kind, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
			if !sameOrigin(r.Header.Get("Origin"), r.Host) || strings.TrimSpace(kind) != "application/json" {
				fail(w, http.StatusForbidden, problem("forbidden_app"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	s.static(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]any{"ok": true, "app": "bobbin", "ready": s.box.Tools().Ready()})
	})
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("POST /api/setup", s.setup)
	mux.HandleFunc("POST /api/lookup", s.lookup)
	mux.HandleFunc("POST /api/jobs", s.create)
	mux.HandleFunc("GET /api/jobs/{id}", s.show)
	mux.HandleFunc("GET /api/jobs/{id}/events", s.events)
	mux.HandleFunc("GET /api/jobs/{id}/file", s.file)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.cancel)
	mux.HandleFunc("DELETE /api/jobs/{id}", s.remove)
	mux.HandleFunc("GET /api/thumb/{video}", s.thumb)
	return s.protect(mux)
}

func (s *server) static(mux *http.ServeMux) {
	types := map[string]string{
		".html": "text/html; charset=utf-8", ".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8",
		".svg": "image/svg+xml", ".woff2": "font/woff2", ".txt": "text/plain; charset=utf-8",
	}
	root, _ := fs.Sub(webFiles, "web")
	entries, _ := fs.ReadDir(root, ".")
	for _, e := range entries {
		name := e.Name()
		body, _ := fs.ReadFile(root, name)
		etag := fmt.Sprintf(`"%.16x"`, sha256.Sum256(body))
		pattern := "GET /" + name
		if name == "index.html" {
			pattern = "GET /{$}"
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Content-Type", types[filepath.Ext(name)])
			h.Set("Cache-Control", "no-cache")
			h.Set("ETag", etag)
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
		})
	}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, p *Problem) {
	reply(w, status, map[string]*Problem{"error": p})
}

func statusFor(p *Problem) int {
	switch p.Code {
	case "bad_request":
		return http.StatusBadRequest
	case "not_found":
		return http.StatusNotFound
	case "busy":
		return http.StatusTooManyRequests
	case "no_ytdlp", "no_ffmpeg", "setting_up":
		return http.StatusServiceUnavailable
	case "network", "tls", "timeout":
		return http.StatusBadGateway
	}
	return http.StatusUnprocessableEntity
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(&struct{}{}) != io.EOF {
		fail(w, http.StatusBadRequest, problem("bad_request"))
		return false
	}
	return true
}

func (s *server) status(w http.ResponseWriter, r *http.Request) {
	tools, setup := s.box.Tools(), s.box.view()
	problems := tools.Problems()
	if problems == nil {
		problems = []*Problem{}
	}
	reply(w, http.StatusOK, map[string]any{
		"version":  version,
		"ready":    tools.Ready(),
		"setup":    setup,
		"problems": problems,
		"tools":    map[string]string{"ytdlp": tools.YTDLPVersion, "ffmpeg": tools.FFmpegVersion, "js": tools.JSVersion},
		"keep":     int(s.cfg.Keep.Seconds()),
		"keepSave": int(s.cfg.KeepAfterSave.Seconds()),
	})
}

// setup tries again after Bobbin could not fetch its programs.
func (s *server) setup(w http.ResponseWriter, r *http.Request) {
	s.box.retry()
	s.status(w, r)
}

func (s *server) lookup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if !readBody(w, r, &req) {
		return
	}
	id, p := parseVideoURL(req.URL)
	if p != nil {
		fail(w, statusFor(p), p)
		return
	}
	if p := s.box.unready(); p != nil {
		fail(w, statusFor(p), p)
		return
	}
	select {
	case s.lookups <- struct{}{}:
		defer func() { <-s.lookups }()
	default:
		fail(w, http.StatusTooManyRequests, problem("busy"))
		return
	}
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.cfg.LookupTimeout + 30*time.Second))
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.jobs.ctx, cancel)() // shutting down stops look-ups too

	video, p := s.y.lookup(ctx, id)
	if p == nil {
		p = lengthProblem(s.cfg, video)
	}
	if p != nil {
		fail(w, statusFor(p), p)
		return
	}
	reply(w, http.StatusOK, video)
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL     string `json:"url"`
		Format  string `json:"format"`
		Quality string `json:"quality"`
	}
	if !readBody(w, r, &req) {
		return
	}
	id, p := parseVideoURL(req.URL)
	switch {
	case p != nil:
	case !validChoice(req.Format, req.Quality):
		p = problem("bad_request")
	default:
		p = s.box.unready()
	}
	if p != nil {
		fail(w, statusFor(p), p)
		return
	}
	view, p := s.jobs.submit(id, req.Format, req.Quality)
	if p != nil {
		fail(w, statusFor(p), p)
		return
	}
	reply(w, http.StatusCreated, view)
}

func validChoice(format, quality string) bool {
	switch format {
	case "mp3":
		return quality == "best" || quality == "128" || quality == "192" || quality == "320"
	case "mp4":
		n, err := strconv.Atoi(quality)
		return err == nil && n >= 144 && n <= 4320 && strconv.Itoa(n) == quality
	}
	return false
}

func (s *server) show(w http.ResponseWriter, r *http.Request) {
	view, _, ok := s.jobs.watch(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, problem("not_found"))
		return
	}
	reply(w, http.StatusOK, view)
}

// events streams a job's progress until it stops changing.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	view, changed, ok := s.jobs.watch(id)
	if !ok {
		fail(w, http.StatusNotFound, problem("not_found"))
		return
	}
	select {
	case s.streams <- struct{}{}:
		defer func() { <-s.streams }()
	default:
		fail(w, http.StatusTooManyRequests, problem("busy"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no") // nginx would otherwise hold events back
	rc := http.NewResponseController(w)
	send := func(format string, args ...any) bool {
		rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	if !send("retry: 2000\n\n") {
		return
	}
	for {
		data, _ := json.Marshal(view)
		if !send("data: %s\n\n", data) || view.State != stateQueued && view.State != stateRunning {
			return
		}
	wait:
		for {
			select {
			case <-changed:
				break wait
			case <-ping.C:
				if !send(": ping\n\n") {
					return
				}
			case <-r.Context().Done():
				return
			case <-s.done:
				return
			}
		}
		time.Sleep(150 * time.Millisecond) // a few updates a second is plenty
		if view, changed, ok = s.jobs.watch(id); !ok {
			return
		}
	}
}

func (s *server) cancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.jobs.cancelJob(id) {
		fail(w, http.StatusNotFound, problem("not_found"))
		return
	}
	s.show(w, r)
}

func (s *server) remove(w http.ResponseWriter, r *http.Request) {
	if !s.jobs.delete(r.PathValue("id")) {
		fail(w, http.StatusNotFound, problem("not_found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sender counts what reaches the client and gives a slow one time, but not forever.
type sender struct {
	http.ResponseWriter
	rc      *http.ResponseController
	status  int
	written int64
}

func (s *sender) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *sender) Write(p []byte) (int, error) {
	s.rc.SetWriteDeadline(time.Now().Add(2 * time.Minute))
	n, err := s.ResponseWriter.Write(p)
	s.written += int64(n)
	return n, err
}

// reachedEnd reports whether this response delivered the last byte of the file.
func (s *sender) reachedEnd(size int64) bool {
	h := s.Header()
	if strconv.FormatInt(s.written, 10) != h.Get("Content-Length") || s.written == 0 {
		return false
	}
	return s.status == http.StatusOK ||
		s.status == http.StatusPartialContent && strings.HasSuffix(h.Get("Content-Range"), fmt.Sprintf("-%d/%d", size-1, size))
}

func (s *server) file(w http.ResponseWriter, r *http.Request) {
	path, name, release, ok := s.jobs.open(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, problem("not_found"))
		return
	}
	sent := false
	defer func() { release(sent) }()
	f, err := os.Open(path)
	if err != nil {
		fail(w, http.StatusNotFound, problem("not_found"))
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, http.StatusNotFound, problem("not_found"))
		return
	}
	kind := "video/mp4"
	if filepath.Ext(path) == ".mp3" {
		kind = "audio/mpeg"
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Disposition", contentDisposition(name))
	out := &sender{ResponseWriter: w, rc: http.NewResponseController(w), status: http.StatusOK}
	http.ServeContent(out, r, "", time.Time{}, f)
	sent = r.Method == http.MethodGet && out.reachedEnd(st.Size())
}

func youtubeImage(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && u.User == nil && u.Port() == "" &&
		(host == "img.youtube.com" || strings.HasSuffix(host, ".ytimg.com"))
}

const maxThumb = 4 << 20

func (s *server) fetchImage(ctx context.Context, raw string) ([]byte, string, error) {
	u, err := url.Parse(raw)
	if err != nil || !s.thumbAllowed(u) {
		return nil, "", errors.New("address not allowed")
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 2 || !s.thumbAllowed(req.URL) {
				return errors.New("redirect not allowed")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("status %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxThumb+1))
	if err != nil {
		return nil, "", err
	}
	// Trust the bytes, not the header.
	kind := http.DetectContentType(data)
	if len(data) > maxThumb || kind != "image/jpeg" && kind != "image/png" && kind != "image/webp" {
		return nil, "", errors.New("not an acceptable image")
	}
	return data, kind, nil
}

// thumb fetches the picture so the browser never contacts YouTube.
func (s *server) thumb(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("video")
	c, ok := s.y.get(id)
	if !ok || c.thumbURL == "" {
		http.NotFound(w, r)
		return
	}
	data, kind := c.thumb, c.thumbTyp
	if data == nil {
		var err error
		data, kind, err = s.fetchImage(r.Context(), c.thumbURL)
		if err != nil {
			// The list yt-dlp gives can name sizes that do not exist; this one always does.
			data, kind, err = s.fetchImage(r.Context(), "https://i.ytimg.com/vi/"+id+"/hqdefault.jpg")
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
		s.y.setThumb(id, data, kind)
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write(data)
}
