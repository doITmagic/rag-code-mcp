package embed

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownerProcess is another RagCode process: the test binary started again with
// RAGCODE_TEST_OWNER set to the run directory. Each line on its input is a mode
// and a text, "search x" or "index x"; it answers "ok" or the error. The end of
// the input closes it.
func ownerProcess(dir string) {
	os.Setenv("RAGCODE_FAKE_LLAMA", "1") // for the server it starts
	rt := &testRT{server: os.Args[0], model: "m.gguf"}
	rt.installed.Store(true)
	l := NewLlama("test-model", rt, dir)
	l.IdleStop, _ = time.ParseDuration(os.Getenv("RAGCODE_TEST_IDLE"))
	for sc := bufio.NewScanner(os.Stdin); sc.Scan(); {
		mode, text, _ := strings.Cut(sc.Text(), " ")
		ctx := context.Background()
		if mode == "search" {
			ctx = WithoutFetchWait(ctx)
		}
		if _, err := l.Embed(ctx, []string{text}); err != nil {
			fmt.Println(err)
			continue
		}
		fmt.Println("ok")
	}
	l.Close()
}

type owner struct {
	t    *testing.T
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *bufio.Reader
	done chan struct{}
}

func startOwner(t *testing.T, dir string, env ...string) *owner {
	t.Helper()
	o := &owner{t: t, cmd: exec.Command(os.Args[0]), done: make(chan struct{})}
	o.cmd.Env = append(append(os.Environ(), "RAGCODE_FAKE_LLAMA=", "RAGCODE_TEST_OWNER="+dir), env...)
	in, err := o.cmd.StdinPipe()
	require.NoError(t, err)
	out, err := o.cmd.StdoutPipe()
	require.NoError(t, err)
	o.in, o.out = in, bufio.NewReader(out)
	require.NoError(t, o.cmd.Start())
	t.Cleanup(o.exit)
	return o
}

func (o *owner) send(line string) {
	o.t.Helper()
	_, err := fmt.Fprintln(o.in, line)
	require.NoError(o.t, err)
}

func (o *owner) do(line string) {
	o.t.Helper()
	o.send(line)
	got, err := o.out.ReadString('\n')
	require.NoError(o.t, err)
	require.Equal(o.t, "ok\n", got)
}

// exit ends the process as a closed client does.
func (o *owner) exit() {
	select {
	case <-o.done:
	default:
		o.in.Close()
		_ = o.cmd.Wait()
		close(o.done)
	}
}

// waitLines waits for the fake servers to have logged n lines with this prefix.
func waitLines(t *testing.T, log, prefix string, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return len(logLines(t, log, prefix)) == n }, 10*time.Second, 10*time.Millisecond)
}

func search(t *testing.T, l *Llama, text string) time.Duration {
	t.Helper()
	began := time.Now()
	vecs, err := l.Embed(WithoutFetchWait(context.Background()), []string{text})
	require.NoError(t, err)
	assert.Equal(t, fakeVec(text), vecs[0])
	return time.Since(began)
}

func TestSearchUsesTheServerOfAnotherProcess(t *testing.T) {
	l, _, log := newTestLlama(t)
	l.MinFreeMB = 1 << 40 // no memory for a model of its own: none is needed
	startOwner(t, l.runDir).do("search a")

	require.NoError(t, l.Warm(context.Background()))
	assert.Equal(t, "running", l.Status().State)
	d, err := l.Dimension(WithoutFetchWait(context.Background()))
	require.NoError(t, err)
	assert.Equal(t, fakeDim, d)
	search(t, l, "b")
	assert.Len(t, logLines(t, log, "start"), 1, "one model for both processes")
	assert.Equal(t, "running", l.Status().State)

	// Long queries and index runs use the server of the process.
	l.MinFreeMB = 0
	_, err = l.Embed(context.Background(), []string{"c"})
	require.NoError(t, err)
	assert.Len(t, logLines(t, log, "start"), 2)
	assert.NotNil(t, l.up.Load())
}

