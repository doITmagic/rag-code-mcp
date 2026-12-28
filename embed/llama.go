package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	batchSize  = 16
	batchBytes = 8 << 10 // the most text in one request of several; the server embeds inputs one by one, so more gains nothing
	batchMin   = 1 << 10
	batchTime  = time.Second // what a request of several texts should take at most: a search waits behind it
	retryDelay = time.Second
	probeText  = "dimension probe"
	// DefaultTokens is the longest input, in tokens, the built-in model
	// (EmbeddingGemma 2) takes: its context window.
	DefaultTokens = 8192
	// cutMargin is how many tokens short of the limit a refused input is cut
	// to: the count of the cut text is an estimate.
	cutMargin = 64
	// defaultIdle is how long the server stays up after the last call: the
	// model is loaded for the next search of a work session, and freed when the
	// editor is left open and idle.
	defaultIdle = 30 * time.Minute
	// longText is a text, in bytes, after which the server is stopped sooner
	// (longIdle): it keeps the memory of the longest input until it ends, on a
	// CPU 200 MB more after 6 KB and 1 GB more after 24 KB.
	longText = 4 << 10
	// IdleNever, as Llama.IdleStop, keeps the server up until Close.
	IdleNever time.Duration = -1
)

// longIdle is the idle stop of a server that has read a text over longText,
// which index runs do and searches do not. A variable so that the tests can
// lower it.
var longIdle = 2 * time.Minute

// Runtime finds the files the embedder runs: llama.cpp's llama-server and a
// GGUF embedding model. internal/llama downloads and checks them.
type Runtime interface {
	// Ensure returns both paths, fetching what is missing.
	Ensure(ctx context.Context) (server, model string, err error)
	// Installed reports whether both are on disk already.
	Installed() bool
	// RuntimeName names the runtime for status output.
	RuntimeName() string
	// Env is what to add to the environment of the server, as "NAME=value".
	Env() []string
	// ModelLabel is the name of the model file as it is on disk now; the
	// embedder compares it, each time it starts the server, with the one it was
	// created with.
	ModelLabel() string
}

// Status is what rag_server_info reports about the embedder.
type Status struct {
	Model   string `json:"model"`
	Runtime string `json:"runtime"`
	// State is running (the model is loaded, by this process or by another one
	// whose server the last search used), starting (the files are being
	// fetched or the model is loading, also after the call that began it gave
	// up), stopped (it starts on the next call) or not_installed (the next
	// call downloads it first).
	State string `json:"state"`
	Error string `json:"error,omitempty"` // why the last start failed
	// IdleStop is how long the loaded model outlives the last call: a duration,
	// or "never" while this process runs.
	IdleStop string `json:"idle_stop,omitempty"`
}

// Llama embeds with a llama-server this process runs itself: started on a
// loopback port by the first call (or by Warm), stopped after IdleStop without
// one, by this or another process, and by Close. A search uses the loaded server
// of another RagCode process instead, when there is one (borrow). Nothing else
// is needed on the machine.
type Llama struct {
	// Threads caps the CPU threads the model computes with; 0 lets llama.cpp
	// pick. Set before use.
	Threads int
	// MinFreeMB is the free memory needed to load the model; with less, a
	// call that would start the server fails with ErrLowMemory. 0 turns the
	// check off.
	MinFreeMB int
	// IdleStop is how long the server outlives the last call; 0 means 30
	// minutes, IdleNever keeps it until Close. Set before use.
	IdleStop time.Duration
	// MaxTokens is the context the server is started with: the longest input
	// it embeds whole. 0 means DefaultTokens. A model trained for less gets
	// its own limit from the server. Set before use.
	MaxTokens int

	model  string
	rt     Runtime
	runDir string // where the records of the running servers are kept, for orphan cleanup and borrow
	client *http.Client
	dim    atomic.Int32 // 0 until the first successful probe
	batch  atomic.Int64 // bytes the server embeds in batchTime, by the last index request; 0 before it

	sem     chan struct{} // one-slot lock over the fields below; a channel so that waiting honours a context
	srv     *server
	up      atomic.Pointer[server] // srv once its model is loaded; readable without the lock
	lent    atomic.Pointer[loan]   // the server of another process that answered the last search, for Status
	users   int                    // calls using srv now
	lastUse time.Time              // when users last dropped to 0
	timer   *time.Timer            // the idle stop, armed by the last release
	fetch   *fetch                 // a download in progress
	fetchOn atomic.Bool            // fetch's Ensure is running; readable without the lock
	failed  error                  // how the last download nobody waited for ended, until a call that cannot wait reports it
	closed  bool
	bg      context.Context // ends with Close; downloads run under it
	bgStop  context.CancelFunc

	// What Status reports, under its own lock: a start may hold sem for as
	// long as a download takes, and Status must answer meanwhile.
	stMu    sync.Mutex
	state   string // "", "starting" or "running"
	lastErr string
}

