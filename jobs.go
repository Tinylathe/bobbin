package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	stateQueued    = "queued"
	stateRunning   = "running"
	stateDone      = "done"
	stateError     = "error"
	stateCancelled = "cancelled"
	stateExpired   = "expired"
)

// How long a finished job's answer is remembered after its files are gone.
const forgetAfter = 6 * time.Hour

type job struct {
	id, videoID   string
	kind, quality string

	state, stage   string
	percent, speed float64
	eta            int
	video          *Video
	problem        *Problem

	dir, path, name string
	size            int64
	serving         int // downloads in flight; the file is not removed under them

	finished, expires time.Time
	cancel            context.CancelCauseFunc
	userCancel        bool
	changed           chan struct{} // closed and replaced on every change
	done              chan struct{} // closed when the job will not change on its own again
}

type fileView struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// jobView is the copy of a job that goes to the page.
type jobView struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Stage     string    `json:"stage"`
	Percent   float64   `json:"percent"`
	Speed     float64   `json:"speed"`
	ETA       int       `json:"eta"`
	Position  int       `json:"position"`
	Format    string    `json:"format"`
	Quality   string    `json:"quality"`
	Video     *Video    `json:"video,omitempty"`
	File      *fileView `json:"file,omitempty"`
	ExpiresIn int       `json:"expiresIn,omitempty"`
	Error     *Problem  `json:"error,omitempty"`
}

type manager struct {
	cfg Config
	y   *ytdlp
	log *log.Logger

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu      sync.Mutex
	jobs    map[string]*job
	queue   []*job
	running int
	closed  bool
	trash   []string // folders that could not be removed yet
}

func newManager(cfg Config, y *ytdlp, logger *log.Logger) *manager {
	ctx, stop := context.WithCancel(context.Background())
	m := &manager{cfg: cfg, y: y, log: logger, ctx: ctx, stop: stop, jobs: map[string]*job{}}
	m.clearDir() // whatever a crash or a power cut left behind
	os.MkdirAll(y.cacheDir, 0o700)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		tick := time.NewTicker(min(5*time.Second, max(cfg.KeepAfterSave/4, 50*time.Millisecond)))
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				m.sweep(now)
			}
		}
	}()
	return m
}

// ownDir matches only names Bobbin makes, because --dir may point somewhere with other things in it.
var ownDir = regexp.MustCompile(`^(job-[0-9a-f]{32}|yt-dlp-cache)$`)

// clearDir removes what earlier or current runs left in the work folder.
func (m *manager) clearDir() {
	entries, _ := os.ReadDir(m.cfg.Dir)
	for _, e := range entries {
		if e.IsDir() && ownDir.MatchString(e.Name()) {
			os.RemoveAll(filepath.Join(m.cfg.Dir, e.Name()))
		}
	}
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b) // documented never to fail
	return hex.EncodeToString(b)
}

func (m *manager) submit(videoID, kind, quality string) (jobView, *Problem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.running >= m.cfg.MaxJobs && len(m.queue) >= m.cfg.MaxQueue {
		return jobView{}, problem("busy")
	}
	j := &job{
		id: newID(), videoID: videoID, kind: kind, quality: quality,
		state: stateQueued, changed: make(chan struct{}), done: make(chan struct{}),
	}
	if c, ok := m.y.get(videoID); ok {
		j.video = &c.video
	}
	m.jobs[j.id] = j
	m.queue = append(m.queue, j)
	m.dispatch()
	return m.view(j), nil
}

// dispatch starts waiting jobs while there is room. The lock must be held.
func (m *manager) dispatch() {
	for !m.closed && m.running < m.cfg.MaxJobs && len(m.queue) > 0 {
		j := m.queue[0]
		m.queue = m.queue[1:]
		m.running++
		ctx, stopTimer := context.WithTimeoutCause(m.ctx, m.cfg.JobTimeout, problem("job_timeout"))
		ctx, cancel := context.WithCancelCause(ctx)
		j.cancel = cancel
		j.state, j.stage = stateRunning, "checking"
		j.dir = filepath.Join(m.cfg.Dir, "job-"+j.id)
		m.touch(j)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer stopTimer()
			defer cancel(nil)
			m.run(ctx, j)
		}()
	}
	for _, q := range m.queue {
		m.touch(q) // their place in the queue may have changed
	}
}

