package embed

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// orphanSleep is the least time llama-server idles before it drops the model
// from memory by itself (--sleep-idle-seconds). It also does so while its
// owner lives, and /health does not count as activity, so the flag follows
// IdleStop (sleepSeconds): it is what unloads the model of a server whose
// RagCode process was killed, where the system does not end the child with its
// parent (Windows, macOS); the next RagCode start removes the process (sweep,
// run by NewLlama).
const orphanSleep = 10 * time.Minute

// sleepMargin is how long after IdleStop llama-server's own sleep may fire, so
// that it never comes before our own stop.
const sleepMargin = time.Minute

// sleepSeconds is the value of --sleep-idle-seconds: at least orphanSleep and
// IdleStop plus sleepMargin; -1, which llama-server reads as "disabled", with
// IdleNever.
func (l *Llama) sleepSeconds() int {
	d := l.idle()
	// d+sleepMargin would wrap negative: an idle time that long is "never".
	if d < 0 || d > math.MaxInt64-sleepMargin {
		return -1
	}
	return int(max(orphanSleep, d+sleepMargin) / time.Second)
}

// server is one running llama-server.
type server struct {
	cmd   *exec.Cmd
	base  string        // http://127.0.0.1:<port>
	key   string        // API key; besides the server's environment only the record holds it
	done  chan struct{} // closed once the process has exited
	tail  *tailBuf      // the end of its output, for error messages
	ready bool          // /health has answered 200
	cpu   bool          // started with --device none, after a start on the GPU failed
	rec   string        // path of the record sweep reads
	began time.Time     // when the process was started
	long  atomic.Bool   // it has read a text over longText and holds the memory for it
}

func (s *server) exited() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// record is what a running server leaves on disk, so that another RagCode
// process can search with it (borrow), and remove it if its owner was killed.
type record struct {
	Owner  int    `json:"owner"`  // pid of the RagCode process
	Server int    `json:"server"` // pid of llama-server
	Port   int    `json:"port"`
	Key    string `json:"key"`
	// ModelPath is the model file as given to llama-server, which repeats it in
	// /props. Not in serves: a borrower may keep the same file elsewhere.
	ModelPath string `json:"model_path"`
	serves
}

