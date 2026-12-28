package embed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fake server counts one token per byte (RAGCODE_FAKE_BYTES_PER_TOKEN
// changes that) and refuses an input over its context (-c) with
// llama-server's own messages.
const fakeDim = 6

// TestMain lets the test binary act as the llama-server: the tests start it
// again with RAGCODE_FAKE_LLAMA=1 and the arguments Llama passes.
func TestMain(m *testing.M) {
	if os.Getenv("RAGCODE_FAKE_LLAMA") == "1" {
		fakeLlamaServer()
		return
	}
	if dir := os.Getenv("RAGCODE_TEST_OWNER"); dir != "" {
		ownerProcess(dir)
		return
	}
	// Only children started from here on inherit it; this process is past the check.
	os.Setenv("RAGCODE_FAKE_LLAMA", "1")
	os.Exit(m.Run())
}

// fakeVec is the vector the fake server returns for a text.
func fakeVec(text string) []float32 {
	h := fnv.New64a()
	h.Write([]byte(text))
	s := h.Sum64()
	v := make([]float32, fakeDim)
	for i := range v {
		v[i] = float32((s>>(uint(i)*8))&0xff) + float32(i)
	}
	return v
}

func fakeLog(line string) {
	p := os.Getenv("RAGCODE_FAKE_LOG")
	if p == "" {
		return
	}
	if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, line)
		f.Close()
	}
}

func fakeLlamaServer() {
	port, model := "", ""
	ctxSize, batch := 0, 0
	sleep := "" // the value of --sleep-idle-seconds; empty when the flag is missing
	device := ""
	args := os.Args[1:]
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--port":
			port = args[i+1]
		case "-m":
			model = args[i+1]
		case "-c":
			ctxSize, _ = strconv.Atoi(args[i+1])
		case "-ub":
			batch, _ = strconv.Atoi(args[i+1])
		case "--sleep-idle-seconds":
			sleep = args[i+1]
		case "--device":
			device = args[i+1]
		}
	}
	// A model trained for less than -c: the server caps the slot at it.
	if n, _ := strconv.Atoi(os.Getenv("RAGCODE_FAKE_TRAIN_CTX")); n > 0 && n < ctxSize {
		ctxSize = n
	}
	// A text of dense tokens: RAGCODE_FAKE_BYTES_PER_TOKEN bytes make one token.
	bytesPerToken := 1
	if n, _ := strconv.Atoi(os.Getenv("RAGCODE_FAKE_BYTES_PER_TOKEN")); n > 0 {
		bytesPerToken = n
	}
	if os.Getenv("RAGCODE_FAKE_MODE") == "exit" {
		fmt.Fprintln(os.Stderr, "error: failed to load model "+model)
		os.Exit(1)
	}
	if os.Getenv("RAGCODE_FAKE_MODE") == "gpu-full" && device != "none" { // no video memory left
		n, _ := strconv.Atoi(os.Getenv("RAGCODE_FAKE_LOAD_MS"))
		time.Sleep(time.Duration(n) * time.Millisecond)
		fakeLog("gpu-full")
		fmt.Fprintln(os.Stderr, "failed to allocate compute pp buffers")
		os.Exit(1)
	}
	key := os.Getenv("LLAMA_API_KEY")
	began := time.Now()
	fakeLog("start " + strconv.Itoa(os.Getpid()))
	fakeLog(fmt.Sprintf("ctx c=%d ub=%d", ctxSize, batch))
	fakeLog("sleep " + sleep)
	fakeLog("drivers " + os.Getenv("VK_LOADER_DRIVERS_SELECT"))
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, `{"error":{"message":"Invalid API Key"}}`, http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if os.Getenv("RAGCODE_FAKE_MODE") == "loading" { // a model that never finishes loading
			http.Error(w, `{"error":{"message":"Loading model"}}`, http.StatusServiceUnavailable)
			return
		}
		// A model that loads for RAGCODE_FAKE_LOAD_MS milliseconds.
		if n, _ := strconv.Atoi(os.Getenv("RAGCODE_FAKE_LOAD_MS")); time.Since(began) < time.Duration(n)*time.Millisecond {
			http.Error(w, `{"error":{"message":"Loading model"}}`, http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		if n, _ := strconv.Atoi(os.Getenv("RAGCODE_FAKE_LOAD_MS")); time.Since(began) < time.Duration(n)*time.Millisecond {
			http.Error(w, `{"error":{"message":"Loading model"}}`, http.StatusServiceUnavailable)
			return
		}
		if auth(w, r) {
			json.NewEncoder(w).Encode(map[string]string{"model_path": model})
		}
	})
	var slot sync.Mutex // one input at a time, as -np 1
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		total := 0
		slot.Lock()
		defer slot.Unlock()
		for _, t := range req.Input {
			total += len(t)
			// The text "sleep N" takes N milliseconds.
			if ms, ok := strings.CutPrefix(t, "sleep "); ok {
				n, _ := strconv.Atoi(ms)
				time.Sleep(time.Duration(n) * time.Millisecond)
			}
		}
		// A slow machine: RAGCODE_FAKE_MS_PER_KB milliseconds for each KiB.
		if n, _ := strconv.Atoi(os.Getenv("RAGCODE_FAKE_MS_PER_KB")); n > 0 {
			time.Sleep(time.Duration(n*total) * time.Millisecond >> 10)
		}
		fakeLog(fmt.Sprintf("emb n=%d bytes=%d", len(req.Input), total))
		for _, t := range req.Input {
			tokens := len(t) / bytesPerToken
			if tokens > batch {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"error":{"code":500,"message":"input (%d tokens) is too large to process. increase the physical batch size (current batch size: %d)","type":"server_error"}}`, tokens, batch)
				return
			}
			if tokens > ctxSize {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"error":{"code":400,"message":"input (%d tokens) is larger than the max context size (%d tokens). skipping","type":"exceed_context_size_error"}}`, tokens, ctxSize)
				return
			}
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		// Reverse order: the client must place vectors by index.
		for i, t := range req.Input {
			data[len(data)-1-i] = item{i, fakeVec(t)}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		<-c
		os.Exit(0)
	}()
	if err := http.ListenAndServe("127.0.0.1:"+port, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

type testRT struct {
	server, model string
	installed     atomic.Bool
	ensures       atomic.Int32
	name          string        // RuntimeName; empty means "test"
	env           []string      // Env
	block         chan struct{} // when set, Ensure waits for it to close
	fail          atomic.Bool   // Ensure fails, as a download that broke
	stall         atomic.Bool   // Ensure fails as a stalled download
	label         atomic.Value  // ModelLabel, a string; unset means "test-model", what newTestLlama names the model
	labels        atomic.Int32  // calls of ModelLabel
}

func (r *testRT) Ensure(context.Context) (string, string, error) {
	r.ensures.Add(1)
	if r.block != nil {
		<-r.block
	}
	if r.fail.Load() {
		return "", "", fmt.Errorf("download broke")
	}
	if r.stall.Load() {
		return "", "", fmt.Errorf("llama: download thing: the download stalled (less than 64 KiB in 2m0s)")
	}
	r.installed.Store(true)
	return r.server, r.model, nil
}
func (r *testRT) Installed() bool { return r.installed.Load() }
func (r *testRT) Env() []string   { return r.env }
func (r *testRT) ModelLabel() string {
	r.labels.Add(1)
	if v, ok := r.label.Load().(string); ok {
		return v
	}
	return "test-model"
}
func (r *testRT) RuntimeName() string {
	if r.name != "" {
		return r.name
	}
	return "test"
}

// newTestLlama returns an embedder over the fake server, and the path of the
// log the fake server writes.
func newTestLlama(t *testing.T) (*Llama, *testRT, string) {
	t.Helper()
	dir := t.TempDir()
	model := filepath.Join(dir, "m.gguf")
	require.NoError(t, os.WriteFile(model, []byte("x"), 0o600))
	log := filepath.Join(dir, "fake.log")
	t.Setenv("RAGCODE_FAKE_LOG", log)
	t.Setenv("RAGCODE_FAKE_MODE", "")
	rt := &testRT{server: os.Args[0], model: model}
	rt.installed.Store(true)
	l := NewLlama("test-model", rt, filepath.Join(dir, "run"))
	t.Cleanup(func() { l.Close() })
	return l, rt, log
}

func logLines(t *testing.T, path, prefix string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var out []string
	for _, ln := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(ln, prefix) {
			out = append(out, ln)
		}
	}
	return out
}