// NewLlama returns an embedder for model, run from the files rt provides.
// runDir holds one small record per running server. It first removes the
// servers that RagCode processes killed before this one left behind: waiting
// for a model load to do it would leave them up as long as nothing loads.
func NewLlama(model string, rt Runtime, runDir string) *Llama {
	bg, stop := context.WithCancel(context.Background())
	l := &Llama{model: model, rt: rt, runDir: runDir, sem: make(chan struct{}, 1), bg: bg, bgStop: stop}
	// llama-server never redirects; another program on its old port must not
	// send a key or a query anywhere else.
	l.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if runDir != "" {
		sweep(runDir, l.client)
	}
	return l
}

// Model returns the embedding model name.
func (l *Llama) Model() string { return l.model }

// idle is IdleStop with 0 resolved to the default; negative means never.
func (l *Llama) idle() time.Duration {
	if l.IdleStop == 0 {
		return defaultIdle
	}
	return l.IdleStop
}

// maxTokens is the context the server is started with.
func (l *Llama) maxTokens() int {
	if l.MaxTokens > 0 {
		return l.MaxTokens
	}
	return DefaultTokens
}

// Embed embeds texts in batches of at most 16 texts and 8 KiB, less on a slow
// machine (batchTime); a longer text goes alone. One request per batch. A text
// longer than the model context is cut to fit. The server's refusal is the one place a symbol is
// cut by tokens: the caller sends whole whatever it holds (the index bounds
// only the bytes, far above what the model takes), so a text that fits the
// model is never cut by an estimate.
func (l *Llama) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for start, end := 0, 0; start < len(texts); start = end {
		end = start + 1
		limit := int(max(batchMin, min(batchBytes, l.batch.Load())))
		for size := len(texts[start]); end < len(texts) && end-start < batchSize && size+len(texts[end]) <= limit; end++ {
			size += len(texts[end])
		}
		vecs, err := l.embedBatch(ctx, texts[start:end])
		var big *tooLargeError
		if errors.As(err, &big) {
			vecs, err = l.embedCut(ctx, texts[start:end], big)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

// Dimension probes the model once and caches the vector size. A failed probe
// is retried on the next call.
func (l *Llama) Dimension(ctx context.Context) (int, error) {
	if d := l.dim.Load(); d > 0 {
		// A running server holds the model the name was made for. Without one,
		// the cached size must not hide a replaced file from the caller that
		// drops an index on a changed model; this takes no lock, so it does not
		// wait for a download or a model load.
		if s := l.up.Load(); s == nil || s.exited() {
			if err := l.checkModel(); err != nil {
				return 0, err
			}
		}
		return int(d), nil
	}
	vecs, err := l.embedBatch(ctx, []string{probeText})
	if err != nil {
		return 0, err
	}
	l.dim.Store(int32(len(vecs[0])))
	return len(vecs[0]), nil
}

// checkModel refuses a model file other than the one the index is named
// after. It is asked at every server start and by Dimension while no server
// runs, so a file replaced while RagCode runs is never loaded under the old
// name; putting the old file back makes the next call work again. A model
// that could not be read when RagCode started is named without a fingerprint,
// so it is refused once it appears, until RagCode is restarted.
func (l *Llama) checkModel() error {
	if l.rt == nil {
		return nil
	}
	now := l.rt.ModelLabel()
	if now == l.model {
		return nil
	}
	return fmt.Errorf("%w: %w (indexed as %s, the file is now %s): restart RagCode to re-index with it, or put the old file back", ErrUnavailable, ErrModelChanged, l.model, now)
}

// Status reports the embedder without starting or downloading anything.
func (l *Llama) Status() Status {
	s := Status{Model: l.model, Runtime: l.rt.RuntimeName(), State: "stopped", IdleStop: "never"}
	if d := l.idle(); d > 0 {
		s.IdleStop = d.String()
	}
	l.stMu.Lock()
	state, lastErr := l.state, l.lastErr
	l.stMu.Unlock()
	if srv := l.up.Load(); state == "running" && srv != nil {
		if srv.exited() {
			state = "" // it died on its own: the next call starts another
		} else if srv.cpu {
			s.Runtime += ", on the CPU: it did not start on the GPU"
		}
	}
	switch {
	case state != "":
		s.State = state
	case l.lent.Load().up():
		s.State, lastErr = "running", "" // the last search found it loaded in another process
	case !l.rt.Installed():
		s.State = "not_installed"
	}
	s.Error = lastErr
	return s
}

// Warm loads the model before any call needs it, so that the first search
// finds it loaded; a model another process has loaded and lends is enough. It
// never downloads: with the runtime or model missing it does nothing, and the
// first real call fetches them. It asks for twice MinFreeMB, since nobody is
// waiting for it, and records nothing in Status when it is refused or fails: the
// error is for the caller to log. The loaded server is stopped by IdleStop like
// any other, and Close ends a load in progress.
func (l *Llama) Warm(ctx context.Context) error {
	if l.rt == nil || !l.rt.Installed() || l.up.Load() != nil {
		return nil
	}
	bctx, cancel := context.WithTimeout(ctx, borrowWait)
	defer cancel()
	if b := l.borrow(bctx); b != nil {
		l.lent.Store(b)
		return nil
	}
	if err := l.checkMemory(2); err != nil {
		return err
	}
	if _, err := l.acquire(WithoutFetchWait(ctx), true); err != nil {
		return err
	}
	l.release()
	return nil
}

// Close stops the server; later calls fail with ErrUnavailable.
func (l *Llama) Close() error {
	l.bgStop()
	l.sem <- struct{}{}
	defer func() { <-l.sem }()
	l.closed = true
	l.drop()
	return nil
}

// embedCut embeds texts, which the server refused together with refused, one
// by one, cutting each until the server takes it.
func (l *Llama) embedCut(ctx context.Context, texts []string, refused *tooLargeError) ([][]float32, error) {
	shorter := func(t string, big *tooLargeError) string {
		limit := big.limit
		if limit <= 0 {
			limit = l.maxTokens()
		}
		return cut(t, big.tokens, limit)
	}
	out := make([][]float32, 0, len(texts))
	for _, t := range texts {
		if len(texts) == 1 {
			t = shorter(t, refused) // the refusal was about this very text
		}
		for {
			vecs, err := l.embedBatch(ctx, []string{t})
			var big *tooLargeError
			if errors.As(err, &big) {
				if s := shorter(t, big); len(s) < len(t) {
					t = s
					continue
				}
			}
			if err != nil {
				return nil, err
			}
			out = append(out, vecs[0])
			break
		}
	}
	return out, nil
}

// cut shortens t, which the server counted as tokens tokens against a limit
// of limit, so that it should fit: to the share that fits, a little under the
// limit, when the count is known, to half otherwise. It never cuts inside a
// character, and returns t itself when t is a single character.
func cut(t string, tokens, limit int) string {
	n := len(t) / 2
	if tokens > limit && limit > 0 {
		keep := limit - min(cutMargin, limit/8)
		n = int(int64(len(t)) * int64(keep) / int64(tokens))
	}
	for n > 0 && !utf8.RuneStart(t[n]) {
		n--
	}
	if n == 0 {
		_, n = utf8.DecodeRuneInString(t) // at least the first character
	}
	return t[:n]
}

// embedBatch sends one request, retrying once after a connection-level
// failure: the server may have been stopped or have died, and the second
// attempt starts it again. A short query that must not wait goes first to the
// server of another process, if one can take it now.
func (l *Llama) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	body, err := json.Marshal(map[string]any{"input": texts})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	var vecs [][]float32
	if fetchWaitDisabled(ctx) && len(body) <= borrowBytes {
		var big *tooLargeError
		if vecs, err = l.callBorrowed(ctx, body, len(texts)); err == nil || errors.As(err, &big) {
			return vecs, err
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
		}
	}
	for attempt := 0; ; attempt++ {
		vecs, err = l.call(ctx, body, texts)
		if err == nil {
			return vecs, nil
		}
		var te *transportError
		if attempt > 0 || !errors.As(err, &te) || ctx.Err() != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(retryDelay):
		}
	}
}