// touch wakes everyone watching a job. The lock must be held.
func (m *manager) touch(j *job) {
	close(j.changed)
	j.changed = make(chan struct{})
}

func (m *manager) update(j *job, f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f()
	m.touch(j)
}

func (m *manager) view(j *job) jobView {
	v := jobView{
		ID: j.id, State: j.state, Stage: j.stage, Format: j.kind, Quality: j.quality,
		Percent: float64(int(j.percent*10)) / 10, Speed: j.speed, ETA: j.eta,
		Video: j.video, Error: j.problem,
	}
	if j.state == stateQueued {
		v.Position = slices.Index(m.queue, j) + 1
	}
	if j.state == stateDone {
		v.File = &fileView{j.name, j.size}
		v.ExpiresIn = max(int(time.Until(j.expires).Seconds()+1), 1)
	}
	return v
}

// watch returns the job now and a channel that closes at its next change.
func (m *manager) watch(id string) (jobView, <-chan struct{}, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return jobView{}, nil, false
	}
	return m.view(j), j.changed, true
}

// end records the outcome. The lock must be held and the job's files already dealt with.
func (m *manager) end(j *job, state string, p *Problem) {
	j.state, j.problem, j.stage = state, p, ""
	j.speed, j.eta = 0, 0
	j.finished = time.Now()
	m.touch(j)
	close(j.done)
}

// discard removes a job's folder. Windows can refuse while a program that was just stopped or a
// virus scanner holds a file, so the sweeper tries again. The lock must be held.
func (m *manager) discard(dir string) {
	if os.RemoveAll(dir) != nil {
		m.trash = append(m.trash, dir)
	}
}