func serverPid(t *testing.T, l *Llama) int {
	t.Helper()
	l.sem <- struct{}{}
	defer func() { <-l.sem }()
	require.NotNil(t, l.srv)
	return l.srv.cmd.Process.Pid
}

func waitDead(t *testing.T, pid int) {
	t.Helper()
	require.Eventually(t, func() bool { return !pidAlive(pid) }, 5*time.Second, 20*time.Millisecond)
}

// waitStopped waits for the embedder to say its server is stopped. The process
// is gone for the system before drop has cleared the state behind it, and on
// Windows, where stop kills at once, a test that read the state right after
// waitDead still saw "running".
func waitStopped(t *testing.T, l *Llama) {
	t.Helper()
	require.Eventually(t, func() bool { return l.Status().State == "stopped" }, 5*time.Second, 5*time.Millisecond)
}

func TestLlamaEmbedOrderAndBatches(t *testing.T) {
	l, _, log := newTestLlama(t)
	ctx := context.Background()
	texts := make([]string, 40)
	for i := range texts {
		texts[i] = fmt.Sprintf("text %d", i)
	}
	vecs, err := l.Embed(ctx, texts)
	require.NoError(t, err)
	require.Len(t, vecs, 40)
	for i, s := range texts {
		assert.Equal(t, fakeVec(s), vecs[i], "text %d", i)
	}
	assert.Equal(t, []string{"emb n=16 bytes=" + strconv.Itoa(sumLen(texts[:16])), "emb n=16 bytes=" + strconv.Itoa(sumLen(texts[16:32])), "emb n=8 bytes=" + strconv.Itoa(sumLen(texts[32:]))},
		logLines(t, log, "emb"), "at most 16 texts per request")

	// 8 KiB per request once the first has shown a fast server: 3000-byte texts
	// go two by two.
	big := make([]string, 5)
	for i := range big {
		big[i] = strings.Repeat(string(rune('a'+i)), 3000)
	}
	require.NoError(t, os.Remove(log))
	vecs, err = l.Embed(ctx, big)
	require.NoError(t, err)
	for i, s := range big {
		assert.Equal(t, fakeVec(s), vecs[i])
	}
	assert.Equal(t, []string{"emb n=1 bytes=3000", "emb n=2 bytes=6000", "emb n=2 bytes=6000"}, logLines(t, log, "emb"))

	vecs, err = l.Embed(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, vecs)
}

func sumLen(s []string) int {
	n := 0
	for _, x := range s {
		n += len(x)
	}
	return n
}

func TestLlamaDimensionCached(t *testing.T) {
	l, _, log := newTestLlama(t)
	for range 3 {
		d, err := l.Dimension(context.Background())
		require.NoError(t, err)
		assert.Equal(t, fakeDim, d)
	}
	assert.Len(t, logLines(t, log, "emb"), 1, "one probe")
	assert.Equal(t, "test-model", l.Model())
}

func TestLlamaStatus(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	assert.Equal(t, Status{Model: "test-model", Runtime: "test", State: "not_installed", IdleStop: "30m0s"}, l.Status())
	// The first call fetches what is missing, then starts the server.
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Equal(t, Status{Model: "test-model", Runtime: "test", State: "running", IdleStop: "30m0s"}, l.Status())
	require.NoError(t, l.Close())
	assert.Equal(t, "stopped", l.Status().State)
}

func TestLlamaStartedOnceForConcurrentCallers(t *testing.T) {
	l, rt, log := newTestLlama(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vecs, err := l.Embed(context.Background(), []string{fmt.Sprint("c", i)})
			if assert.NoError(t, err) {
				assert.Equal(t, fakeVec(fmt.Sprint("c", i)), vecs[0])
			}
		}()
	}
	wg.Wait()
	assert.Len(t, logLines(t, log, "start"), 1)
	assert.Equal(t, int32(1), rt.ensures.Load())
}

func TestLlamaIdleStop(t *testing.T) {
	l, _, log := newTestLlama(t)
	l.IdleStop = 300 * time.Millisecond
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	first := serverPid(t, l)
	waitDead(t, first)
	waitStopped(t, l)
	_, err = l.Embed(context.Background(), []string{"b"})
	require.NoError(t, err)
	assert.NotEqual(t, first, serverPid(t, l))
	assert.Len(t, logLines(t, log, "start"), 2)
}

// The server's own sleep must never come before our idle stop: it unloads the
// model by itself, even while this process lives.
func TestLlamaSleepFollowsIdleStop(t *testing.T) {
	for _, c := range []struct {
		name string
		idle time.Duration
		want string
	}{
		{"default 30m plus a minute", 0, "1860"},
		{"long", 2 * time.Hour, "7260"},
		{"short keeps the 10 minutes", 5 * time.Second, "600"},
		{"never disables it", IdleNever, "-1"},
		// d+sleepMargin would wrap negative and give 600: the model would unload
		// after 10 minutes although the idle time is practically endless.
		{"too long to add the margin disables it", time.Duration(math.MaxInt64), "-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, _, log := newTestLlama(t)
			l.IdleStop = c.idle
			_, err := l.Embed(context.Background(), []string{"a"})
			require.NoError(t, err)
			assert.Equal(t, []string{"sleep " + c.want}, logLines(t, log, "sleep"))
		})
	}
}

