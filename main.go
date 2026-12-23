// Bobbin is a small web front end for yt-dlp and FFmpeg that runs on your own computer.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// version is replaced by release builds with -ldflags "-X main.version=1.2.3".
var version = "1.0.0"

// Config holds every setting. Each one has a flag and an environment variable.
type Config struct {
	Listen     string
	AllowHosts []string

	YTDLP     string
	FFmpeg    string
	JSRuntime string
	Dir       string

	MaxJobs  int
	MaxQueue int

	MaxLength time.Duration // 0 means no limit
	MaxSize   int64         // 0 means no limit
	MinFree   int64

	JobTimeout    time.Duration
	Keep          time.Duration
	KeepAfterSave time.Duration
	LookupTimeout time.Duration
}

func parseConfig(args []string, getenv func(string) string, out io.Writer) (Config, bool, error) {
	cfg := Config{LookupTimeout: 90 * time.Second}
	var allow, maxSize, minFree string
	var showVersion bool
	var envErrors []error

	fs := flag.NewFlagSet("bobbin", flag.ContinueOnError)
	fs.SetOutput(out)
	env := func(name, fallback string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return fallback
	}
	envInt := func(name string, fallback int) int {
		v := getenv(name)
		if v == "" {
			return fallback
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			envErrors = append(envErrors, fmt.Errorf("%s: %q is not a whole number", name, v))
		}
		return n
	}
	envDuration := func(name string, fallback time.Duration) time.Duration {
		v := getenv(name)
		if v == "" {
			return fallback
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			envErrors = append(envErrors, fmt.Errorf("%s: %q is not a duration such as 30m or 2h", name, v))
		}
		return d
	}

	fs.StringVar(&cfg.Listen, "listen", env("BOBBIN_LISTEN", "127.0.0.1:8080"), "address and port to serve on")
	fs.StringVar(&allow, "allow-host", env("BOBBIN_ALLOW_HOST", ""), "extra host names the page may be opened under, comma separated")
	fs.StringVar(&cfg.YTDLP, "yt-dlp", env("BOBBIN_YTDLP", "yt-dlp"), "path to yt-dlp")
	fs.StringVar(&cfg.FFmpeg, "ffmpeg", env("BOBBIN_FFMPEG", "ffmpeg"), "path to ffmpeg (ffprobe must be next to it)")
	fs.StringVar(&cfg.JSRuntime, "js-runtime", env("BOBBIN_JS_RUNTIME", "auto"), "auto, none, or deno, node, bun or quickjs with an optional :path")
	fs.StringVar(&cfg.Dir, "dir", env("BOBBIN_DIR", ""), "folder for temporary files (default: your cache folder)")
	fs.IntVar(&cfg.MaxJobs, "max-jobs", envInt("BOBBIN_MAX_JOBS", 2), "downloads that run at the same time")
	fs.IntVar(&cfg.MaxQueue, "max-queue", envInt("BOBBIN_MAX_QUEUE", 5), "downloads that may wait for a turn")
	fs.DurationVar(&cfg.MaxLength, "max-length", envDuration("BOBBIN_MAX_LENGTH", 3*time.Hour), "longest video to accept, 0 for no limit")
	fs.StringVar(&maxSize, "max-size", env("BOBBIN_MAX_SIZE", "4GB"), "largest download to accept, 0 for no limit")
	fs.StringVar(&minFree, "min-free", env("BOBBIN_MIN_FREE", "1GB"), "disk space to leave free")
	fs.DurationVar(&cfg.JobTimeout, "job-timeout", envDuration("BOBBIN_JOB_TIMEOUT", time.Hour), "longest a single download may take")
	fs.DurationVar(&cfg.Keep, "keep", envDuration("BOBBIN_KEEP", 30*time.Minute), "how long a finished file waits to be saved")
	fs.DurationVar(&cfg.KeepAfterSave, "keep-after-save", envDuration("BOBBIN_KEEP_AFTER_SAVE", 2*time.Minute), "how long a file stays after it has been saved")
	fs.BoolVar(&showVersion, "version", false, "print the version and exit")
	fs.Usage = func() {
		fmt.Fprint(out, "Bobbin saves YouTube videos you have the right to download, as MP4 or MP3.\n"+
			"It needs yt-dlp, FFmpeg and a JavaScript runtime such as Deno.\n\n"+
			"Usage: bobbin [settings]\n\n"+
			"Every setting can also be an environment variable, such as BOBBIN_MAX_SIZE for --max-size.\n\n")
		fs.VisitAll(func(f *flag.Flag) {
			fmt.Fprintf(out, "  --%s\n      %s", f.Name, f.Usage)
			if f.DefValue != "" && f.DefValue != "false" {
				fmt.Fprintf(out, " (default: %s)", f.DefValue)
			}
			fmt.Fprintln(out)
		})
	}

	if err := fs.Parse(args); err != nil {
		return cfg, false, err
	}
	if showVersion {
		return cfg, true, nil
	}
	if len(envErrors) > 0 {
		return cfg, false, errors.Join(envErrors...)
	}
	if fs.NArg() > 0 {
		return cfg, false, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	for _, h := range strings.Split(allow, ",") {
		if h = strings.TrimSpace(h); h != "" {
			cfg.AllowHosts = append(cfg.AllowHosts, h)
		}
	}
	switch name, _, _ := strings.Cut(cfg.JSRuntime, ":"); name {
	case "auto", "none", "deno", "node", "bun", "quickjs":
	default:
		return cfg, false, fmt.Errorf("js-runtime: %q is not auto, none, deno, node, bun or quickjs", name)
	}
	var err error
	if cfg.MaxSize, err = parseSize(maxSize); err != nil {
		return cfg, false, fmt.Errorf("max-size: %w", err)
	}
	if cfg.MinFree, err = parseSize(minFree); err != nil {
		return cfg, false, fmt.Errorf("min-free: %w", err)
	}
	switch {
	case cfg.MaxJobs < 1:
		return cfg, false, errors.New("max-jobs must be at least 1")
	case cfg.MaxQueue < 0:
		return cfg, false, errors.New("max-queue cannot be negative")
	case cfg.MaxLength < 0:
		return cfg, false, errors.New("max-length cannot be negative")
	case cfg.JobTimeout <= 0 || cfg.Keep <= 0 || cfg.KeepAfterSave <= 0:
		return cfg, false, errors.New("job-timeout, keep and keep-after-save must be more than zero")
	}
	return cfg, false, nil
}

// parseSize reads "0", "1500000", "500MB" or "4GB". Units are powers of 1024.
func parseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	t = strings.TrimSuffix(strings.TrimSuffix(t, "B"), "I")
	mult := int64(1)
	if n := len(t); n > 0 {
		if i := strings.IndexByte("KMGT", t[n-1]); i >= 0 {
			mult = 1 << (10 * (i + 1))
			t = t[:n-1]
		}
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil || !(v >= 0 && v*float64(mult) < 1<<62) {
		return 0, fmt.Errorf("%q is not a size such as 500MB or 4GB", s)
	}
	return int64(v * float64(mult)), nil
}

// defaultDir includes the address so that two copies have a folder each.
func defaultDir(addr net.Addr) string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	name := regexp.MustCompile(`[^0-9A-Za-z.]+`).ReplaceAllString(addr.String(), "-")
	return filepath.Join(base, "bobbin", "work-"+strings.Trim(name, "-"))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cfg, showVersion, err := parseConfig(args, os.Getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, "bobbin:", err)
		return 2
	}
	if showVersion {
		fmt.Fprintln(stdout, "bobbin", version)
		return 0
	}
	logger := log.New(stderr, "", log.LstdFlags)

	// Listen before touching the work folder, so a second copy on a busy port deletes nothing.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Fprintf(stderr, "bobbin: cannot listen on %s: %v\n", cfg.Listen, err)
		return 1
	}
	if cfg.Dir == "" {
		cfg.Dir = defaultDir(ln.Addr())
	}
	if cfg.Dir, err = filepath.Abs(cfg.Dir); err == nil {
		err = os.MkdirAll(cfg.Dir, 0o700)
	}
	if err != nil {
		fmt.Fprintln(stderr, "bobbin: cannot use the temporary folder:", err)
		return 1
	}
	// Bobbin clears this folder when it starts, so it must not belong to a copy that is running.
	unlock, err := lockFile(filepath.Join(cfg.Dir, "bobbin.lock"))
	if err != nil {
		fmt.Fprintf(stderr, "bobbin: another Bobbin is using %s. Stop it first, or give this one its own folder with --dir.\n", cfg.Dir)
		return 1
	}
	defer unlock()

	logger.Print("looking for yt-dlp, FFmpeg and a JavaScript runtime. The first time can take a minute.")
	refreshPath()
	tools := findTools(ctx, cfg)
	for _, p := range tools.Problems() {
		logger.Printf("warning: %s %s", p.Message, p.Hint)
	}

	app := newServer(cfg, tools, ln.Addr(), logger)
	srv := &http.Server{
		Handler:           app.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second, // slow routes extend this for themselves
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          logger,
	}
	srv.RegisterOnShutdown(app.stopStreams)

	if tcp, ok := ln.Addr().(*net.TCPAddr); ok && !tcp.IP.IsLoopback() {
		logger.Print("warning: listening beyond this computer. Anyone who can reach this port can use Bobbin, so put a password in front of it.")
	}
	logger.Printf("Bobbin %s is ready. Open http://%s in your browser. Press Ctrl+C to stop.", version, openAddr(ln.Addr()))

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	if ownWindow() {
		openPage("http://" + openAddr(ln.Addr()))
	}

	code := 0
	select {
	case <-ctx.Done():
		logger.Print("stopping")
	case err := <-failed:
		logger.Print("server error: ", err)
		code = 1
	}

	app.close() // stops downloads first, so their processes never outlive us
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		srv.Close()
	}
	return code
}

func openAddr(a net.Addr) string {
	host, port, err := net.SplitHostPort(a.String())
	if err != nil {
		return a.String()
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsUnspecified() || ip.IsLoopback()) {
		host = "localhost"
		if ip.IsLoopback() && ip.To4() != nil {
			host = "127.0.0.1"
		}
	}
	return net.JoinHostPort(host, port)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if code != 0 && ownWindow() {
		// The window would close before anyone could read why.
		fmt.Fprint(os.Stderr, "\nPress Enter to close this window.")
		fmt.Scanln()
	}
	os.Exit(code)
}
