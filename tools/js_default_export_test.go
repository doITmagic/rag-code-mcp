package tools

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
	_ "github.com/doITmagic/rag-code-mcp/v2/parser/javascript"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var defaultClassFiles = map[string]string{
	"app/base.ts": `export default abstract class Store<T> {
  delete(id: string) { this.drop(id); }
  drop(id: string) {}
}
`,
	"app/use.ts": `import Base from "./base";
export function clear() { Base.delete("x"); }
export default function Screen() { clear(); }
`,
	"mail/Queue.ts": "export default class Mail { send() {} }\n",
	"lib/Mail.ts":   "export class Mail { send() {} }\n",
}

// The members of a default-exported class are stored as
// "<module>.default.<member>": Store.delete answered "no indexed symbol named".
func TestDefaultExportedClassMembers(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, defaultClassFiles)

	var u struct {
		Symbol Candidate    `json:"symbol"`
		Files  []FileUsages `json:"files"`
		Total  int          `json:"total"`
	}
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Store.delete"})
	data(t, r, &u)
	assert.Equal(t, "app/base.default.delete", u.Symbol.QualifiedName, r.Message)
	assert.Equal(t, "Store.delete", u.Symbol.Name)
	assert.Equal(t, 1, u.Total)
	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "clear"})
	data(t, r, &u)
	require.Len(t, u.Files, 1, r.Message)
	assert.Equal(t, "app/use.default", u.Files[0].Usages[0].Caller)
	assert.Equal(t, "Screen", u.Files[0].Usages[0].CallerName)

	var h struct {
		Incoming *Node `json:"incoming"`
	}
	r, _ = v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": "Store.drop", "file_path": "app/base.ts"})
	data(t, r, &h)
	require.NotNil(t, h.Incoming, r.Message)
	require.NotEmpty(t, h.Incoming.Children)
	assert.Equal(t, "Store.delete", h.Incoming.Children[0].Name)

	search := func(q string) []SearchHit {
		var s struct{ Results []SearchHit }
		r, _ := v.call(t, "rag_search", map[string]any{"workspace_root": v.root, "query": q})
		data(t, r, &s)
		require.NotEmpty(t, s.Results, r.Message)
		return s.Results
	}
	for q, want := range map[string]string{"Store.delete": "app/base.default.delete", "app/base.Store": "app/base.default"} {
		hit := search(q)[0]
		assert.Equal(t, want, hit.QualifiedName, q)
		assert.Equal(t, "exact", hit.Match, q)
	}
	assert.Equal(t, "Store", search("Store")[0].Name)

	// A symbol really named Mail.send wins over the default-exported one.
	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Mail.send"})
	data(t, r, &u)
	assert.Equal(t, "ok", r.Status)
	assert.Equal(t, "lib/Mail.Mail.send", u.Symbol.QualifiedName)
	assert.Contains(t, r.Message, "Mail.send in "+filepath.Join(v.root, "mail/Queue.ts"), "the other one is mentioned")
	both := search("Mail.send")
	assert.Equal(t, "lib/Mail.Mail.send", both[0].QualifiedName)
	assert.Equal(t, "mail/Queue.default.send", both[1].QualifiedName)
	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Mail.send", "file_path": "mail/Queue.ts"})
	data(t, r, &u)
	assert.Equal(t, "mail/Queue.default.send", u.Symbol.QualifiedName, r.Message)

	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Shop.delete"})
	assert.Contains(t, r.Message, "no indexed symbol named")

	var c struct{ Symbols []SymbolContext }
	r, res := v.call(t, "rag_read_file_context", map[string]any{"workspace_root": v.root, "file_path": "app/base.ts", "symbol": "Store.delete"})
	require.False(t, res.IsError, r.Message)
	data(t, r, &c)
	require.Len(t, c.Symbols, 1)
	assert.Equal(t, "Store.delete", c.Symbols[0].Name)
}

// A doc heading named like the member of a default-exported class does not
// hide it, as it does not hide the member of any other class.
func TestDefaultExportedClassBesideDocHeading(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, defaultClassFiles)
	v.addFiles(t, map[string]string{"doc/api.fk": "chunk Store.delete\nchunk Mail.send\n"})
	for q, want := range map[string]string{"Store.delete": "app/base.default.delete", "Mail.send": "lib/Mail.Mail.send"} {
		for _, tool := range []string{"rag_find_usages", "rag_call_hierarchy"} {
			var d struct{ Symbol Candidate }
			r, _ := v.call(t, tool, map[string]any{"workspace_root": v.root, "symbol": q})
			data(t, r, &d)
			assert.Equal(t, want, d.Symbol.QualifiedName, "%s: %s", tool, r.Message)
		}
	}
	var s struct{ Results []SearchHit }
	r, _ := v.call(t, "rag_search", map[string]any{"workspace_root": v.root, "query": "Store.delete"})
	data(t, r, &s)
	assert.True(t, slices.ContainsFunc(s.Results, func(h SearchHit) bool {
		return h.QualifiedName == "app/base.default.delete" && h.Match == "exact"
	}), "%+v", s.Results)
}

// The search fallback of a workspace without an index knows the name too.
func TestDefaultExportedClassFallback(t *testing.T) {
	v := newEnv(t, false, func(c *config.Config) { c.AutoIndex = false })
	require.NoError(t, os.MkdirAll(filepath.Join(v.root, "app"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(v.root, "app", "base.ts"), []byte(defaultClassFiles["app/base.ts"]), 0o644))
	var s struct{ Results []SearchHit }
	r, _ := v.call(t, "rag_search", map[string]any{"workspace_root": v.root, "query": "Store.delete"})
	data(t, r, &s)
	require.NotEmpty(t, s.Results, r.Message)
	assert.Equal(t, "app/base.default.delete", s.Results[0].QualifiedName)
}
