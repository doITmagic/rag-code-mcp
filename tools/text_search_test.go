package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func searchFor(t *testing.T, v *env, query string, more map[string]any) (Response, []SearchHit) {
	t.Helper()
	args := map[string]any{"workspace_root": v.root, "query": query}
	for k, x := range more {
		args[k] = x
	}
	r, _ := v.call(t, "rag_search", args)
	require.Equal(t, "ok", r.Status)
	var out struct{ Results []SearchHit }
	data(t, r, &out)
	return r, out.Results
}

// addFile writes a file of the workspace and waits until it is indexed.
func addFile(t *testing.T, v *env, rel, src string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(v.root, rel), []byte(src), 0o644))
	w, err := v.e.Workspace(v.root)
	require.NoError(t, err)
	w.Index(false)
	require.Eventually(t, func() bool {
		hits, err := w.Scroll(context.Background(), store.Filter{FilePath: filepath.Join(v.root, rel)}, 1)
		s := w.Status()
		return err == nil && len(hits) > 0 && !s.Running && !s.Queued
	}, 10*time.Second, 20*time.Millisecond)
}

// A description is searched by its words too: the vectors of the fake embedder
// mean nothing, so only the words can find the function.
func TestSearchByWords(t *testing.T) {
	v := newEnv(t, true, nil)
	addFile(t, v, "pkg/w.fk", "func SendMonthlyReport\n  call mailer.deliver\nfunc Other\n")
	_, hits := searchFor(t, v, "report sent monthly by mailer", nil)
	require.NotEmpty(t, hits)
	assert.Equal(t, "m/pkg.SendMonthlyReport", hits[0].QualifiedName)
	assert.Contains(t, []string{"text", "semantic"}, hits[0].Match)
	_, hits = searchFor(t, v, "report sent monthly by mailer", map[string]any{"path_prefix": "other"})
	for _, h := range hits {
		assert.NotEqual(t, "m/pkg.SendMonthlyReport", h.QualifiedName, "the filters hold for the words too")
	}
}

func TestFuse(t *testing.T) {
	h := func(name string) store.Hit {
		return store.Hit{Symbol: parser.Symbol{ID: name, Name: name, QualifiedName: name}}
	}
	got := fuse(nil, []store.Hit{h("near"), h("both")}, []store.Hit{h("both"), h("worded")})
	ranked, _ := rank(got, "/r", "", 10, false)
	var names, match []string
	for _, x := range ranked {
		names, match = append(names, x.QualifiedName), append(match, x.Match)
	}
	assert.Equal(t, []string{"both", "near", "worded"}, names, "found by both comes first")
	assert.Equal(t, []string{"semantic", "semantic", "text"}, match)
	one, _ := rank(fuse(nil, []store.Hit{h("x")}, []store.Hit{h("x")}), "/r", "", 10, false)
	require.Len(t, one, 1)
	assert.InDelta(t, 1, one[0].Score, 1e-6, "first in both is 1")
}