func (m *manager) run(ctx context.Context, j *job) {
	p := m.execute(ctx, j)

	m.mu.Lock()
	cancelled := j.userCancel || m.ctx.Err() != nil
	m.mu.Unlock()
	if cancelled || p != nil {
		// Windows can need a moment before it lets go of a stopped program's files.
		for try := 0; os.RemoveAll(j.dir) != nil && try < 20; try++ {
			time.Sleep(50 * time.Millisecond)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	cancelled = cancelled || j.userCancel || m.ctx.Err() != nil
	if cancelled || p != nil {
		m.discard(j.dir)
	}
	switch {
	case cancelled:
		m.end(j, stateCancelled, nil)
	case p != nil:
		m.log.Printf("job %.8s failed: %s", j.id, p.Code)
		m.end(j, stateError, p)
	default:
		m.log.Printf("job %.8s ready", j.id)
		j.percent = 100
		j.expires = time.Now().Add(m.cfg.Keep)
		m.end(j, stateDone, nil)
	}
	m.running--
	m.dispatch()
}

// mp3Estimate is the size of the finished file; "best" averages about 245 kbit/s.
func mp3Estimate(quality string, seconds int) int64 {
	kbps, err := strconv.Atoi(quality)
	if err != nil {
		kbps = 245
	}
	return int64(kbps) * 125 * int64(seconds)
}

func clock(d time.Duration) string {
	s := int(d.Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func lengthProblem(cfg Config, v Video) *Problem {
	length := time.Duration(v.Duration) * time.Second
	if cfg.MaxLength == 0 || length <= cfg.MaxLength {
		return nil
	}
	p := problem("too_long")
	p.Message = "This video runs " + clock(length) + ". Bobbin is set to accept up to " + clock(cfg.MaxLength) + "."
	return p
}

// execute does the work and returns nil once j.path holds the finished file.
func (m *manager) execute(ctx context.Context, j *job) *Problem {
	if m.y.tools().YTDLP == "" {
		return problem("no_ytdlp")
	}
	if m.y.tools().FFmpeg == "" {
		return problem("no_ffmpeg")
	}
	if err := os.MkdirAll(j.dir, 0o700); err != nil {
		return diskProblem(err)
	}

	video, p := m.y.recent(ctx, j.videoID)
	if p != nil {
		return causeOr(ctx, p)
	}
	if p := lengthProblem(m.cfg, video); p != nil {
		return p
	}

	var estimate int64
	split := 82.0 // share of the bar given to the picture when sizes are unknown
	if j.kind == "mp4" {
		q, _ := strconv.Atoi(j.quality)
		i := slices.IndexFunc(video.MP4, func(c Quality) bool { return c.Q == q })
		if i < 0 {
			return problem("no_quality")
		}
		c := video.MP4[i]
		estimate = c.Size
		if c.videoSize > 0 {
			split = 92 * float64(c.videoSize) / float64(c.videoSize+c.audioSize)
		}
	} else {
		if !video.Audio {
			return problem("no_quality")
		}
		estimate = mp3Estimate(j.quality, video.Duration)
	}
	if m.cfg.MaxSize > 0 && estimate > m.cfg.MaxSize {
		return problem("too_large")
	}
	// Joining and converting need the source and the result on disk together.
	if free, err := freeBytes(m.cfg.Dir); err == nil && free < m.cfg.MinFree+2*estimate {
		return problem("disk_full")
	}
	m.update(j, func() { j.video = &video })

	cmd := m.y.command(ctx, j.dir, m.y.downloadArgs(j.videoID, j.kind, j.quality, m.cfg.MaxSize))
	var stderr tail
	tooBig := false
	lines := &lineWriter{fn: func(line string) {
		if strings.Contains(line, "larger than max-filesize") {
			tooBig = true
		}
		m.progress(j, split, line)
	}}
	cmd.Stdout, cmd.Stderr = lines, &stderr

	stopMonitor := make(chan struct{})
	var monitor sync.WaitGroup
	monitor.Add(1)
	go func() {
		defer monitor.Done()
		m.monitor(j, video.Duration, stopMonitor)
	}()
	err := runTree(cmd)
	close(stopMonitor)
	monitor.Wait()

	if cause := causeOr(ctx, nil); cause != nil {
		return cause
	}
	if tooBig {
		return problem("too_large")
	}
	if err != nil {
		return m.y.failure(stderr.b)
	}

	path := filepath.Join(j.dir, "media."+j.kind)
	st, err := os.Stat(path)
	if err != nil {
		return m.y.failure(stderr.b)
	}
	if m.cfg.MaxSize > 0 && st.Size() > m.cfg.MaxSize {
		return problem("too_large")
	}
	suffix := j.quality + " kbps"
	if j.quality == "best" {
		suffix = ""
	}
	if j.kind == "mp4" {
		suffix = j.quality + "p"
		for _, c := range video.MP4 {
			if strconv.Itoa(c.Q) == j.quality {
				suffix = c.Label
			}
		}
	}
	m.update(j, func() { j.path, j.size, j.name = path, st.Size(), safeName(video.Title, suffix, j.kind) })
	return nil
}

func diskProblem(err error) *Problem {
	p := problem("disk_full")
	p.Message = "Bobbin cannot write to its temporary folder."
	var pe *os.PathError
	if errors.As(err, &pe) {
		p.Details = pe.Err.Error()
	}
	return p
}

// causeOr prefers the reason Bobbin stopped a run over whatever the dying program said.
func causeOr(ctx context.Context, fallback *Problem) *Problem {
	var p *Problem
	if errors.As(context.Cause(ctx), &p) {
		return p
	}
	return fallback
}

// lineWriter hands a program's output to fn one line at a time.
type lineWriter struct {
	buf []byte
	fn  func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	for _, c := range p {
		switch {
		case c == '\n' || c == '\r':
			if len(w.buf) > 0 {
				w.fn(string(w.buf))
				w.buf = w.buf[:0]
			}
		case len(w.buf) < 16<<10:
			w.buf = append(w.buf, c)
		}
	}
	return len(p), nil
}

type download struct {
	Status        string  `json:"status"`
	Downloaded    float64 `json:"downloaded_bytes"`
	Total         float64 `json:"total_bytes"`
	Estimate      float64 `json:"total_bytes_estimate"`
	Speed         float64 `json:"speed"`
	ETA           float64 `json:"eta"`
	FragmentIndex float64 `json:"fragment_index"`
	FragmentCount float64 `json:"fragment_count"`
}

func (d download) fraction() float64 {
	total := d.Total
	if total <= 0 {
		total = d.Estimate
	}
	switch {
	case d.Status == "finished":
		return 1
	case total > 0:
		return min(d.Downloaded/total, 1)
	case d.FragmentCount > 0:
		return min(d.FragmentIndex/d.FragmentCount, 1)
	}
	return 0
}

// parseDownload reads one line made by our --progress-template.
func parseDownload(line string) (vcodec string, d download, ok bool) {
	rest, ok := strings.CutPrefix(line, dlMark)
	if !ok {
		return "", d, false
	}
	vcodec, rest, ok = strings.Cut(rest, " ")
	if !ok || json.Unmarshal([]byte(rest), &d) != nil {
		return "", d, false
	}
	return vcodec, d, true
}

// stageFor names the step a post-processor line belongs to, if it is one worth showing.
func stageFor(line string) string {
	rest, ok := strings.CutPrefix(line, ppMark+"started ")
	if !ok {
		return ""
	}
	switch strings.TrimSpace(rest) {
	case "Merger":
		return "joining"
	case "ExtractAudio":
		return "converting"
	case "Metadata", "EmbedThumbnail":
		return "finishing"
	}
	return ""
}

// span is the part of the whole bar that a stage fills.
func span(kind, stage string, split float64) (from, to float64) {
	switch stage {
	case "video":
		return 0, split
	case "audio":
		if kind == "mp3" {
			return 0, 60
		}
		return split, 92
	case "converting":
		return 60, 96
	case "joining":
		return 92, 99
	case "finishing":
		return 99, 99
	}
	return 0, 0
}

func (m *manager) advance(j *job, stage string, percent float64) {
	j.stage = stage
	j.percent = max(j.percent, percent) // the bar never runs backwards
}

func (m *manager) progress(j *job, split float64, line string) {
	if vcodec, d, ok := parseDownload(line); ok {
		stage := "video"
		if j.kind == "mp3" || vcodec == "none" {
			stage = "audio"
		}
		from, to := span(j.kind, stage, split)
		m.update(j, func() {
			m.advance(j, stage, from+d.fraction()*(to-from))
			j.speed, j.eta = d.Speed, int(d.ETA)
		})
	} else if stage := stageFor(line); stage != "" {
		from, _ := span(j.kind, stage, split)
		m.update(j, func() {
			// Metadata also runs before anything is downloaded on some sites.
			if stage == "finishing" && j.percent < 50 {
				return
			}
			m.advance(j, stage, from)
			j.speed, j.eta = 0, 0
		})
	}
}

// readFFmpeg returns how far FFmpeg has got, in seconds of media, and how many times faster than real time.
func readFFmpeg(path string) (seconds, speed float64) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 2048 {
		f.Seek(-2048, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	for _, line := range strings.Split(string(b), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "out_time_us":
			if n, err := strconv.ParseFloat(value, 64); err == nil && n > 0 {
				seconds = n / 1e6
			}
		case "speed":
			speed, _ = strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(value, "x")), 64)
		}
	}
	return seconds, speed
}

func dirSize(dir string) (n int64) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		// Not e.Info: on Windows a folder listing keeps the old size of a file that is being written.
		if i, err := os.Lstat(filepath.Join(dir, e.Name())); err == nil {
			n += i.Size()
		}
	}
	return n
}