func (l *Llama) lock(ctx context.Context) error {
	select {
	case l.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
}

var (
	errFetching = fmt.Errorf("%w: %w", ErrUnavailable, ErrFetching)
	errClosed   = fmt.Errorf("%w: the embedder is closed", ErrUnavailable)
)

// lockUnlessFetching is lock for a call that must not wait for a download:
// the lock is held by the call that waits for it, so this gives up with
// ErrFetching as soon as one runs, and waits only for what takes seconds.
func (l *Llama) lockUnlessFetching(ctx context.Context) error {
	for {
		// Ensure runs for an instant at every start, even with the files in
		// place: only a download that is really needed counts.
		if l.fetchOn.Load() && !l.rt.Installed() {
			return errFetching
		}
		select {
		case l.sem <- struct{}{}:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// setState records what Status reports; a non-empty err replaces the last
// start failure, and reaching "running" clears it.
func (l *Llama) setState(state, err string) {
	l.stMu.Lock()
	defer l.stMu.Unlock()
	l.state = state
	if err != "" || state == "running" {
		l.lastErr = err
	}
}

// acquire returns the running server, starting it when needed, and counts
// the caller as a user until release. A warm-up (warm) never downloads and
// leaves no failure in Status.
func (l *Llama) acquire(ctx context.Context, warm bool) (*server, error) {
	if l.bg.Err() != nil { // else the lock below may lose to the cancel of bg
		return nil, errClosed
	}
	// Close ends the wait too: a call may wait for a model load up to
	// loadCeiling, and Close needs the lock this call holds while it waits.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(l.bg, cancel)()
	lock := l.lock
	if fetchWaitDisabled(ctx) {
		lock = l.lockUnlessFetching
	}
	if err := lock(ctx); err != nil {
		return nil, err
	}
	defer func() { <-l.sem }()
	if l.closed {
		return nil, errClosed
	}
	for l.srv == nil || !l.srv.ready || l.srv.exited() {
		cpu := l.gpuFailed()
		if l.srv != nil && l.srv.exited() {
			l.drop()
		}
		if l.srv == nil {
			l.setState("starting", "")
			if err := l.start(ctx, warm, cpu); err != nil {
				if l.fetch != nil { // the caller gave up; the download goes on
					return nil, err
				}
				if warm {
					l.setState("", "")
				} else {
					l.setState("", err.Error())
				}
				return nil, err
			}
		}
		// A caller that gives up leaves the load running: the next one waits
		// for the same server instead of starting the load again.
		if err := l.srv.waitReady(ctx, l.client); err != nil {
			if l.gpuFailed() {
				continue
			}
			if l.srv.exited() || errors.Is(err, errLoadCeiling) {
				if l.vulkan() && !l.srv.cpu {
					err = fmt.Errorf("%w (set embed_runtime: cpu in config.yaml to run without the GPU)", err)
				}
				if warm {
					l.setState("", "")
				} else {
					l.setState("", err.Error())
				}
				l.drop()
			} else if l.users == 0 {
				l.armIdle() // nobody may come back for a server that is still loading
			}
			return nil, err
		}
		l.srv.ready = true
		l.up.Store(l.srv)
		l.setState("running", "")
	}
	l.users++
	return l.srv, nil
}

func (l *Llama) vulkan() bool { return strings.Contains(l.rt.RuntimeName(), "vulkan") }

// gpuFailed reports a server that ended while loading the model on the GPU,
// mostly because other programs hold the video memory: the next one runs on the
// CPU, whose vectors are nearly the same (cosine 0.9999) and fit the same index.
// The one after that tries the GPU again. The caller holds the lock.
func (l *Llama) gpuFailed() bool {
	return l.srv != nil && l.srv.exited() && !l.srv.ready && !l.srv.cpu && l.vulkan()
}

// release ends one use; the last one arms the idle stop.
func (l *Llama) release() {
	l.sem <- struct{}{}
	defer func() { <-l.sem }()
	l.users--
	if l.users > 0 || l.srv == nil {
		return
	}
	l.armIdle()
}

// stopAfter is how long the server may idle: IdleStop, or longIdle once it has
// grown, so that the memory of an index run is free soon after it. Negative
// means never. The caller holds the lock.
func (l *Llama) stopAfter() time.Duration {
	if idle := l.idle(); idle < 0 || l.srv == nil || !l.srv.long.Load() {
		return idle
	}
	return min(l.idle(), longIdle)
}

// armIdle (re)starts the idle stop. The caller holds the lock.
func (l *Llama) armIdle() {
	l.lastUse = time.Now()
	idle := l.stopAfter()
	if idle < 0 {
		if l.timer != nil {
			l.timer.Stop() // armed while IdleStop was a duration
		}
		return
	}
	if l.timer != nil {
		l.timer.Reset(idle)
		return
	}
	l.timer = time.AfterFunc(idle, func() {
		l.sem <- struct{}{}
		defer func() { <-l.sem }()
		// The value now, not the one this timer was made with: later calls only
		// reset it.
		if idle := l.stopAfter(); idle > 0 && l.users == 0 && l.srv != nil && time.Since(l.lastUse) >= idle {
			// The searches of other processes count as use.
			if d := l.srv.usedSince(); d >= 0 && d < idle {
				l.timer.Reset(idle - d)
				return
			}
			l.drop()
		}
	})
}

// drop stops the server, if any. The caller holds the lock.
func (l *Llama) drop() {
	if l.srv == nil {
		return
	}
	l.srv.stop()
	l.srv = nil
	l.up.Store(nil)
	l.setState("", "")
}

// fetch is one run of Runtime.Ensure, which may outlive the call that began it.
type fetch struct {
	done          chan struct{}
	server, model string
	err           error
}

// ensure returns the runtime files. A download runs under the embedder's own
// context, not the caller's: a search that gives up after seconds must not
// cancel minutes of download that the next call would have to start again.
// The caller holds the lock.
func (l *Llama) ensure(ctx context.Context) (string, string, error) {
	if fetchWaitDisabled(ctx) && l.fetch == nil {
		// The download that nobody waited for failed: a call that cannot wait
		// would otherwise start it again and answer "downloading" for good. It
		// gets the failure, once; the next call starts the download again.
		failed := l.failed
		l.failed = nil
		if failed != nil && !l.rt.Installed() {
			return "", "", failed
		}
	}
	if l.fetch == nil {
		f := &fetch{done: make(chan struct{})}
		l.fetch = f
		l.failed = nil // a new attempt replaces the failure of the one before
		l.fetchOn.Store(true)
		go func() {
			f.server, f.model, f.err = l.rt.Ensure(l.bg)
			l.fetchOn.Store(false)
			close(f.done)
			// A caller waiting for f holds the lock and takes the result. With
			// none left (it gave up), "starting" ends here, and the next call
			// asks again: the files are there, or the download is retried.
			l.sem <- struct{}{}
			defer func() { <-l.sem }()
			if l.fetch != f {
				return
			}
			l.fetch = nil
			if l.srv != nil || l.closed {
				return
			}
			l.failed = f.err
			// Not setState: a download that worked also ends the failure of
			// the one before it.
			l.stMu.Lock()
			l.state, l.lastErr = "", ""
			if f.err != nil {
				l.lastErr = fmt.Errorf("%w: %w", ErrUnavailable, f.err).Error()
			}
			l.stMu.Unlock()
		}()
	}
	f := l.fetch
	if fetchWaitDisabled(ctx) && !l.rt.Installed() {
		// The download runs on, and its end clears "starting" as for a caller
		// that gave up (acquire leaves the state alone while l.fetch is set).
		select {
		case <-f.done:
		default:
			return "", "", errFetching
		}
	}
	select {
	case <-f.done:
		l.fetch = nil
		l.failed = nil // the waiting caller takes the result, success or error
		return f.server, f.model, f.err
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}

// start launches llama-server on a free loopback port. It returns once the
// process runs; waitReady waits for the model. A warm-up (warm) fails when the
// files are not on disk instead of fetching them. With cpu a Vulkan build
// leaves the GPU alone.
func (l *Llama) start(ctx context.Context, warm, cpu bool) error {
	if err := l.checkMemory(1); err != nil {
		return err
	}
	if warm && !l.rt.Installed() {
		return fmt.Errorf("%w: the runtime or model is not installed", ErrUnavailable)
	}
	bin, model, err := l.ensure(ctx)
	if errors.Is(err, ErrFetching) {
		return err
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	// The file may have been replaced since the name of the index was made:
	// no server is started on it.
	if err := l.checkModel(); err != nil {
		return err
	}
	sweep(l.runDir, l.client)
	port, err := freePort()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	s := &server{base: "http://127.0.0.1:" + strconv.Itoa(port), key: hex.EncodeToString(raw), done: make(chan struct{}), tail: &tailBuf{}, cpu: cpu}
	n := strconv.Itoa(l.maxTokens())
	args := []string{"-m", model, "--embedding", "--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"-c", n, "-b", n, "-ub", n, "-np", "1", "--no-ui", "--no-slots", "--offline",
		"--sleep-idle-seconds", strconv.Itoa(l.sleepSeconds())}
	if cpu {
		args = append(args, "--device", "none")
	}
	if l.Threads > 0 {
		t := strconv.Itoa(l.Threads)
		args = append(args, "-t", t, "-tb", t)
	}
	s.cmd = exec.Command(bin, args...)
	s.cmd.Dir = filepath.Dir(bin)
	s.cmd.Env = append(l.rt.Env(), os.Environ()...)       // of two values the last counts: the user's
	s.cmd.Env = append(s.cmd.Env, "LLAMA_API_KEY="+s.key) // not on the command line, where other users could read it
	s.cmd.Stdout, s.cmd.Stderr = s.tail, s.tail
	s.cmd.SysProcAttr = procAttr()
	started := make(chan error, 1)
	go func() {
		// Linux ties the child's "die with the parent" signal to the thread
		// that started it: this one stays locked until the child is gone.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err := s.cmd.Start()
		started <- err
		if err != nil {
			return
		}
		_ = s.cmd.Wait()
		close(s.done)
	}()
	if err := <-started; err != nil {
		return fmt.Errorf("%w: start %s: %w", ErrUnavailable, bin, err)
	}
	if err := os.MkdirAll(l.runDir, 0o700); err == nil {
		s.rec = filepath.Join(l.runDir, "llama-"+strconv.Itoa(os.Getpid())+".json")
		data, _ := json.Marshal(record{Owner: os.Getpid(), Server: s.cmd.Process.Pid, Port: port, Key: s.key, ModelPath: model, serves: l.serves()})
		if os.WriteFile(s.rec, data, 0o600) != nil {
			s.rec = ""
		}
	}
	s.began = time.Now()
	l.srv = s
	return nil
}

// loadCeiling is the longest a model load may take, counted from the start of
// the process. A load takes seconds, a minute on a slow disk under memory
// pressure; a server that is alive but never ready would otherwise hold every
// call for good. A variable so that the tests can lower it.
var loadCeiling = 15 * time.Minute

// errLoadCeiling marks the error of a load that went past loadCeiling.
var errLoadCeiling = errors.New("model load too long")

// waitReady polls /health until the model is loaded. The process ending, the
// caller giving up or loadCeiling ends it; a caller that gives up leaves the
// load running.
func (s *server) waitReady(ctx context.Context, c *http.Client) error {
	for {
		if s.exited() {
			return fmt.Errorf("%w: llama-server stopped while starting: %s", ErrUnavailable, s.tail.last())
		}
		if time.Since(s.began) >= loadCeiling {
			return fmt.Errorf("%w: %w: llama-server did not load the model in %s: %s", ErrUnavailable, errLoadCeiling, loadCeiling, s.tail.last())
		}
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, err := http.NewRequestWithContext(rctx, http.MethodGet, s.base+"/health", nil)
		if err == nil {
			var res *http.Response
			if res, err = c.Do(req); err == nil {
				res.Body.Close()
				if res.StatusCode == http.StatusOK {
					cancel()
					return nil
				}
			}
		}
		cancel()
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
		case <-s.done:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// stop ends the process: an interrupt it handles cleanly, then a kill.
func (s *server) stop() {
	if !s.exited() {
		if runtime.GOOS == "windows" || s.cmd.Process.Signal(os.Interrupt) != nil {
			_ = s.cmd.Process.Kill()
		}
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			_ = s.cmd.Process.Kill()
			<-s.done
		}
	}
	if s.rec != "" {
		_ = os.Remove(s.rec)
	}
}

// sweep removes servers left behind by RagCode processes that were killed
// before they could stop them. A record counts only when its owner is gone
// and its port still answers to its key: then the pid is that server. One that
// gives no such answer yet (still loading the model: 503, or no connection)
// keeps its record while the pid lives, for the next sweep to end it.
func sweep(dir string, c *http.Client) {
	recs, _ := filepath.Glob(filepath.Join(dir, "llama-*.json"))
	for _, p := range recs {
		var r record
		data, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(data, &r) != nil {
			_ = os.Remove(p)
			continue
		}
		if r.Owner != os.Getpid() && pidAlive(r.Owner) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		status, _ := r.ask(ctx, c)
		cancel()
		loading := pidAlive(r.Server) && (status == 0 || status == http.StatusServiceUnavailable)
		if status == http.StatusOK && r.Server > 0 {
			if proc, err := os.FindProcess(r.Server); err == nil {
				_ = proc.Kill()
			}
		}
		if !loading {
			_ = os.Remove(p)
		}
	}
}

// freePort asks the system for an unused loopback port. Another process could
// take it before the server binds; the server then exits and the call fails
// once, and the next call picks a new one.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// tailBuf keeps the last bytes written to it.
type tailBuf struct {
	mu  sync.Mutex
	buf []byte
}

const tailMax = 4 << 10

func (t *tailBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*tailMax {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-tailMax:]...)
	}
	return len(p), nil
}

// last returns the final lines of the output, on one line.
func (t *tailBuf) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(t.buf)), "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	if s := strings.Join(lines, " | "); s != "" {
		return s
	}
	return "no output"
}
