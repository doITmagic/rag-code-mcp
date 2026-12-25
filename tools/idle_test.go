package tools

import (
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/stretchr/testify/require"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
)

// A server left alone after a tool call that parsed a file does not keep the
// grammar and the parser of that call, whether it answered or failed.
func TestIdleFree(t *testing.T) {
	old := freeAfter
	freeAfter = 50 * time.Millisecond
	t.Cleanup(func() { freeAfter = old })
	for name, end := range map[string]func(){
		"answer": func() { _, _, _ = answer("ok", "", nil, nil, false) },
		"fail":   func() { _, _, _ = fail("no such symbol") },
	} {
		tree, _, err := parser.ParseTree("python", []byte("x = 1\n"))
		require.NoError(t, err)
		parser.ReleaseTree(tree)
		loaded, _ := grammars.EmbeddedLanguageCacheStats()
		require.Positive(t, loaded)
		end()
		require.Eventually(t, func() bool { n, _ := grammars.EmbeddedLanguageCacheStats(); return n == 0 }, 5*time.Second, 10*time.Millisecond, name)
	}
}

// The buffers of a sync.Pool outlive one collection, so one collection left up
// to 122 MB in an idle server until the runtime's own, two minutes later.
func TestIdleFreeEmptiesPools(t *testing.T) {
	old := freeAfter
	freeAfter = 50 * time.Millisecond
	t.Cleanup(func() { freeAfter = old })
	var pool sync.Pool
	func() {
		b := make([]byte, 64<<20)
		runtime.GC() // the one the allocation started
		pool.Put(&b)
	}()
	_, _, _ = answer("ok", "", nil, nil, false)
	require.Eventually(t, func() bool {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc < 40<<20
	}, 5*time.Second, 50*time.Millisecond)
	runtime.KeepAlive(&pool)
}