// monitor follows FFmpeg and stops a job that outgrows its limits.
func (m *manager) monitor(j *job, duration int, stop <-chan struct{}) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		m.mu.Lock()
		stage, cancel := j.stage, j.cancel
		m.mu.Unlock()
		if (stage == "joining" || stage == "converting") && duration > 0 {
			done, speed := readFFmpeg(filepath.Join(j.dir, progressFile))
			from, to := span(j.kind, stage, 0)
			m.update(j, func() {
				if j.stage != stage {
					return
				}
				m.advance(j, stage, from+min(done/float64(duration), 1)*(to-from))
				if speed > 0 {
					j.eta = int(max(float64(duration)-done, 0) / speed)
				}
			})
		}
		if i%4 != 0 {
			continue
		}
		downloading := stage == "video" || stage == "audio"
		if m.cfg.MaxSize > 0 && downloading && dirSize(j.dir) > m.cfg.MaxSize {
			cancel(problem("too_large"))
		}
		if free, err := freeBytes(m.cfg.Dir); err == nil && free < m.cfg.MinFree {
			cancel(problem("disk_full"))
		}
	}
}

// cancelJob stops a job and waits briefly for its processes to go.
func (m *manager) cancelJob(id string) bool {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return false
	}
	switch j.state {
	case stateQueued:
		m.queue = slices.DeleteFunc(m.queue, func(q *job) bool { return q == j })
		m.end(j, stateCancelled, nil)
	case stateRunning:
		j.userCancel = true
		j.cancel(context.Canceled)
	}
	m.mu.Unlock()
	select {
	case <-j.done:
	case <-time.After(10 * time.Second):
	}
	return true
}

