package index

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
)

// inflightAnalyzer records the most source bytes being analyzed at once.
type inflightAnalyzer struct{ now, peak *atomic.Int64 }

func (inflightAnalyzer) Language() string     { return "budget" }
func (inflightAnalyzer) Extensions() []string { return []string{".bud"} }
func (a inflightAnalyzer) Analyze(f parser.File) ([]parser.Symbol, error) {
	n := a.now.Add(int64(len(f.Source)))
	for p := a.peak.Load(); n > p && !a.peak.CompareAndSwap(p, n); p = a.peak.Load() {
	}
	time.Sleep(20 * time.Millisecond)
	a.now.Add(-int64(len(f.Source)))
	return nil, nil
}

// Tree-sitter needs hundreds of times a file's size while it parses, so the
// source being parsed at once is capped whatever the number of CPUs. A file
// over the cap is parsed alone.
func TestParseBudget(t *testing.T) {
	for _, size := range []int{parseBudget - 100, maxFileSize - 100} {
		testParseBudget(t, size)
	}
}

func testParseBudget(t *testing.T, size int) {
	var now, peak atomic.Int64
	parser.Register(inflightAnalyzer{&now, &peak})
	e := newEnv(t)
	big := strings.Repeat("x\n", size/2)
	for i := range 6 {
		e.write(t, string(rune('a'+i))+".bud", big)
	}
	for i := range 40 {
		e.write(t, "small/"+string(rune('a'+i%26))+string(rune('a'+i/26))+".bud", "y")
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	assert.LessOrEqual(t, peak.Load(), int64(max(256<<10, len(big))))
	assert.GreaterOrEqual(t, peak.Load(), int64(len(big)))
}

// A hand-written file over 256 KiB is indexed by a full run over an index
// that lacks it, as one made by v2.0 does, and by a files run (the watcher);
// one that becomes a bundle leaves the index.
func TestLargeSourceFile(t *testing.T) {
	e := newEnv(t)
	src := "func Copy\n" + strings.Repeat("# a comment line\n", 20_000)
	e.write(t, "small.go", "func A\n")
	a := e.write(t, "structs.go", src)
	md := e.write(t, "changelog.rst", src)
	_, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Len(t, e.symbols(t, a), 1)
	assert.Empty(t, e.symbols(t, md))

	s, err := LoadState(e.root)
	require.NoError(t, err)
	id := s.Files[a].IDs
	delete(s.Files, a)
	require.NoError(t, s.Save())
	require.NoError(t, e.store.DeleteByFile(t.Context(), "c", a))
	assert.Empty(t, e.symbols(t, a))
	st, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, st.Total, "only the file the index lacks")
	assert.Len(t, e.symbols(t, a), 1)
	s, _ = LoadState(e.root)
	assert.Equal(t, id, s.Files[a].IDs)

	b := e.write(t, "job.go", src)
	files := func(f string) func(*Options) { return func(o *Options) { o.Files = []string{f} } }
	_, err = e.run(t, files(b))
	require.NoError(t, err)
	assert.Len(t, e.symbols(t, b), 1)
	e.write(t, "job.go", "func Copy\n"+strings.Repeat("x", 300_000))
	_, err = e.run(t, files(b))
	require.NoError(t, err)
	assert.Empty(t, e.symbols(t, b))
}

// Files are embedded in batches, so a batch must still resolve calls into
// files of a later batch: the run-wide name index is built before any batch.
func TestBatchesResolveForwardReferences(t *testing.T) {
	defer func(old int64) { batchBytes = old }(batchBytes)
	batchBytes = 1 // one file per batch, in path order: a.go before b.go
	e := newEnv(t)
	a := e.write(t, "a.go", "func Foo -> b.Bar\nfunc Qux -> Bar\nfunc Baz -> Dup\n")
	b := e.write(t, "b.go", "func Bar\nfunc Dup\n")
	e.write(t, "c.go", "func Dup\n")
	st, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, st.Done)
	bar := e.symbols(t, b)["Bar"]
	syms := e.symbols(t, a)
	assert.Equal(t, bar.ID, syms["Foo"].Relations[0].TargetID)
	assert.Equal(t, parser.ResolutionExact, syms["Foo"].Relations[0].Resolution)
	assert.Equal(t, bar.ID, syms["Qux"].Relations[0].TargetID)
	assert.Equal(t, parser.ResolutionAmbiguous, syms["Baz"].Relations[0].Resolution)
}
