package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Real answers of 77,845 and 140,109 characters for limit 4 and 3 (templates
// with images inlined as base64) were refused by the client: content is
// capped by bytes, not only by lines.
func TestSearchAnswerSizeIsBounded(t *testing.T) {
	hits := make([]SearchHit, 30)
	for i := range hits {
		hits[i] = SearchHit{QualifiedName: fmt.Sprintf("m.F%02d", i), FilePath: "/r/a.html", Score: 1, Content: strings.Repeat("x", 60_000) + "\n" + strings.Repeat("line\n", 150)}
	}
	got, left := rank(hits, "/r", "", 30, true)
	require.Len(t, got, 30, "no hit is dropped, only content")
	total := 0
	for _, h := range got {
		total += len(h.Content)
	}
	assert.LessOrEqual(t, total, contentBudget)
	assert.Contains(t, got[0].Content, "more bytes)", "a huge line is cut")
	assert.Contains(t, got[0].Content, "line\nline", "the lines after it are kept")
	assert.Positive(t, left)
	assert.Empty(t, got[29].Content)

	got, left = rank([]SearchHit{{Content: "func A() {}"}}, "/r", "", 10, false)
	assert.Equal(t, "func A() {}", got[0].Content)
	assert.Zero(t, left)
}

func TestSearchSaysContentWasLeftOut(t *testing.T) {
	v := newEnv(t, true, nil)
	for i := range 20 { // 20 symbols of 3,000 bytes: 60 kB of content
		p := filepath.Join(v.root, "big", fmt.Sprintf("f%02d.fk", i))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("func Big\n"+strings.Repeat("  call m/pkg.Foo\n", 180)), 0o644))
	}
	w, err := v.e.Workspace(v.root)
	require.NoError(t, err)
	w.Index(false)
	require.Eventually(t, func() bool {
		s := w.Status()
		return s.Done == 20 && !s.Running && !s.Queued
	}, 10*time.Second, 20*time.Millisecond)
	r, res := v.call(t, "rag_search", map[string]any{"query": "Big", "limit": 20, "full": true})
	assert.Contains(t, r.Message, "content of")
	assert.Less(t, len(res.Content[0].(*mcp.TextContent).Text), contentBudget+20*600)
}

// encoding/json writes < > & as \u003c \u003e \u0026: 6 characters each in
// every HTML, generic or arrow-function line the agent reads.
func TestAnswerKeepsHTMLCharacters(t *testing.T) {
	res, _, err := answer("ok", "", map[string]any{"lines": "<a> && b"}, nil, false)
	require.NoError(t, err)
	assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"<a> && b"`)
}