// delete cancels if needed, removes the files and forgets the job.
func (m *manager) delete(id string) bool {
	if !m.cancelJob(id) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[id]; ok {
		if j.state == stateDone && j.serving > 0 {
			j.expires = time.Now() // the sweeper takes it once the transfer ends
			return true
		}
		if j.dir != "" {
			m.discard(j.dir)
		}
		delete(m.jobs, id)
		m.touch(j)
	}
	return true
}

// open lends out a finished file. release must be called, saying whether all of it was sent.
func (m *manager) open(id string) (path, name string, release func(sent bool), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, found := m.jobs[id]
	if !found || j.state != stateDone || !j.expires.After(time.Now()) {
		return "", "", nil, false
	}
	j.serving++
	return j.path, j.name, func(sent bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		j.serving--
		if soon := time.Now().Add(m.cfg.KeepAfterSave); sent && soon.Before(j.expires) {
			j.expires = soon
			m.touch(j)
		}
	}, true
}

// sweep removes expired files and, much later, the memory of the job.
func (m *manager) sweep(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trash = slices.DeleteFunc(m.trash, func(dir string) bool { return os.RemoveAll(dir) == nil })
	finished := 0
	for id, j := range m.jobs {
		if j.state == stateDone && !j.expires.After(now) && j.serving == 0 {
			// Windows can refuse while a scanner holds the file; the next sweep tries again.
			if os.RemoveAll(j.dir) == nil {
				j.state, j.finished = stateExpired, now
				m.touch(j)
			}
		}
		if j.state == stateError || j.state == stateCancelled || j.state == stateExpired {
			finished++
			if now.Sub(j.finished) > forgetAfter || finished > 200 {
				delete(m.jobs, id)
			}
		}
	}
}

func (m *manager) close() {
	m.mu.Lock()
	m.closed = true
	for _, j := range m.queue {
		m.end(j, stateCancelled, nil)
	}
	m.queue = nil
	m.mu.Unlock()
	m.stop() // kills every running process tree
	m.wg.Wait()
	m.clearDir()
}
