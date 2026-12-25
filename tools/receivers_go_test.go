package tools

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The index holds functions as they were saved, also half typed.
func TestGoNodesOfBrokenSource(t *testing.T) {
	src, err := os.ReadFile("receivers_go.go")
	require.NoError(t, err)
	check := func(src []byte) {
		root := goNodes(src)
		var visit func(n *node)
		visit = func(n *node) {
			require.LessOrEqual(t, n.from, n.to)
			require.LessOrEqual(t, int(n.to), len(src))
			for _, k := range n.kids {
				require.Same(t, n, k.up)
				visit(k)
			}
		}
		if root != nil {
			visit(root)
		}
	}
	for i := 0; i < len(src); i += 101 {
		check(src[:i]) // cut
		check(append(append([]byte{}, src[:i]...), src[min(i+9, len(src)):]...))
	}
	root := goNodes([]byte("package p; func (s *S) F() {\n\tif s.\n\ts.repo.Save()\n}\n"))
	require.NotNil(t, root)
	assert.Equal(t, "method_declaration", root.child(0).kind)
}
