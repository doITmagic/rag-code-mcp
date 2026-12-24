package parser

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A parse that runs out of its memory budget returns a tree with the
// declarations lost in ERROR nodes, and no error: a valid table test of
// 245 KB has to stay under the budget.
func TestMemoryBudgetKeepsLargeFile(t *testing.T) {
	defer func(old uint64) { parseTimeoutMicros = old; ReleaseParsers() }(parseTimeoutMicros)
	parseTimeoutMicros *= 100 // -race
	ReleaseParsers()          // the pools keep the timeout they were made with
	const decl = "\nvar v = []T{{A: 1, B: []U{{C: x, D: map[string]V{\"a\": {E: f(x)}}}}}, {A: 2, B: []U{{C: y}}}}\n"
	n := 245<<10/len(decl) + 1
	tree, _, err := ParseTree("go", []byte("package p\n"+strings.Repeat(decl, n)))
	require.NoError(t, err)
	assert.False(t, tree.RootNode().HasError())
	assert.Len(t, NamedChildren(tree.RootNode()), n+1)
}

// The timeout does not stop error recovery in time: a large file of unclosed
// brackets is refused before the parse, one with them in a string is not.
func TestLargeBracketCascadeIsRefused(t *testing.T) {
	_, _, err := ParseTree("javascript", []byte(strings.Repeat("(\n", 200_000)))
	require.ErrorContains(t, err, "not parsed: brackets nested 200000 deep") // not the check after the parse
	tree, _, err := ParseTree("go", []byte("package p\nvar s = `"+strings.Repeat("(\n", 9000)+strings.Repeat("a comment\n", 30_000)+"`\n"))
	require.NoError(t, err)
	assert.False(t, tree.RootNode().HasError())
}

// The modules that files import are parsed outside the index's budget, by both
// workers at once: they have one of their own.
func TestParseImportedWaitsForBudget(t *testing.T) {
	require.NoError(t, importBudget.Acquire(t.Context(), 1)) // another module is being parsed
	done := make(chan error)
	go func() {
		_, _, err := ParseImported("javascript", []byte("export const a = 1;\n/*"+strings.Repeat("x", largeSource)+"*/"))
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("a module over 256 KiB was parsed next to another one")
	case <-time.After(200 * time.Millisecond):
	}
	importBudget.Release(1)
	require.NoError(t, <-done, "a module over the budget takes all of it")
}