// call makes sure this process's server runs and posts body to it. While a call
// of an index run is on it, the searches of other processes stay away: a batch
// can hold the one slot for a minute.
func (l *Llama) call(ctx context.Context, body []byte, texts []string) ([][]float32, error) {
	s, err := l.acquire(ctx, false)
	if err != nil {
		return nil, err
	}
	defer l.release()
	if slices.ContainsFunc(texts, func(t string) bool { return len(t) > longText }) {
		s.long.Store(true)
	}
	if fetchWaitDisabled(ctx) {
		return l.post(ctx, s.base, s.key, body, len(texts))
	}
	s.mark(busyFor)
	defer s.mark(busyGap)
	began := time.Now()
	vecs, err := l.post(ctx, s.base, s.key, body, len(texts))
	if err == nil && len(body) >= batchMin/2 { // a shorter one says more about the call than about the model
		l.batch.Store(int64(float64(len(body)) * float64(batchTime) / float64(max(time.Since(began), time.Millisecond))))
	}
	return vecs, err
}

// post sends body, a request of n inputs, to /v1/embeddings of a server.
func (l *Llama) post(ctx context.Context, base, key string, body []byte, n int) ([][]float32, error) {
	// No clock here: the caller's context and a closed connection end it.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := l.client.Do(req)
	if err != nil {
		return nil, &transportError{err}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
			msg = e.Error.Message
		}
		if big := parseTooLarge(msg); big != nil {
			return nil, big
		}
		return nil, fmt.Errorf("%w: llama-server %s: %s", ErrUnavailable, res.Status, msg)
	}
	var resp struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		return nil, fmt.Errorf("%w: bad response: %w", ErrUnavailable, err)
	}
	if len(resp.Data) != n {
		return nil, fmt.Errorf("%w: got %d embeddings for %d inputs", ErrUnavailable, len(resp.Data), n)
	}
	out := make([][]float32, n)
	for _, d := range resp.Data {
		if d.Index < 0 || d.Index >= n || out[d.Index] != nil || len(d.Embedding) == 0 {
			return nil, fmt.Errorf("%w: bad embedding for input %d", ErrUnavailable, d.Index)
		}
		out[d.Index] = d.Embedding
	}
	return out, nil
}