// IdleNever keeps the server up for as long as the process lives, also when a
// timer was armed under a finite value before; Close stops it.
func TestLlamaIdleNeverKeepsServerUp(t *testing.T) {
	l, _, _ := newTestLlama(t)
	l.IdleStop = 300 * time.Millisecond
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	l.sem <- struct{}{}
	l.IdleStop = IdleNever
	<-l.sem
	_, err = l.Embed(context.Background(), []string{"b"}) // its release stops the armed timer
	require.NoError(t, err)
	pid := serverPid(t, l)
	time.Sleep(900 * time.Millisecond) // three times the idle time it would have had
	assert.True(t, pidAlive(pid), "never means never")
	assert.Equal(t, "running", l.Status().State)
	assert.Equal(t, "never", l.Status().IdleStop)
	require.NoError(t, l.Close())
	waitDead(t, pid)
}

// A timer made under one idle value honours a later one: the callback reads
// the current value, not the one it was created with.
func TestLlamaIdleChangedAfterTimerExists(t *testing.T) {
	l, _, _ := newTestLlama(t)
	l.IdleStop = time.Hour
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	l.sem <- struct{}{}
	l.IdleStop = 300 * time.Millisecond
	<-l.sem
	_, err = l.Embed(context.Background(), []string{"b"})
	require.NoError(t, err)
	waitDead(t, serverPid(t, l))
}

// A warm-up loads the model with no caller, and the server then obeys the idle
// stop like one a call started.
func TestLlamaWarm(t *testing.T) {
	l, rt, log := newTestLlama(t)
	l.IdleStop = 600 * time.Millisecond
	require.NoError(t, l.Warm(context.Background()))
	assert.Equal(t, "running", l.Status().State)
	assert.Len(t, logLines(t, log, "start"), 1)
	pid := serverPid(t, l)
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Len(t, logLines(t, log, "start"), 1, "the call found the model loaded")
	assert.Equal(t, int32(1), rt.ensures.Load())
	waitDead(t, pid)
	waitStopped(t, l)
}

func TestLlamaWarmNeverDownloads(t *testing.T) {
	l, rt, log := newTestLlama(t)
	rt.installed.Store(false)
	require.NoError(t, l.Warm(context.Background()))
	assert.Zero(t, rt.ensures.Load(), "no Ensure, so no download")
	assert.Empty(t, logLines(t, log, "start"))
	assert.Equal(t, Status{Model: "test-model", Runtime: "test", State: "not_installed", IdleStop: "30m0s"}, l.Status())
}

func TestLlamaWarmNeedsTwiceTheMemory(t *testing.T) {
	l, _, log := newTestLlama(t)
	old := freeMB
	freeMB = func() (int, bool) { return 1000, true }
	t.Cleanup(func() { freeMB = old })
	l.MinFreeMB = 750
	err := l.Warm(context.Background())
	require.ErrorIs(t, err, ErrLowMemory)
	assert.Contains(t, err.Error(), "at least 1500 MB needed")
	assert.Empty(t, logLines(t, log, "start"))
	assert.Equal(t, Status{Model: "test-model", Runtime: "test", State: "stopped", IdleStop: "30m0s"}, l.Status(), "nothing recorded")
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err, "a real call needs it once")
}

func TestLlamaWarmFailureIsSilent(t *testing.T) {
	l, _, _ := newTestLlama(t)
	t.Setenv("RAGCODE_FAKE_MODE", "exit")
	require.ErrorIs(t, l.Warm(context.Background()), ErrUnavailable)
	assert.Empty(t, l.Status().Error)
	assert.Equal(t, "stopped", l.Status().State)
}

// A warm-up that cannot start the server (here the model file was replaced)
// returns the error but leaves Status clean, like one that fails while loading.
func TestLlamaWarmStartFailureIsSilent(t *testing.T) {
	l, rt, log := newTestLlama(t)
	rt.label.Store("another-model")
	require.ErrorIs(t, l.Warm(context.Background()), ErrModelChanged)
	assert.Empty(t, logLines(t, log, "start"))
	assert.Empty(t, l.Status().Error)
	assert.Equal(t, "stopped", l.Status().State)
}

// Close ends a warm-up that is still loading the model.
func TestLlamaWarmDoesNotOutliveClose(t *testing.T) {
	l, _, log := newTestLlama(t)
	t.Setenv("RAGCODE_FAKE_LOAD_MS", "60000")
	done := make(chan error, 1)
	go func() { done <- l.Warm(context.Background()) }()
	require.Eventually(t, func() bool { return l.Status().State == "starting" }, 5*time.Second, 10*time.Millisecond)
	// The load holds the lock: the pid is the one the fake logged.
	require.Eventually(t, func() bool { return len(logLines(t, log, "start")) == 1 }, 5*time.Second, 10*time.Millisecond)
	pid, err := strconv.Atoi(strings.TrimPrefix(logLines(t, log, "start")[0], "start "))
	require.NoError(t, err)
	require.NoError(t, l.Close())
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Warm did not return after Close")
	}
	waitDead(t, pid)
	assert.Empty(t, l.Status().Error)
}

func TestLlamaCloseStopsAndRecord(t *testing.T) {
	l, _, _ := newTestLlama(t)
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	pid := serverPid(t, l)
	rec := filepath.Join(l.runDir, "llama-"+strconv.Itoa(os.Getpid())+".json")
	data, err := os.ReadFile(rec)
	require.NoError(t, err, "record while running")
	var r record
	require.NoError(t, json.Unmarshal(data, &r))
	assert.Equal(t, os.Getpid(), r.Owner)
	assert.Equal(t, pid, r.Server)
	assert.NotEmpty(t, r.Key)

	require.NoError(t, l.Close())
	waitDead(t, pid)
	_, err = os.Stat(rec)
	assert.True(t, os.IsNotExist(err), "record removed")
	_, err = l.Embed(context.Background(), []string{"a"})
	require.ErrorIs(t, err, ErrUnavailable)
	_, err = l.Dimension(context.Background())
	require.ErrorIs(t, err, ErrUnavailable)
}

func TestLlamaRestartAfterKill(t *testing.T) {
	l, _, log := newTestLlama(t)
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	pid := serverPid(t, l)
	p, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, p.Kill())
	waitDead(t, pid)
	vecs, err := l.Embed(context.Background(), []string{"b"})
	require.NoError(t, err)
	assert.Equal(t, fakeVec("b"), vecs[0])
	assert.NotEqual(t, pid, serverPid(t, l))
	assert.Len(t, logLines(t, log, "start"), 2)
}