func TestLongQueryIsNotSentToAnotherProcess(t *testing.T) {
	l, _, log := newTestLlama(t)
	startOwner(t, l.runDir).do("search a")
	search(t, l, strings.Repeat("x", borrowBytes))
	assert.Len(t, logLines(t, log, "start"), 2)
}

// The record says that the owner is indexing, so the search does not wait.
func TestSearchAvoidsAnIndexingOwner(t *testing.T) {
	l, _, log := newTestLlama(t)
	o := startOwner(t, l.runDir)
	o.do("search a")
	o.send("index sleep 3000")
	rec := filepath.Join(l.runDir, "llama-"+strconv.Itoa(o.cmd.Process.Pid)+".json")
	require.Eventually(t, func() bool {
		fi, err := os.Stat(rec)
		return err == nil && time.Until(fi.ModTime()) > busyGap
	}, 5*time.Second, 5*time.Millisecond)
	assert.Nil(t, l.borrow(context.Background()))
	search(t, l, "b")
	assert.Len(t, logLines(t, log, "start"), 2)
}

// A server that is busy without saying so costs borrowWait, once.
func TestSearchLeavesABusyServer(t *testing.T) {
	l, _, log := newTestLlama(t)
	o := startOwner(t, l.runDir)
	o.do("search a")
	o.send("search sleep 4000")
	time.Sleep(200 * time.Millisecond) // it is in the slot
	assert.GreaterOrEqual(t, search(t, l, "b"), borrowWait)
	assert.NotNil(t, l.up.Load(), "its own server now")
	assert.Nil(t, l.borrow(context.Background()), "the next one does not wait again")
	assert.Len(t, logLines(t, log, "start"), 2)
}

func TestSearchDoesNotWaitForALoadingServer(t *testing.T) {
	l, _, log := newTestLlama(t)
	o := startOwner(t, l.runDir, "RAGCODE_FAKE_LOAD_MS=4000")
	o.send("search a")
	waitLines(t, log, "start", 1)
	assert.Nil(t, l.borrow(context.Background()))
	search(t, l, "b")
	assert.Len(t, logLines(t, log, "start"), 2)
}

func TestSearchAfterTheOwnerEnds(t *testing.T) {
	for name, end := range map[string]func(*owner){
		"exit": (*owner).exit,
		"kill": func(o *owner) { _ = o.cmd.Process.Kill(); o.exit() },
	} {
		t.Run(name, func(t *testing.T) {
			l, _, log := newTestLlama(t)
			o := startOwner(t, l.runDir)
			o.do("search a")
			search(t, l, "b")
			require.Len(t, logLines(t, log, "start"), 1)
			end(o)
			assert.Equal(t, "stopped", l.Status().State)
			search(t, l, "c")
			assert.Len(t, logLines(t, log, "start"), 2)
		})
	}
}

// The owner's idle stop counts the searches of others, and only them.
func TestIdleStopSeesOtherProcesses(t *testing.T) {
	l, _, log := newTestLlama(t)
	startOwner(t, l.runDir, "RAGCODE_TEST_IDLE=2s").do("search a")
	for range 22 {
		time.Sleep(200 * time.Millisecond)
		search(t, l, "b")
	}
	assert.Len(t, logLines(t, log, "start"), 1, "the server outlived twice its idle time")
	pid, err := strconv.Atoi(strings.TrimPrefix(logLines(t, log, "start")[0], "start "))
	require.NoError(t, err)
	waitDead(t, pid)
	require.Eventually(t, func() bool { return l.Status().State == "stopped" }, 5*time.Second, 10*time.Millisecond)
}

func TestBorrowKeepsTheModelCheckAndClose(t *testing.T) {
	l, rt, log := newTestLlama(t)
	startOwner(t, l.runDir).do("search a")
	quick := WithoutFetchWait(context.Background())
	rt.label.Store("other-model")
	_, err := l.Embed(quick, []string{"b"})
	require.ErrorIs(t, err, ErrModelChanged)
	rt.label.Store("test-model")
	search(t, l, "b")
	require.NoError(t, l.Close())
	_, err = l.Embed(quick, []string{"b"})
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Len(t, logLines(t, log, "start"), 1)
}

