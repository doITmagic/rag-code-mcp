package parser

import (
	"strings"
	"testing"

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
	_, _, err := ParseTree("go", []byte("package p\n"+strings.Repeat("(\n", 200_000)))
	require.ErrorContains(t, err, "nested 200000 deep")
	tree, _, err := ParseTree("go", []byte("package p\nvar s = `"+strings.Repeat("(\n", 9000)+strings.Repeat("a comment\n", 30_000)+"`\n"))
	require.NoError(t, err)
	assert.False(t, tree.RootNode().HasError())
}