func TestLlamaOversizedInputCut(t *testing.T) {
	l, _, log := newTestLlama(t)
	long := strings.Repeat("x", 9000)
	vecs, err := l.Embed(context.Background(), []string{"short", long, "tail"})
	require.NoError(t, err)
	require.Len(t, vecs, 3)
	assert.Equal(t, fakeVec("short"), vecs[0])
	assert.Equal(t, fakeVec("tail"), vecs[2])
	// 9000 tokens counted against the default 8192: cut to the share that fits.
	assert.Equal(t, fakeVec(long[:DefaultTokens-cutMargin]), vecs[1])
	assert.Equal(t, []string{"ctx c=8192 ub=8192"}, logLines(t, log, "ctx"))
	// A text over 8 KiB travels alone: refused once, then taken cut.
	assert.Equal(t, []string{"emb n=1 bytes=5", "emb n=1 bytes=9000", "emb n=1 bytes=8128", "emb n=1 bytes=4"}, logLines(t, log, "emb"))
}

// MaxTokens is the context the server is started with, and an input a few
// tokens over it keeps nearly all of its text.
func TestLlamaMaxTokens(t *testing.T) {
	l, _, log := newTestLlama(t)
	l.MaxTokens = 1024
	long := strings.Repeat("é", 520) // 1040 bytes
	vecs, err := l.Embed(context.Background(), []string{long})
	require.NoError(t, err)
	assert.Equal(t, fakeVec(long[:960]), vecs[0]) // 1040*(1024-64)/1040
	assert.Equal(t, []string{"ctx c=1024 ub=1024"}, logLines(t, log, "ctx"))
}

// A model trained for a shorter context than the one asked for: the server
// refuses with its other message, which names the model's limit.
func TestLlamaModelWithSmallerContext(t *testing.T) {
	l, _, log := newTestLlama(t)
	t.Setenv("RAGCODE_FAKE_TRAIN_CTX", "512")
	l.batch.Store(batchBytes) // the speed is known, so both go in one request
	long := strings.Repeat("x", 3000)
	vecs, err := l.Embed(context.Background(), []string{"short", long})
	require.NoError(t, err)
	assert.Equal(t, fakeVec("short"), vecs[0])
	assert.Equal(t, fakeVec(long[:448]), vecs[1]) // 512-64
	// Refused together, then one by one.
	assert.Equal(t, []string{"emb n=2 bytes=3005", "emb n=1 bytes=5", "emb n=1 bytes=3000", "emb n=1 bytes=448"}, logLines(t, log, "emb"))
}

func TestParseTooLarge(t *testing.T) {
	big := parseTooLarge("input (9000 tokens) is too large to process. increase the physical batch size (current batch size: 8192)")
	require.NotNil(t, big)
	assert.Equal(t, 9000, big.tokens)
	assert.Equal(t, 8192, big.limit)
	big = parseTooLarge("input (600 tokens) is larger than the max context size (512 tokens). skipping")
	require.NotNil(t, big)
	assert.Equal(t, 600, big.tokens)
	assert.Equal(t, 512, big.limit)
	big = parseTooLarge("request is too large to process")
	require.NotNil(t, big)
	assert.Zero(t, big.tokens)
	assert.Zero(t, big.limit)
	assert.Nil(t, parseTooLarge("Request Entity Too Large"))
	assert.Nil(t, parseTooLarge("model not loaded"))
}

// The model counts tokens, not bytes: a text long in bytes and short in
// tokens goes through whole, and only a text over the context is refused once
// and then cut by the count the server reports.
func TestLlamaLongBytesFewTokensIsNotCut(t *testing.T) {
	l, _, log := newTestLlama(t)
	t.Setenv("RAGCODE_FAKE_BYTES_PER_TOKEN", "7")
	ctx := context.Background()

	whole := strings.Repeat("x", 40000) // 5714 tokens, over the 8 KiB a request carries
	vecs, err := l.Embed(ctx, []string{whole})
	require.NoError(t, err)
	assert.Equal(t, fakeVec(whole), vecs[0])
	assert.Equal(t, []string{"emb n=1 bytes=40000"}, logLines(t, log, "emb"), "one request, no refusal")

	require.NoError(t, os.Remove(log))
	long := strings.Repeat("x", 400000) // 57142 tokens
	vecs, err = l.Embed(ctx, []string{long})
	require.NoError(t, err)
	kept := len(long) * (DefaultTokens - cutMargin) / (len(long) / 7)
	assert.Equal(t, fakeVec(long[:kept]), vecs[0])
	assert.Equal(t, []string{"emb n=1 bytes=400000", "emb n=1 bytes=" + strconv.Itoa(kept)}, logLines(t, log, "emb"), "refused once, then cut")
}

func TestCut(t *testing.T) {
	text := strings.Repeat("x", 10000)
	assert.Len(t, cut(text, 0, 8192), 5000, "no count: half")
	assert.Len(t, cut(text, 8200, 8192), 10000*8128/8200, "a little over keeps nearly all")
	assert.Len(t, cut(text, 40000, 8192), 10000*8128/40000)
	assert.Len(t, cut(text, 100, 64), 10000*56/100, "a small limit keeps a margin of an eighth")
	assert.Len(t, cut(text, 5000, 8192), 5000, "a count within the limit is not trusted: half")
	assert.Equal(t, "é", cut("éé", 0, 8192))
	assert.Equal(t, "é", cut("éé", 90000, 8192), "never inside the first character")
	assert.Equal(t, "é", cut("é", 0, 8192), "one character is not cut")
	assert.Equal(t, "x", cut("x", 0, 8192))
	assert.Empty(t, cut("", 0, 8192))
	assert.Equal(t, "x", cut("xx", 9000, 8192))
}

func TestLlamaServerExitsAtStart(t *testing.T) {
	l, _, _ := newTestLlama(t)
	t.Setenv("RAGCODE_FAKE_MODE", "exit")
	_, err := l.Embed(context.Background(), []string{"a"})
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "failed to load model")
	st := l.Status()
	assert.Contains(t, st.Error, "failed to load model")
	// The next call starts a new server.
	t.Setenv("RAGCODE_FAKE_MODE", "")
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Empty(t, l.Status().Error)
}

func TestLlamaLowMemory(t *testing.T) {
	l, _, log := newTestLlama(t)
	free := 500
	old := freeMB
	freeMB = func() (int, bool) { return free, true }
	t.Cleanup(func() { freeMB = old })
	l.MinFreeMB = 1536
	_, err := l.Embed(context.Background(), []string{"a"})
	require.ErrorIs(t, err, ErrLowMemory)
	assert.Contains(t, err.Error(), "500 MB free, at least 1536 MB needed")
	_, err = l.Dimension(context.Background())
	require.ErrorIs(t, err, ErrLowMemory)
	assert.Empty(t, logLines(t, log, "start"), "no server started")

	free = 4000
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	free = 500 // the model is loaded now: no check while the server runs
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)

	l.MinFreeMB = 0
	require.NoError(t, l.Close())
}