// tooLargeError is the server refusing an input longer than its context.
type tooLargeError struct {
	msg    string
	tokens int // what the server counted; 0 when it did not say
	limit  int // what the server takes; 0 when it did not say
}

// The two refusals of llama-server for an input it cannot embed whole: over
// the batch (which Llama sets to the context) and over the context of the
// slot, which is the model's own when that is smaller than the one asked for.
const (
	overBatch   = "too large to process"
	overContext = "larger than the max context size"
)

// parseTooLarge returns the refusal msg is, with the counts it names, or nil
// for any other error.
func parseTooLarge(msg string) *tooLargeError {
	var limitAt string
	switch {
	case strings.Contains(msg, overBatch):
		limitAt = "current batch size: "
	case strings.Contains(msg, overContext):
		limitAt = "max context size ("
	default:
		return nil
	}
	big := &tooLargeError{msg: msg}
	if i := strings.Index(msg, "input ("); i >= 0 {
		_, _ = fmt.Sscanf(msg[i:], "input (%d tokens)", &big.tokens)
	}
	if i := strings.Index(msg, limitAt); i >= 0 {
		_, _ = fmt.Sscanf(msg[i+len(limitAt):], "%d", &big.limit)
	}
	return big
}

func (e *tooLargeError) Error() string { return "embed: embedder unavailable: llama-server: " + e.msg }
func (e *tooLargeError) Unwrap() error { return ErrUnavailable }

type transportError struct{ err error }

func (e *transportError) Error() string   { return "embed: embedder unavailable: " + e.err.Error() }
func (e *transportError) Unwrap() []error { return []error{ErrUnavailable, e.err} }
