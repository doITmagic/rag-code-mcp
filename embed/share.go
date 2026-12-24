package embed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	// borrowWait bounds a query on another process's server: past it the search
	// loads its own model, as it would have without that server.
	borrowWait = 2 * time.Second
	// borrowBytes is the longest request sent to another process's server: a
	// longer query may take a slow CPU more than borrowWait.
	borrowBytes = 1 << 10
	// busyFor is how far ahead an index batch marks the record of its server as
	// busy: more than a batch takes. The end of the batch replaces the mark, and
	// it runs out by itself if that never comes.
	busyFor = 10 * time.Minute
	// busyGap keeps the mark between two batches of one index run.
	busyGap = 3 * time.Second
)

// serves is what must be equal for the server of one process to answer the
// searches of another: the first three decide the vectors, the last the speed.
// Records of releases before it have none of it, and so match nobody.
type serves struct {
	Model     string `json:"model"`
	Runtime   string `json:"runtime"`
	MaxTokens int    `json:"max_tokens"`
	Threads   int    `json:"threads"`
}

func (l *Llama) serves() serves {
	return serves{Model: l.model, Runtime: l.rt.RuntimeName(), MaxTokens: l.maxTokens(), Threads: l.Threads}
}

// loan is a server of another process that a search used, and its record.
type loan struct {
	record
	path string
}

// up reports whether the server still runs, without asking it.
func (b *loan) up() bool {
	if b == nil {
		return false
	}
	_, err := os.Stat(b.path) // the owner removes it with the server
	return err == nil && pidAlive(b.Owner) && pidAlive(b.Server)
}

// borrow finds a running server of another process that can answer a search of
// this one, or nil. The modification time of a record is when its server was
// last used, which the owner's idle stop reads (armIdle); one in the future
// says that the owner is indexing. It is no field of the record, so that nobody
// rewrites a file others are reading.
//
// shortcut: a server still loading its model is not waited for, so processes
// that first search within the seconds of one load each start their own; add a
// lock file around the start if that turns out to be common.
func (l *Llama) borrow(ctx context.Context) *loan {
	if s := l.up.Load(); s != nil && !s.exited() {
		return nil // this process has its own
	}
	// A replaced model file is refused here as it is before a start.
	if l.rt == nil || l.bg.Err() != nil || l.checkModel() != nil {
		return nil
	}
	recs, _ := filepath.Glob(filepath.Join(l.runDir, "llama-*.json"))
	for _, p := range recs {
		if !lendable(p) {
			continue
		}
		b := &loan{path: p}
		data, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(data, &b.record) != nil || b.serves != l.serves() || b.Owner == os.Getpid() {
			continue
		}
		// The pids only spare a request to a dead port: either may be another
		// program by now, so the answer to the key decides.
		if !pidAlive(b.Owner) || !pidAlive(b.Server) {
			continue
		}
		if status, same := b.ask(ctx, l.client); status != http.StatusOK || !same {
			continue
		}
		// An index batch may have started meanwhile: its mark must stay.
		// shortcut: one that starts between this look and the touch still loses
		// it, and each session that searches during it waits borrowWait once; keep
		// the mark in a file of its own if that is ever seen.
		if !lendable(p) {
			continue
		}
		now := time.Now()
		_ = os.Chtimes(p, now, now)
		return b
	}
	return nil
}

// lendable reports whether the record p is there and not marked busy.
func lendable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.ModTime().After(time.Now())
}

// callBorrowed posts body to the server of another process. Any error but a
// refused input means that this process has to use its own.
func (l *Llama) callBorrowed(ctx context.Context, body []byte, n int) ([][]float32, error) {
	ctx, cancel := context.WithTimeout(ctx, borrowWait)
	defer cancel()
	defer context.AfterFunc(l.bg, cancel)() // Close ends it
	b := l.borrow(ctx)
	l.lent.Store(b)
	if b == nil {
		return nil, ErrUnavailable
	}
	vecs, err := l.post(ctx, b.base(), b.Key, body, n)
	if d := int(l.dim.Load()); err == nil && d > 0 && len(vecs[0]) != d {
		err = fmt.Errorf("%w: a vector of %d numbers, not %d", ErrUnavailable, len(vecs[0]), d)
	}
	var big *tooLargeError
	if err != nil && !errors.As(err, &big) {
		l.lent.Store(nil)
	}
	return vecs, err
}

// base is the address of the server: always this machine, whatever the record says.
func (r record) base() string { return "http://127.0.0.1:" + strconv.Itoa(r.Port) }

// ask sends the key of the record to /props. It returns the status, 0 without an
// answer, and whether the body names the model file of the record: another
// program that took the port may answer 200 to anything, and so does a
// llama-server started without a key, whatever its model.
func (r record) ask(ctx context.Context, c *http.Client) (status int, same bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base()+"/props", nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("Authorization", "Bearer "+r.Key)
	res, err := c.Do(req)
	if err != nil {
		return 0, false
	}
	defer res.Body.Close()
	var props struct {
		ModelPath string `json:"model_path"`
	}
	err = json.NewDecoder(res.Body).Decode(&props)
	return res.StatusCode, err == nil && props.ModelPath != "" && props.ModelPath == r.ModelPath
}

// mark sets the modification time of the server's record to d from now (see
// borrow).
func (s *server) mark(d time.Duration) {
	t := time.Now().Add(d)
	_ = os.Chtimes(s.rec, t, t)
}

// usedSince is how long ago another process last used the server; negative when
// the record is gone or marked busy.
func (s *server) usedSince() time.Duration {
	fi, err := os.Stat(s.rec)
	if err != nil {
		return -1
	}
	return time.Since(fi.ModTime())
}