// standIn serves h and leaves a record for it as another process does. It
// returns the path of the record.
func standIn(t *testing.T, dir string, s serves, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	// Two live pids: the parent of this test.
	return writeRecord(t, dir, os.Getppid(), os.Getppid(), port, "k", s)
}

// An index batch that starts while the server answers /props keeps its mark.
func TestBorrowKeepsTheBusyMark(t *testing.T) {
	l, _, _ := newTestLlama(t)
	var rec string
	rec = standIn(t, l.runDir, l.serves(), func(w http.ResponseWriter, _ *http.Request) {
		(&server{rec: rec}).mark(busyFor)
		io.WriteString(w, `{"model_path":"m.gguf"}`)
	})
	assert.Nil(t, l.borrow(context.Background()))
	fi, err := os.Stat(rec)
	require.NoError(t, err)
	assert.Greater(t, time.Until(fi.ModTime()), busyFor/2)
}

// A search on the loaded server of its own process does not read the model file.
func TestSearchOnItsOwnServerSkipsTheModelCheck(t *testing.T) {
	l, rt, _ := newTestLlama(t)
	search(t, l, "a")
	before := rt.labels.Load()
	search(t, l, "b")
	assert.Equal(t, before, rt.labels.Load())
}

// Records that must not be used, and servers that must not be believed: the
// search answers from its own server.
func TestSearchRefusesAWrongServer(t *testing.T) {
	const props = `{"model_path":"m.gguf"}`
	good := serves{Model: "test-model", Runtime: "test", MaxTokens: DefaultTokens}
	for _, c := range []struct {
		name          string
		serves        serves
		props, answer string // what the server says
		asked, sent   bool   // whether it is asked for /props, and sent the query
	}{
		{name: "record of an older release"},
		{name: "another model", serves: serves{Model: "x", Runtime: "test", MaxTokens: DefaultTokens}},
		{name: "another runtime", serves: serves{Model: "test-model", Runtime: "x", MaxTokens: DefaultTokens}},
		{name: "another limit", serves: serves{Model: "test-model", Runtime: "test", MaxTokens: 512}},
		{name: "other threads", serves: serves{Model: "test-model", Runtime: "test", MaxTokens: DefaultTokens, Threads: 1}},
		{name: "refuses the key", serves: good, asked: true},
		{name: "redirects", serves: good, props: "redirect", asked: true},
		{name: "another program", serves: good, props: "<html>", asked: true},
		// A llama-server without a key takes any key.
		{name: "another model file", serves: good, props: `{"model_path":"other.gguf"}`, answer: `{"data":[{"index":0,"embedding":[1,0,0,0,0,0]}]}`, asked: true},
		{name: "no vectors", serves: good, props: props, answer: `{}`, asked: true, sent: true},
		{name: "not JSON", serves: good, props: props, answer: `<html>`, asked: true, sent: true},
		{name: "another size", serves: good, props: props, answer: `{"data":[{"index":0,"embedding":[1,2]}]}`, asked: true, sent: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, _, log := newTestLlama(t)
			l.dim.Store(fakeDim)
			var asked, sent, elsewhere atomic.Bool
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				elsewhere.Store(true)
				io.WriteString(w, props)
			}))
			defer other.Close()
			rec := standIn(t, l.runDir, c.serves, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/embeddings" {
					sent.Store(true)
					io.WriteString(w, c.answer)
					return
				}
				asked.Store(true)
				switch c.props {
				case "":
					http.Error(w, "no", http.StatusUnauthorized)
				case "redirect":
					http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
				default:
					io.WriteString(w, c.props)
				}
			})

			search(t, l, "b")
			assert.Equal(t, c.asked, asked.Load(), "asked")
			assert.Equal(t, c.sent, sent.Load(), "sent the query")
			assert.False(t, elsewhere.Load(), "followed a redirect")
			assert.Len(t, logLines(t, log, "start"), 1, "its own server")
			assert.FileExists(t, rec, "the record of a live owner stays")
		})
	}
}
