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
// source being parsed at once is capped whatever the number of CPUs.
func TestParseBudget(t *testing.T) {
	var now, peak atomic.Int64
	parser.Register(inflightAnalyzer{&now, &peak})
	e := newEnv(t)
	for i := range 12 {
		e.write(t, string(rune('a'+i))+".bud", strings.Repeat("x", parseBudget-1))
	}
	for i := range 40 {
		e.write(t, "small/"+string(rune('a'+i%26))+string(rune('a'+i/26))+".bud", "y")
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	assert.LessOrEqual(t, peak.Load(), int64(parseBudget))
	assert.Greater(t, peak.Load(), int64(0))

	// A file over the budget is parsed too, with nothing else beside it.
	e.write(t, "c-over.bud", strings.Repeat("x", maxFileSize-1))
	e.write(t, "d-over.bud", strings.Repeat("x", maxFileSize-1))
	for i := range 12 {
		e.write(t, "new/"+string(rune('a'+i))+".bud", "y")
	}
	_, err = e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(maxFileSize-1), peak.Load())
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
