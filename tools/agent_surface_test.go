package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/engine"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// indexed is an env with the given files besides its own, indexed.
func indexed(t *testing.T, files map[string]string) *env {
	t.Helper()
	v := newEnv(t, false, nil)
	for p, c := range files {
		p = filepath.Join(v.root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(c), 0o644))
	}
	w, err := v.e.Workspace(v.root)
	require.NoError(t, err)
	w.Index(false)
	require.Eventually(t, func() bool {
		s := w.Status()
		return s.Phase == "done" && !s.Running && !s.Queued
	}, 10*time.Second, 20*time.Millisecond)
	return v
}

func (v *env) search(t *testing.T, args map[string]any) (Response, []SearchHit, []GrepHit) {
	t.Helper()
	args["workspace_root"] = v.root
	r, res := v.call(t, "rag_search", args)
	require.False(t, res.IsError, r.Message)
	var out struct {
		Results []SearchHit
		Grep    []GrepHit
	}
	data(t, r, &out)
	return r, out.Results, out.Grep
}

// The symbol of the name asked for stays before a semantic neighbour that the
// file_path boost lifts over 1.0.
func TestExactBeforeBoostedNeighbour(t *testing.T) {
	got, _ := rank([]SearchHit{
		{QualifiedName: "a.Near", FilePath: "/r/a/x.go", Score: 0.88, Match: "semantic"},
		{QualifiedName: "b.Target", FilePath: "/r/b/b_test.go", Score: 1, Match: "exact"},
	}, "/r", "/r/a/cur.go", 1, false)
	require.Len(t, got, 1)
	assert.Equal(t, "b.Target", got[0].QualifiedName)
}

// More symbols of one name than the old fixed 20 come back up to limit, and
// the answer says when there are more.
func TestSearchManyOfOneName(t *testing.T) {
	files := map[string]string{}
	for i := range 30 {
		files[fmt.Sprintf("p%02d/a.fk", i)] = "func Save\n"
	}
	v := indexed(t, files)
	count := func(hits []SearchHit) (n int) {
		for _, h := range hits {
			if h.Match == "exact" {
				n++
			}
		}
		return n
	}
	r, hits, _ := v.search(t, map[string]any{"query": "Save", "limit": 50})
	assert.Equal(t, 30, count(hits))
	assert.Empty(t, r.Message)
	r, hits, _ = v.search(t, map[string]any{"query": "Save", "limit": 5})
	assert.Equal(t, 5, count(hits))
	assert.Contains(t, r.Message, "raise limit")
}

// "model-v3.1" is searched as one name, not as the word "1".
func TestGrepWholeNameWhenLastSegmentIsANumber(t *testing.T) {
	v := indexed(t, map[string]string{"doc/m.fk": "func Notes\n  uses model-v3.1 here\n  step 1 of 2\n"})
	_, hits, grep := v.search(t, map[string]any{"query": "model-v3.1"})
	require.Len(t, grep, 1)
	assert.Equal(t, 2, grep[0].Line)
	assert.LessOrEqual(t, len(hits), nearLimit, "the text line is the answer")
}

// A name that lives in a file type RagCode does not parse must not look
// like a name that does not exist.
func TestUnparsedFileTypesAreNamed(t *testing.T) {
	v := indexed(t, map[string]string{"rs/src/lib.rs": "fn det_long_side() {}\n"})
	r, _, _ := v.search(t, map[string]any{"query": "det_long_side"})
	assert.Contains(t, r.Message, "is not in the text of the parsed file types either")
	r, hits, _ := v.search(t, map[string]any{"query": "long side of the detector", "path_prefix": "rs"})
	assert.Empty(t, hits)
	assert.Contains(t, r.Message, "no file under rs is indexed")
	r, res := v.call(t, "rag_read_file_context", map[string]any{"workspace_root": v.root, "file_path": "rs/src/lib.rs", "symbol": "det_long_side"})
	assert.True(t, res.IsError)
	assert.Contains(t, r.Message, "pass start_line and end_line")
}

func TestReadSymbolWinsOverLines(t *testing.T) {
	v := newEnv(t, false, nil)
	r, _ := v.call(t, "rag_read_file_context", map[string]any{"workspace_root": v.root, "file_path": "pkg/a.fk", "symbol": "Bar", "start_line": 1, "end_line": 1})
	assert.Contains(t, r.Message, `1 symbols named "Bar"`)
}

// Short words ("si", "un") are inside many names and matched them all.
func TestFallbackIgnoresShortWords(t *testing.T) {
	v := newEnv(t, false, nil)
	require.NoError(t, os.WriteFile(filepath.Join(v.root, "pkg/o.fk"), []byte("func Versiuni\n"), 0o644))
	hits := v.t.fallback(t.Context(), v.root, SearchInput{Query: "un pas si altul"}, store.Filter{})
	assert.Empty(t, hits)
}

// Cline accepts a .clinerules directory: not an error of the index call.
func TestIDERulesSkipDirectories(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".clinerules"), 0o755))
	assert.NoError(t, engine.WriteIDERules(root))
}
