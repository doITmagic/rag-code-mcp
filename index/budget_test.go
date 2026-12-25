package index

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/doITmagic/rag-code-mcp/v2/embed"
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
	assert.LessOrEqual(t, peak.Load(), int64(max(parseBudget, len(big))))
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

// heapAnalyzer makes a symbol with 1 MiB of content of every file and records
// the live heap the run had by then.
type heapAnalyzer struct {
	live  *[]uint64
	files int
}

func (heapAnalyzer) Language() string     { return "heap" }
func (heapAnalyzer) Extensions() []string { return []string{".heap"} }
func (a heapAnalyzer) Analyze(f parser.File) ([]parser.Symbol, error) {
	if len(f.Source) == parseBudget && len(*a.live) < a.files { // files of the budget's size come one at a time
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		*a.live = append(*a.live, m.HeapAlloc)
	}
	return parser.Finalize(f, []parser.Symbol{{Name: filepath.Base(f.Path), Kind: parser.KindChunk, Content: strings.Repeat("x", 1<<20)}}), nil
}

// The name pass reads every file before any is embedded: it must not hold
// their content meanwhile.
func TestNamePassHoldsNoContent(t *testing.T) {
	var live []uint64
	const files = 40
	parser.Register(heapAnalyzer{&live, files})
	e := newEnv(t)
	for i := range files {
		e.write(t, fmt.Sprintf("%02d.heap", i), strings.Repeat("x", parseBudget))
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	require.Len(t, live, files)
	assert.Less(t, int64(live[files-1])-int64(live[0]), int64(10<<20), "40 MiB of content were parsed")
}

// treeAnalyzer parses with tree-sitter, as the real analyzers do.
type treeAnalyzer struct{}

func (treeAnalyzer) Language() string     { return "tree" }
func (treeAnalyzer) Extensions() []string { return []string{".tree"} }
func (treeAnalyzer) Analyze(f parser.File) ([]parser.Symbol, error) {
	tree, _, err := parser.ParseTree("python", f.Source)
	if err != nil {
		return nil, err
	}
	defer parser.ReleaseTree(tree)
	return parser.Finalize(f, []parser.Symbol{{Name: "x", Kind: parser.KindChunk, Content: string(f.Source)}}), nil
}

// The embedding is the long part of a run: the parsers and grammars are gone
// by then, in a files run too, and after the run.
func TestNoParserHeldWhileEmbedding(t *testing.T) {
	parser.Register(treeAnalyzer{})
	e := newEnv(t)
	held := []int{}
	h := &hookEmbedder{Fake: embed.Fake{Dim: 8}, before: func(context.Context, int32) error {
		n, _ := grammars.EmbeddedLanguageCacheStats()
		held = append(held, n)
		return nil
	}}
	f := e.write(t, "a.tree", "x = 1\n")
	_, err := e.run(t, func(o *Options) { o.Embedder = h })
	require.NoError(t, err)
	e.write(t, "a.tree", "x = 12\n")
	_, err = e.run(t, func(o *Options) { o.Embedder = h; o.Files = []string{f} })
	require.NoError(t, err)
	assert.Equal(t, []int{0, 0}, held)
	n, _ := grammars.EmbeddedLanguageCacheStats()
	assert.Zero(t, n)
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