// startFake runs the fake server by hand, as a server left behind by a dead
// RagCode process; the returned channel closes when it exits.
func startFake(t *testing.T, port int, key string) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "--port", strconv.Itoa(port))
	cmd.Env = append(os.Environ(), "RAGCODE_FAKE_LLAMA=1", "RAGCODE_FAKE_LOG=", "LLAMA_API_KEY="+key)
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	c := &http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		res, err := c.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/health")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == 200
	}, 10*time.Second, 50*time.Millisecond)
	return cmd, done
}

func writeRecord(t *testing.T, dir string, owner, server, port int, key string, s ...serves) string {
	t.Helper()
	p := filepath.Join(dir, "llama-"+strconv.Itoa(owner)+".json")
	r := record{Owner: owner, Server: server, Port: port, Key: key, ModelPath: "m.gguf"}
	if len(s) > 0 {
		r.serves = s[0]
	}
	data, _ := json.Marshal(r)
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

func TestSweepDeadOwner(t *testing.T) {
	dir := t.TempDir()
	port, err := freePort()
	require.NoError(t, err)
	cmd, done := startFake(t, port, "k1")

	// A pid that is gone: a process that ran and was waited for.
	dead := exec.Command(os.Args[0], "-test.run=^$")
	dead.Env = append(os.Environ(), "RAGCODE_FAKE_LLAMA=", "RAGCODE_FAKE_MODE=")
	require.NoError(t, dead.Run())
	rec := writeRecord(t, dir, dead.Process.Pid, cmd.Process.Pid, port, "k1")

	sweep(dir, &http.Client{})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the server of a dead owner is still running")
	}
	_, err = os.Stat(rec)
	assert.True(t, os.IsNotExist(err), "record removed")
}

// An orphan that is still loading its model answers 503: its record stays, so
// a later sweep can end it. Without the record it would run until a reboot
// where a child outlives its parent (Windows, macOS).
func TestSweepKeepsTheRecordOfALoadingOrphan(t *testing.T) {
	dir := t.TempDir()
	port, err := freePort()
	require.NoError(t, err)
	cmd := exec.Command(os.Args[0], "--port", strconv.Itoa(port))
	cmd.Env = append(os.Environ(), "RAGCODE_FAKE_LLAMA=1", "RAGCODE_FAKE_LOG=", "RAGCODE_FAKE_MODE=", "RAGCODE_FAKE_LOAD_MS=1500", "LLAMA_API_KEY=k4")
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	dead := exec.Command(os.Args[0], "-test.run=^$")
	dead.Env = append(os.Environ(), "RAGCODE_FAKE_LLAMA=", "RAGCODE_FAKE_MODE=")
	require.NoError(t, dead.Run())
	rec := writeRecord(t, dir, dead.Process.Pid, cmd.Process.Pid, port, "k4")

	sweep(dir, &http.Client{}) // no connection yet, or 503
	require.FileExists(t, rec, "the server still loads: the record stays")
	require.Eventually(t, func() bool {
		sweep(dir, &http.Client{})
		select {
		case <-done:
			return true
		default:
			return false
		}
	}, 10*time.Second, 200*time.Millisecond, "a later sweep ends it")
	sweep(dir, &http.Client{})
	assert.NoFileExists(t, rec)
}

// A server orphaned by a killed RagCode is removed when the next RagCode
// creates its embedder, not only when a model is about to be loaded: a restart
// on an unchanged workspace may load nothing for a long time.
func TestNewLlamaSweepsOrphan(t *testing.T) {
	dir := t.TempDir()
	port, err := freePort()
	require.NoError(t, err)
	cmd, done := startFake(t, port, "k3")
	dead := exec.Command(os.Args[0], "-test.run=^$")
	dead.Env = append(os.Environ(), "RAGCODE_FAKE_LLAMA=", "RAGCODE_FAKE_MODE=")
	require.NoError(t, dead.Run())
	rec := writeRecord(t, dir, dead.Process.Pid, cmd.Process.Pid, port, "k3")

	l := NewLlama("test-model", &testRT{}, dir)
	t.Cleanup(func() { l.Close() })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the server of a dead owner is still running after NewLlama")
	}
	_, err = os.Stat(rec)
	assert.True(t, os.IsNotExist(err), "record removed")
}

func TestSweepLiveOwnerAndWrongKey(t *testing.T) {
	dir := t.TempDir()
	port, err := freePort()
	require.NoError(t, err)
	cmd, done := startFake(t, port, "k2")

	// The owner is alive (the parent of this test): hands off.
	rec := writeRecord(t, dir, os.Getppid(), cmd.Process.Pid, port, "k2")
	sweep(dir, &http.Client{})
	select {
	case <-done:
		t.Fatal("the server of a live owner was killed")
	case <-time.After(300 * time.Millisecond):
	}
	_, err = os.Stat(rec)
	assert.NoError(t, err, "record kept")
	os.Remove(rec)

	// Dead owner but a port that does not answer to the key: not our server.
	dead := exec.Command(os.Args[0], "-test.run=^$")
	dead.Env = append(os.Environ(), "RAGCODE_FAKE_LLAMA=", "RAGCODE_FAKE_MODE=")
	require.NoError(t, dead.Run())
	rec = writeRecord(t, dir, dead.Process.Pid, cmd.Process.Pid, port, "other")
	sweep(dir, &http.Client{})
	select {
	case <-done:
		t.Fatal("a server that did not answer to the record's key was killed")
	case <-time.After(300 * time.Millisecond):
	}
	_, err = os.Stat(rec)
	assert.True(t, os.IsNotExist(err), "stale record removed")

	// A record that is not JSON is removed.
	junk := filepath.Join(dir, "llama-1.json")
	require.NoError(t, os.WriteFile(junk, []byte("{"), 0o600))
	sweep(dir, &http.Client{})
	_, err = os.Stat(junk)
	assert.True(t, os.IsNotExist(err))
}

