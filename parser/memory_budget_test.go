package parser

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A parse that runs out of its memory budget returns a tree with the
// declarations lost in ERROR nodes, and no error: neither 256 KB of data nor
// 1 MB of code may need more than the budget.
func TestMemoryBudgetKeepsLargeFile(t *testing.T) {
	defer func(old uint64) { parseTimeoutMicros = old; ReleaseParsers() }(parseTimeoutMicros)
	parseTimeoutMicros *= 100 // -race
	ReleaseParsers()          // the pools keep the timeout they were made with
	for decl, size := range map[string]int{
		"const t = [{a: 1, b: [{c: x, d: {e: f(x)}}]}, {a: 2, b: [{c: y}]}];\n":                                      256 << 10,
		"function f(a, b) {\n  // the sum\n  if (a > b) {\n    return this.g(a, [1, 2]);\n  }\n  return a + b;\n}\n": MaxSource,
	} {
		n := size / len(decl)
		tree, _, err := ParseTree("javascript", []byte(strings.Repeat(decl, n)))
		require.NoError(t, err)
		assert.False(t, tree.RootNode().HasError())
		assert.Len(t, NamedChildren(tree.RootNode()), n)
		ReleaseTree(tree)
	}
}

// The timeout does not stop error recovery in time: a large file of unclosed
// brackets is refused before the parse, one with them in a string is not.
func TestLargeBracketCascadeIsRefused(t *testing.T) {
	_, _, err := ParseTree("javascript", []byte(strings.Repeat("(\n", 200_000)))
	require.ErrorContains(t, err, "not parsed: brackets nested 200000 deep") // not the check after the parse
	tree, _, err := ParseTree("javascript", []byte("const s = `"+strings.Repeat("(\n", 9000)+strings.Repeat("a comment\n", 30_000)+"`\n"))
	require.NoError(t, err)
	assert.False(t, tree.RootNode().HasError())
}

// The modules that files import are parsed outside the index's budget, by both
// workers at once: only one is parsed at a time.
func TestParseImportedOneAtATime(t *testing.T) {
	importMu.Lock() // another module is being parsed
	done := make(chan error)
	go func() {
		_, _, err := ParseImported("javascript", []byte("export const a = 1;\n"))
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("a module was parsed next to another one")
	case <-time.After(200 * time.Millisecond):
	}
	importMu.Unlock()
	require.NoError(t, <-done)
}