// Status answers at once while a call holds the start lock fetching files.
func TestLlamaStatusStartingWhileEnsureBlocks(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	rt.block = make(chan struct{})
	errc := make(chan error, 1)
	go func() {
		_, err := l.Embed(context.Background(), []string{"a"})
		errc <- err
	}()
	require.Eventually(t, func() bool { return rt.ensures.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	got := make(chan Status, 1)
	go func() { got <- l.Status() }()
	select {
	case st := <-got:
		assert.Equal(t, "starting", st.State)
	case <-time.After(2 * time.Second):
		t.Fatal("Status waits for the start")
	}
	close(rt.block)
	require.NoError(t, <-errc)
	assert.Equal(t, "running", l.Status().State)
}

// A download goes on after the call that began it gave up. When it ends with
// nobody waiting, the state stops saying "starting", a failure is reported,
// and the next call asks for the files again.
func TestLlamaStartingEndsWithAnUnwatchedDownload(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	giveUp := func() {
		t.Helper()
		n := rt.ensures.Load()
		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			_, err := l.Embed(ctx, []string{"a"})
			errc <- err
		}()
		require.Eventually(t, func() bool { return rt.ensures.Load() == n+1 }, 5*time.Second, 10*time.Millisecond)
		cancel()
		require.ErrorIs(t, <-errc, context.Canceled)
		assert.Equal(t, "starting", l.Status().State, "the download goes on")
	}

	rt.block = make(chan struct{})
	rt.fail.Store(true)
	giveUp()
	close(rt.block)
	require.Eventually(t, func() bool { return l.Status().State == "not_installed" }, 5*time.Second, 10*time.Millisecond)
	assert.Contains(t, l.Status().Error, "download broke")

	rt.block = make(chan struct{})
	rt.fail.Store(false)
	giveUp()
	close(rt.block)
	require.Eventually(t, func() bool { return l.Status().State == "stopped" }, 5*time.Second, 10*time.Millisecond)
	assert.Empty(t, l.Status().Error, "the download that worked ends the failure of the one before")

	rt.block = nil
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Equal(t, Status{Model: "test-model", Runtime: "test", State: "running", IdleStop: "30m0s"}, l.Status())
	assert.Equal(t, int32(3), rt.ensures.Load(), "no result of an earlier download is kept for a later call")
}

// Close does not wait for a model that is still loading: the call that waits
// for it holds the lock, and ends with the embedder.
func TestLlamaCloseEndsACallWaitingForTheModel(t *testing.T) {
	l, _, log := newTestLlama(t)
	t.Setenv("RAGCODE_FAKE_MODE", "loading")
	errc := make(chan error, 1)
	go func() {
		_, err := l.Embed(context.Background(), []string{"a"})
		errc <- err
	}()
	require.Eventually(t, func() bool { return len(logLines(t, log, "start")) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, "starting", l.Status().State)
	// The waiting call holds the lock serverPid takes: the pid is in the record.
	// It is written after the process starts, so it may come after the log line.
	var rec record
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(filepath.Join(l.runDir, "llama-"+strconv.Itoa(os.Getpid())+".json"))
		return err == nil && json.Unmarshal(data, &rec) == nil && rec.Server != 0
	}, 5*time.Second, 10*time.Millisecond)
	pid := rec.Server
	closed := make(chan struct{})
	go func() { l.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waits for the model load")
	}
	require.ErrorIs(t, <-errc, ErrUnavailable)
	waitDead(t, pid)
}

// The server gets the variables of the runtime; the user's own value wins.
func TestLlamaRuntimeEnv(t *testing.T) {
	l, rt, log := newTestLlama(t)
	rt.env = []string{"VK_LOADER_DRIVERS_SELECT=nv*"}
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Equal(t, []string{"drivers nv*"}, logLines(t, log, "drivers "))

	t.Setenv("VK_LOADER_DRIVERS_SELECT", "mine*")
	l, rt, log = newTestLlama(t)
	rt.env = []string{"VK_LOADER_DRIVERS_SELECT=nv*"}
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Equal(t, []string{"drivers mine*"}, logLines(t, log, "drivers "))
}

// A Vulkan server that cannot start, as with the video memory taken by another
// program, is started again on the CPU, for the same call.
func TestLlamaFullGPUFallsBackToCPU(t *testing.T) {
	l, rt, log := newTestLlama(t)
	rt.name = "llama.cpp b1 (vulkan)"
	t.Setenv("RAGCODE_FAKE_MODE", "gpu-full")
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Len(t, logLines(t, log, "gpu-full"), 1)
	assert.Len(t, logLines(t, log, "start "), 1)
	assert.Equal(t, "llama.cpp b1 (vulkan), on the CPU: it did not start on the GPU", l.Status().Runtime)
	assert.Empty(t, l.Status().Error)

	// The next server tries the GPU again.
	t.Setenv("RAGCODE_FAKE_MODE", "")
	pid := serverPid(t, l)
	l.sem <- struct{}{}
	l.drop()
	<-l.sem
	waitDead(t, pid)
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Equal(t, "llama.cpp b1 (vulkan)", l.Status().Runtime)
}

// A search that gives up before the GPU start fails must not make the next
// one begin with the GPU again: it would never get past it.
func TestLlamaFullGPUSeenByTheNextCall(t *testing.T) {
	l, rt, log := newTestLlama(t)
	rt.name = "llama.cpp b1 (vulkan)"
	t.Setenv("RAGCODE_FAKE_MODE", "gpu-full")
	t.Setenv("RAGCODE_FAKE_LOAD_MS", "400")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := l.Embed(ctx, []string{"a"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Eventually(t, func() bool { return len(logLines(t, log, "gpu-full")) == 1 }, 5*time.Second, 20*time.Millisecond)
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Len(t, logLines(t, log, "gpu-full"), 1)
}

// With the CPU failing too, the error is that of the CPU, after one try on each.
func TestLlamaVulkanAndCPUFail(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.name = "llama.cpp b1 (vulkan)"
	t.Setenv("RAGCODE_FAKE_MODE", "exit")
	_, err := l.Embed(context.Background(), []string{"a"})
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "failed to load model")
	assert.NotContains(t, err.Error(), "embed_runtime")
	assert.Contains(t, l.Status().Error, "failed to load model")
	assert.EqualValues(t, 2, rt.ensures.Load())
}

// One idle timer serves every release, and the last use pushes it back.
func TestLlamaIdleTimerReused(t *testing.T) {
	l, _, _ := newTestLlama(t)
	l.IdleStop = 2 * time.Second
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	l.sem <- struct{}{}
	first := l.timer
	<-l.sem
	require.NotNil(t, first)
	time.Sleep(1200 * time.Millisecond)
	_, err = l.Embed(context.Background(), []string{"b"})
	require.NoError(t, err)
	l.sem <- struct{}{}
	assert.Same(t, first, l.timer)
	<-l.sem
	pid := serverPid(t, l)
	// 1.2 s + 1.2 s is past the first deadline: the reset kept the server up.
	time.Sleep(1200 * time.Millisecond)
	assert.True(t, pidAlive(pid), "the first deadline no longer applies")
	waitDead(t, pid)
}

// A caller that only wants a query vector does not wait for a download: it
// gets ErrFetching at once, while the caller that began the download (an
// index run) keeps waiting for it.
func TestLlamaQuickCallDuringADownloadFailsAtOnce(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	rt.block = make(chan struct{})
	errc := make(chan error, 1)
	go func() {
		_, err := l.Embed(context.Background(), []string{"a"})
		errc <- err
	}()
	require.Eventually(t, func() bool { return rt.ensures.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	quick := WithoutFetchWait(context.Background())
	for _, call := range []func() error{
		func() error { _, err := l.Embed(quick, []string{"q"}); return err },
		func() error { _, err := l.Dimension(quick); return err },
	} {
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrFetching)
			require.ErrorIs(t, err, ErrUnavailable)
			assert.Contains(t, err.Error(), "downloading")
			assert.Contains(t, err.Error(), "retry")
		case <-time.After(2 * time.Second):
			t.Fatal("a quick call waits for the download")
		}
	}
	assert.Equal(t, int32(1), rt.ensures.Load(), "no second download")
	assert.Equal(t, "starting", l.Status().State)

	select {
	case err := <-errc:
		t.Fatalf("the call that began the download gave up: %v", err)
	default:
	}
	close(rt.block)
	require.NoError(t, <-errc, "an index run keeps waiting through the download")
	_, err := l.Embed(quick, []string{"q"})
	require.NoError(t, err, "installed now")
}

// With no download running, a quick call starts one and returns at once.
func TestLlamaQuickCallStartsTheDownload(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	rt.block = make(chan struct{})
	quick := WithoutFetchWait(context.Background())
	_, err := l.Embed(quick, []string{"q"})
	require.ErrorIs(t, err, ErrFetching)
	require.ErrorIs(t, err, ErrUnavailable)
	require.Eventually(t, func() bool { return rt.ensures.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, "starting", l.Status().State)

	_, err = l.Embed(quick, []string{"q"})
	require.ErrorIs(t, err, ErrFetching)
	assert.Equal(t, int32(1), rt.ensures.Load(), "the download that runs is joined")

	close(rt.block)
	require.Eventually(t, func() bool { return l.Status().State == "stopped" }, 5*time.Second, 10*time.Millisecond)
	_, err = l.Embed(quick, []string{"q"})
	require.NoError(t, err)
}

// A failed download is not hidden behind "downloading": the quick call after it
// ends gets the real error, once, and the one after that starts the download again.
func TestLlamaQuickCallReportsAFailedDownload(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	rt.fail.Store(true)
	rt.block = make(chan struct{})
	quick := WithoutFetchWait(context.Background())
	_, err := l.Embed(quick, []string{"q"})
	require.ErrorIs(t, err, ErrFetching)
	close(rt.block)
	require.Eventually(t, func() bool { return l.Status().State == "not_installed" }, 5*time.Second, 10*time.Millisecond)
	assert.Contains(t, l.Status().Error, "download broke")

	_, err = l.Embed(quick, []string{"q"})
	require.ErrorIs(t, err, ErrUnavailable)
	require.NotErrorIs(t, err, ErrFetching, "the failure is shown, not a download that does not run")
	assert.Contains(t, err.Error(), "download broke")
	assert.Equal(t, int32(1), rt.ensures.Load(), "the failure is reported without a new attempt")

	rt.fail.Store(false)
	rt.block = make(chan struct{})
	_, err = l.Embed(quick, []string{"q"})
	require.ErrorIs(t, err, ErrFetching, "a new download began")
	close(rt.block)
	require.Eventually(t, func() bool { return rt.ensures.Load() == 2 && l.Status().State == "stopped" }, 5*time.Second, 10*time.Millisecond)
	_, err = l.Embed(quick, []string{"q"})
	require.NoError(t, err)
}

// A failure that a later download which was waited for has outlived is not
// reported again: with the files gone once more, a quick call starts the download.
func TestLlamaWaitedDownloadClearsAStaleFailure(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	rt.fail.Store(true)
	rt.block = make(chan struct{})
	quick := WithoutFetchWait(context.Background())
	_, err := l.Embed(quick, []string{"q"})
	require.ErrorIs(t, err, ErrFetching)
	close(rt.block)
	require.Eventually(t, func() bool { return l.Status().State == "not_installed" }, 5*time.Second, 10*time.Millisecond)

	// An index run downloads and waits; the failure is not read by anyone.
	rt.fail.Store(false)
	rt.block = nil
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)

	// The files vanish and the server stops.
	rt.installed.Store(false)
	rt.block = make(chan struct{})
	l.sem <- struct{}{}
	l.drop()
	<-l.sem
	_, err = l.Embed(quick, []string{"q"})
	require.ErrorIs(t, err, ErrFetching, "a new download began, not the old failure")
	assert.NotContains(t, err.Error(), "download broke")
	close(rt.block)
}

// Ensure runs at every start, even with the files in place: nothing is
// downloading then, and a quick call waits for it as for a model load.
func TestLlamaQuickCallDuringAnInstantEnsureIsNotRefused(t *testing.T) {
	l, rt, _ := newTestLlama(t) // installed
	rt.block = make(chan struct{})
	errc := make(chan error, 1)
	go func() {
		_, err := l.Embed(context.Background(), []string{"a"})
		errc <- err
	}()
	require.Eventually(t, func() bool { return rt.ensures.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	qerr := make(chan error, 1)
	go func() {
		_, err := l.Embed(WithoutFetchWait(context.Background()), []string{"q"})
		qerr <- err
	}()
	select {
	case err := <-qerr:
		t.Fatalf("the quick call did not wait for the start: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(rt.block)
	require.NoError(t, <-errc)
	require.NoError(t, <-qerr)
}

// A failure stored before the files were put in place by something else (the
// installer) is not reported: the runtime is there.
func TestLlamaQuickCallIgnoresAFailureOnceInstalled(t *testing.T) {
	l, rt, _ := newTestLlama(t) // installed
	l.sem <- struct{}{}
	l.failed = errors.New("download broke")
	<-l.sem
	_, err := l.Embed(WithoutFetchWait(context.Background()), []string{"q"})
	require.NoError(t, err)
	assert.Equal(t, int32(1), rt.ensures.Load())
}

// A stalled download is shown the same way.
func TestLlamaQuickCallReportsAStalledDownload(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	rt.stall.Store(true)
	rt.block = make(chan struct{})
	quick := WithoutFetchWait(context.Background())
	_, err := l.Embed(quick, []string{"q"})
	require.ErrorIs(t, err, ErrFetching)
	close(rt.block)
	require.Eventually(t, func() bool { return l.Status().State == "not_installed" }, 5*time.Second, 10*time.Millisecond)
	_, err = l.Embed(quick, []string{"q"})
	require.NotErrorIs(t, err, ErrFetching)
	assert.Contains(t, err.Error(), "stalled")
}

// A model load is waited for by a quick call too: it takes seconds, and every
// first search after the idle stop goes through it.
func TestLlamaQuickCallWaitsForTheModelLoad(t *testing.T) {
	l, _, log := newTestLlama(t)
	t.Setenv("RAGCODE_FAKE_LOAD_MS", "700")
	start := time.Now()
	vecs, err := l.Embed(WithoutFetchWait(context.Background()), []string{"q"})
	require.NoError(t, err)
	assert.Equal(t, fakeVec("q"), vecs[0])
	assert.GreaterOrEqual(t, time.Since(start), 600*time.Millisecond)
	assert.Len(t, logLines(t, log, "start"), 1)
}

// A quick call that waits for a model load, held by another call, waits for it too.
func TestLlamaQuickCallWaitsBehindALoadInProgress(t *testing.T) {
	l, _, log := newTestLlama(t)
	t.Setenv("RAGCODE_FAKE_LOAD_MS", "700")
	errc := make(chan error, 1)
	go func() {
		_, err := l.Embed(context.Background(), []string{"a"})
		errc <- err
	}()
	require.Eventually(t, func() bool { return len(logLines(t, log, "start")) == 1 }, 5*time.Second, 10*time.Millisecond)
	vecs, err := l.Embed(WithoutFetchWait(context.Background()), []string{"q"})
	require.NoError(t, err)
	assert.Equal(t, fakeVec("q"), vecs[0])
	require.NoError(t, <-errc)
	assert.Len(t, logLines(t, log, "start"), 1)
}

// A model that never finishes loading is given up after loadCeiling: the
// process is stopped, the error is reported, and the next call starts anew.
func TestLlamaModelLoadCeiling(t *testing.T) {
	l, _, log := newTestLlama(t)
	old := loadCeiling
	loadCeiling = 400 * time.Millisecond
	t.Cleanup(func() { loadCeiling = old })
	t.Setenv("RAGCODE_FAKE_MODE", "loading")
	_, err := l.Embed(context.Background(), []string{"a"})
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "did not load")
	starts := logLines(t, log, "start")
	require.Len(t, starts, 1)
	pid, convErr := strconv.Atoi(strings.TrimPrefix(starts[0], "start "))
	require.NoError(t, convErr)
	waitDead(t, pid)
	waitStopped(t, l)
	st := l.Status()
	assert.Contains(t, st.Error, "did not load")
	_, statErr := os.Stat(filepath.Join(l.runDir, "llama-"+strconv.Itoa(os.Getpid())+".json"))
	assert.True(t, os.IsNotExist(statErr), "record removed")

	t.Setenv("RAGCODE_FAKE_MODE", "")
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Len(t, logLines(t, log, "start"), 2)
	assert.Empty(t, l.Status().Error)
}

// A slow load under the ceiling is not cut.
func TestLlamaSlowModelLoadIsNotCut(t *testing.T) {
	l, _, log := newTestLlama(t)
	old := loadCeiling
	loadCeiling = 30 * time.Second // counted from the spawn: room for a slow runner
	t.Cleanup(func() { loadCeiling = old })
	t.Setenv("RAGCODE_FAKE_LOAD_MS", "1200")
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Len(t, logLines(t, log, "start"), 1)
}

// A stalled download ends Ensure with an error that the embedder reports as
// "unavailable" and shows in the status.
func TestLlamaStalledDownloadIsReported(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	rt.installed.Store(false)
	rt.stall.Store(true)
	_, err := l.Embed(context.Background(), []string{"a"})
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "stalled")
	assert.Contains(t, l.Status().Error, "stalled")
}

// The model file replaced while RagCode runs is refused at the next start: no
// server is launched on it, and putting the old file back heals without a restart.
func TestLlamaModelFileChangedRefusedOnRestart(t *testing.T) {
	l, rt, log := newTestLlama(t)
	_, err := l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Equal(t, int32(1), rt.labels.Load(), "asked once, at the start")
	pid := serverPid(t, l)
	l.sem <- struct{}{} // the idle stop
	l.drop()
	<-l.sem
	waitDead(t, pid)

	rt.label.Store("other@0123456789ab")
	_, err = l.Embed(context.Background(), []string{"a"})
	require.ErrorIs(t, err, ErrModelChanged)
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Len(t, logLines(t, log, "start"), 1, "no server on the changed file")
	st := l.Status()
	assert.Equal(t, "stopped", st.State)
	assert.Contains(t, st.Error, "test-model")
	assert.Contains(t, st.Error, "other@0123456789ab")
	assert.Contains(t, st.Error, "restart")

	rt.label.Store("test-model")
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	assert.Len(t, logLines(t, log, "start"), 2)
	assert.Empty(t, l.Status().Error)
	assert.Equal(t, int32(3), rt.labels.Load())

	rt.label.Store("other@0123456789ab")
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err, "the running server is the labelled one: no file read")
	assert.Equal(t, int32(3), rt.labels.Load())
}

// Dimension is cached, but the cache must not bypass the check when no server
// runs: index.Run reads it before it drops a collection.
func TestLlamaModelChangedDimension(t *testing.T) {
	l, rt, log := newTestLlama(t)
	d, err := l.Dimension(context.Background())
	require.NoError(t, err)
	assert.Equal(t, fakeDim, d)
	assert.Equal(t, int32(1), rt.labels.Load())

	rt.label.Store("other@0123456789ab")
	d, err = l.Dimension(context.Background())
	require.NoError(t, err, "a running server is the labelled one")
	assert.Equal(t, fakeDim, d)
	assert.Equal(t, int32(1), rt.labels.Load(), "the cache with a server up reads no file")

	// A server that died by itself is still in the struct but is not running.
	pid := serverPid(t, l)
	p, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, p.Kill())
	waitDead(t, pid)
	// The process is gone for the system before the goroutine that waits for
	// it has said so, and Dimension asks that goroutine: on Windows the gap
	// was wide enough to answer from the cache.
	srv := l.up.Load()
	require.NotNil(t, srv)
	require.Eventually(t, srv.exited, 5*time.Second, 5*time.Millisecond)
	_, err = l.Dimension(context.Background())
	require.ErrorIs(t, err, ErrModelChanged)
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Len(t, logLines(t, log, "start"), 1, "Dimension starts no server")

	rt.label.Store("test-model")
	d, err = l.Dimension(context.Background())
	require.NoError(t, err)
	assert.Equal(t, fakeDim, d)
	assert.Len(t, logLines(t, log, "start"), 1, "the cached size needs no server")

	// A server stopped by the idle timer, as well.
	_, err = l.Embed(context.Background(), []string{"a"})
	require.NoError(t, err)
	l.sem <- struct{}{}
	l.drop()
	<-l.sem
	rt.label.Store("other@0123456789ab")
	_, err = l.Dimension(context.Background())
	require.ErrorIs(t, err, ErrModelChanged)
}

// Without a runtime the check has nothing to ask.
func TestLlamaModelCheckWithoutRuntime(t *testing.T) {
	l := NewLlama("m", nil, "")
	t.Cleanup(func() { l.Close() })
	l.dim.Store(3)
	d, err := l.Dimension(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, d)
}
