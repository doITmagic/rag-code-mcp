package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
	_ "github.com/doITmagic/rag-code-mcp/v2/parser/golang"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const goMod = "module example.com/app\n\ngo 1.25\n"

// hierarchyOf maps the children of the root of a depth 1 rag_call_hierarchy
// answer in direction (incoming or outgoing) to their via markers.
func hierarchyOf(t *testing.T, v *env, symbol, direction string) map[string]string {
	t.Helper()
	var out struct {
		Incoming *Tree `json:"incoming"`
		Outgoing *Tree `json:"outgoing"`
	}
	r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": symbol, "direction": direction, "depth": 1})
	require.Equal(t, "ok", r.Status, r.Message)
	data(t, r, &out)
	root := out.Incoming
	if direction == "outgoing" {
		root = out.Outgoing
	}
	require.NotNil(t, root, r.Message)
	got := map[string]string{}
	for _, c := range append(root.Callers, root.Callees...) {
		got[c.QualifiedName] = c.Via
	}
	return got
}

// A call through a parameter typed with a workspace interface is also a
// usage of the method of every workspace type whose method set covers the
// interface's (names only), marked via; the interface's own method keeps its
// usages, and a type that lacks one of the interface's methods gets none.
func TestUsagesOfGoMethodThroughInterface(t *testing.T) {
	v := newEnv(t, false, nil)
	impl := "api/impl.go"
	v.addFiles(t, map[string]string{
		"go.mod":      goMod,
		"api/repo.go": "package api\n\ntype Repo interface {\n\tFind(id int) string\n\tOnlyIface()\n}\n",
		impl: "package api\n\ntype sqlRepo struct{}\n\nfunc (sqlRepo) Find(id int) string { return \"\" }\n\nfunc (*sqlRepo) OnlyIface() {}\n\n" +
			"type Unrelated struct{}\n\nfunc (Unrelated) Find(id int) string { return \"\" }\n",
		"api/use.go": "package api\n\nfunc UseParam(r Repo) { r.Find(1) }\n",
		"api/two.go": "package api\n\ntype Store interface{ Save() }\n\ntype memStore struct{}\n\nfunc (memStore) Save() {}\n\n" +
			"type diskStore struct{}\n\nfunc (*diskStore) Save() {}\n\nfunc Run(st Store) { st.Save() }\n",
	})
	const mod = "example.com/app/api"
	check := func() {
		t.Helper()
		want := map[string]string{mod + ".UseParam": mod + ".Repo"}
		assert.Equal(t, want, viaOf(usagesOf(t, v, "api.sqlRepo.Find")))
		assert.Equal(t, map[string]string{mod + ".UseParam": ""}, viaOf(usagesOf(t, v, "api.Repo.Find")))
		assert.Empty(t, usagesOf(t, v, "api.Unrelated.Find"), "Unrelated has no OnlyIface: it is no Repo")
		assert.Equal(t, want, hierarchyOf(t, v, "api.sqlRepo.Find", "incoming"))

		run := map[string]string{mod + ".Run": mod + ".Store"}
		for _, s := range []string{"api.memStore.Save", "api.diskStore.Save"} {
			r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": s})
			require.Equal(t, "ok", r.Status, r.Message)
			var out struct {
				Files     []FileUsages `json:"files"`
				Ambiguous int          `json:"ambiguous_by_name"`
			}
			data(t, r, &out)
			assert.Equal(t, run, viaOf(out.Files), s)
			assert.Zero(t, out.Ambiguous, r.Message)
			assert.Contains(t, r.Message, "1 are calls of the method it implements or overrides, marked via")
			assert.NotContains(t, r.Message, "confirmed", "a call through the interface may reach another type")
			assert.Equal(t, run, hierarchyOf(t, v, s, "incoming"), s)
		}
		assert.Equal(t, map[string]string{mod + ".Run": ""}, viaOf(usagesOf(t, v, "api.Store.Save")))
		assert.Equal(t, map[string]string{mod + ".Store.Save": ""}, hierarchyOf(t, v, "api.Run", "outgoing"))
	}
	check()

	// A files run of the implementation alone gives the same answer.
	w, err := v.e.Workspace(v.root)
	require.NoError(t, err)
	p := filepath.Join(v.root, impl)
	src, err := os.ReadFile(p)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p, append(src, '\n'), 0o644))
	require.NoError(t, os.Chtimes(p, time.Now(), time.Now().Add(time.Second)))
	w.IndexFiles([]string{p}, nil)
	require.Eventually(t, func() bool { s := w.Status(); return !s.Running && !s.Queued }, 10*time.Second, 20*time.Millisecond)
	check()
}

// A method promoted from an embedded struct counts in the embedding type's
// method set: SessionTask implements Task with the
// Name of BaseTask, so the interface's callers are usages of both methods.
func TestGoPromotedMethodImplementsInterface(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"go.mod": goMod,
		"agent/task.go": "package agent\n\ntype Task interface {\n\tName() string\n\tExecute()\n}\n\n" +
			"type BaseTask struct{}\n\nfunc (BaseTask) Name() string { return \"\" }\n\n" +
			"type SessionTask struct {\n\tBaseTask\n}\n\nfunc (*SessionTask) Execute() {}\n\n" +
			"func Run(t Task) {\n\t_ = t.Name()\n\tt.Execute()\n}\n",
	})
	want := map[string]string{"example.com/app/agent.Run": "example.com/app/agent.Task"}
	assert.Equal(t, want, viaOf(usagesOf(t, v, "agent.SessionTask.Execute")))
	assert.Equal(t, want, viaOf(usagesOf(t, v, "agent.BaseTask.Name")))
}

// S embeds Base and declares its own Find: a call through the interface
// reaches S.Find, never Base.Find. A call on S itself is confirmed, without via.
func TestGoOverrideHasNoInterfaceUsage(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"go.mod": goMod,
		"app/all.go": "package app\n\ntype Finder interface {\n\tFind()\n\tOther()\n}\n\n" +
			"type Base struct{}\n\nfunc (Base) Find() {}\n\ntype S struct{ Base }\n\nfunc (S) Find() {}\n\nfunc (S) Other() {}\n\n" +
			"func run(f Finder) { f.Find() }\n\nfunc mk() S { return S{} }\n\nfunc bare() {\n\tx := mk()\n\tx.Other()\n}\n",
	})
	assert.Empty(t, usagesOf(t, v, "app.Base.Find"), "S overrides Base.Find")
	assert.Equal(t, map[string]string{"example.com/app/app.run": "example.com/app/app.Finder"}, viaOf(usagesOf(t, v, "app.S.Find")))
	files := usagesOf(t, v, "app.S.Other")
	require.Len(t, files, 1)
	require.Len(t, files[0].Usages, 1)
	assert.Equal(t, "example.com/app/app.bare", files[0].Usages[0].Caller)
	assert.True(t, files[0].Usages[0].TypeChecked)
	assert.False(t, files[0].Usages[0].ByName)
	assert.Empty(t, files[0].Usages[0].Via)
}

// gotify's shape: the handler ApplicationAPI.CreateApplication calls
// a.DB.CreateApplication() through a field typed with the workspace
// interface ApplicationDatabase, and a test fake shares the name; the
// implementation lists the call via the interface instead of answering 0
// with unresolved relations.
func TestUsagesOfGoFieldThroughInterface(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"go.mod": goMod,
		"api/application.go": "package api\n\ntype ApplicationDatabase interface {\n\tCreateApplication(name string) error\n}\n\n" +
			"type ApplicationAPI struct {\n\tDB ApplicationDatabase\n}\n\nfunc (a *ApplicationAPI) CreateApplication() {\n\t_ = a.DB.CreateApplication(\"x\")\n}\n",
		"database/application.go": "package database\n\ntype GormDatabase struct{}\n\nfunc (d *GormDatabase) CreateApplication(name string) error { return nil }\n",
		"test/fake.go":            "package test\n\ntype failingDB struct{}\n\nfunc (failingDB) CreateApplication(name string) error { return nil }\n",
	})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "database.GormDatabase.CreateApplication"})
	require.Equal(t, "ok", r.Status, r.Message)
	var out struct {
		Files     []FileUsages `json:"files"`
		Ambiguous int          `json:"ambiguous_by_name"`
	}
	data(t, r, &out)
	assert.Equal(t, map[string]string{"example.com/app/api.ApplicationAPI.CreateApplication": "example.com/app/api.ApplicationDatabase"}, viaOf(out.Files), r.Message)
	assert.Zero(t, out.Ambiguous, r.Message)
}

// rag_list_package_exports lists a Go interface's methods on the interface
// row, with their signatures: as rows of their own they filled the 300 cap of
// a large package (wakapi services) and pushed classes and functions out.
// Without an interface row to hold them (kinds: ["method"]) they are rows.
func TestExportsListGoInterfaceMethodsOnTheInterface(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"go.mod":   goMod,
		"api/a.go": "package api\n\ntype Repo interface {\n\tSave()\n\tFind(id int) string\n}\n\ntype Sql struct{}\n\nfunc (Sql) Find(id int) string { return \"\" }\n",
	})
	exports := func(kinds ...string) (map[string][]Export, string) {
		var out struct {
			Exports map[string][]Export `json:"exports"`
		}
		r, _ := v.call(t, "rag_list_package_exports", map[string]any{"workspace_root": v.root, "package": "example.com/app/api", "kinds": kinds})
		require.Equal(t, "ok", r.Status, r.Message)
		data(t, r, &out)
		return out.Exports, r.Message
	}
	names := func(list []Export) (out []string) {
		for _, e := range list {
			out = append(out, e.QualifiedName)
		}
		return out
	}
	all, msg := exports()
	assert.Equal(t, []string{"example.com/app/api.Sql.Find"}, names(all["method"]))
	require.Len(t, all["interface"], 1)
	assert.Equal(t, []string{"Save()", "Find(id int) string"}, all["interface"][0].Methods, "in source order")
	assert.Contains(t, msg, "3 exported symbols")

	only, msg := exports("interface")
	require.Len(t, only["interface"], 1, msg)
	assert.Equal(t, []string{"Save()", "Find(id int) string"}, only["interface"][0].Methods)
	assert.Empty(t, only["method"], "kinds asked for interfaces only")
	assert.Contains(t, msg, "1 exported symbols")

	methods, _ := exports("method")
	assert.Equal(t, []string{"example.com/app/api.Repo.Find", "example.com/app/api.Repo.Save", "example.com/app/api.Sql.Find"}, names(methods["method"]))
}

// Go has no implements clause: rag_find_usages of an interface lists the
// types whose method set covers it, embedded interfaces and promoted methods
// included, and says how it knows.
func TestUsagesOfGoInterfaceListItsImplementers(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"go.mod": goMod,
		"api/repo.go": "package api\n\ntype Finder interface{ Find(id int) string }\n\n" +
			"type Repo interface {\n\tFinder\n\tSave()\n}\n\ntype Empty interface{}\n\nfunc Use(r Repo) { r.Save() }\n",
		"sql/sql.go": "package sql\n\ntype base struct{}\n\nfunc (base) Find(id int) string { return \"\" }\n\n" +
			"type Full struct{ base }\n\nfunc (*Full) Save() {}\n\ntype Half struct{}\n\nfunc (Half) Save() {}\n\ntype Other struct{}\n\nfunc (Other) Save() {}\n\nfunc (Other) Find(name string) string { return \"\" }\n\ntype Fn func()\n\nfunc (Fn) Save() {}\n\nfunc (Fn) Find(id int) string { return \"\" }\n",
	})
	impls := func(symbol string, limit int) (got []string, r Response) {
		t.Helper()
		r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": symbol, "limit": limit})
		require.Equal(t, "ok", r.Status, r.Message)
		var out struct {
			Files []FileUsages `json:"files"`
		}
		data(t, r, &out)
		for _, f := range out.Files {
			for _, u := range f.Usages {
				if u.Kind == "implements" {
					got = append(got, u.Caller)
					assert.Contains(t, u.Text, "type ")
				}
			}
		}
		return got, r
	}
	const sql = "example.com/app/sql."
	got, r := impls("api.Repo", 0)
	assert.Equal(t, []string{sql + "Full", sql + "Fn"}, got)
	assert.Contains(t, r.Message, "2 are the types that implement it")
	got, _ = impls("api.Finder", 0)
	assert.Equal(t, []string{sql + "base", sql + "Full", sql + "Fn"}, got)
	got, r = impls("api.Finder", 2)
	assert.Len(t, got, 2)
	assert.Contains(t, r.Message, "raise limit")
	got, _ = impls("api.Empty", 0)
	assert.Empty(t, got, "every type satisfies an empty interface: saying so helps nobody")

	v.addFiles(t, map[string]string{
		"ast/a.go": "package ast\n\ntype Expr interface{ exprNode() }\n\ntype Lit struct{}\n\nfunc (Lit) exprNode() {}\n\nfunc Walk(e Expr) { e.exprNode() }\n",
		"cql/b.go": "package cql\n\ntype Expr interface{ exprNode() }\n\ntype Col struct{}\n\nfunc (Col) exprNode() {}\n",
		"cyc/c.go": "package cyc\n\ntype I interface {\n\tM()\n\tN()\n}\n\ntype A struct {\n\t*B\n\t*C\n}\n\ntype B struct{ *A }\n\nfunc (*A) N() {}\n\ntype C struct{}\n\nfunc (C) M() {}\n",
		"api/coded.go": "package api\n\nimport \"io\"\n\ntype Coded interface {\n\terror\n\tCode() int\n}\n\ntype Both struct{}\n\nfunc (Both) Error() string { return \"\" }\n\nfunc (Both) Code() int { return 0 }\n\n" +
			"type OnlyCode struct{}\n\nfunc (OnlyCode) Code() int { return 0 }\n\ntype R = io.Reader\n\ntype Aliased interface {\n\tR\n\tID() string\n}\n",
		"net/n.go": "package net\n\nimport \"io\"\n\ntype Conn interface {\n\tio.Closer\n\tID() string\n}\n\ntype User struct{}\n\nfunc (User) ID() string { return \"\" }\n",
	})
	got, _ = impls("ast.Expr", 0)
	assert.Equal(t, []string{"example.com/app/ast.Lit"}, got, "an unexported method belongs to its package")
	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "cql.Col.exprNode"})
	assert.Equal(t, "ok", r.Status)
	assert.NotContains(t, r.Message, "via")
	got, _ = impls("cyc.I", 0)
	assert.ElementsMatch(t, []string{"example.com/app/cyc.A", "example.com/app/cyc.B"}, got, "types that embed each other")
	got, r = impls("net.Conn", 0)
	assert.Equal(t, []string{"example.com/app/net.User"}, got)
	assert.Contains(t, r.Message, "the methods of io.Closer, which it embeds, were not checked")
	got, r = impls("api.Coded", 0)
	assert.Equal(t, []string{"example.com/app/api.Both"}, got, "an embedded error asks for Error() string")
	assert.NotContains(t, r.Message, "not checked")
	got, r = impls("api.Aliased", 0)
	assert.Equal(t, []string{"example.com/app/net.User"}, got)
	assert.Contains(t, r.Message, "the methods of example.com/app/api.R, which it embeds, were not checked")
}

func TestGoShape(t *testing.T) {
	want := "func(Context, int, int, func(string) any, ...T) (*Task, error)"
	for _, sig := range []string{
		"Do(ctx context.Context, a, b int, f func(k string) interface{}, r ...T) (t *Task, err error)",
		"func (s *Srv) Do(context.Context, int, int, func(string) any, ...p.T) (*a2a.Task, error)",
		"func (s Srv) Do(\n\tctx context.Context, // why\n\ta int, b int,\n\tf func(string) any, r ...T,\n) (*Task, error)",
	} {
		assert.Equal(t, want, goShape(sig), sig)
	}
	assert.Equal(t, "func()", goShape("Close()"))
	assert.Equal(t, goShape("Write(p []byte, r rune)"), goShape("Write(p []uint8, r int32)"))
	for _, sig := range []string{"", "func (s *List[T]) Get() T", "not a method", "io.Closer"} {
		assert.Empty(t, goShape(sig), sig)
	}
}

// A search in one directory that finds nothing says where it looked, and a
// PHP static property is found by its $name.
func TestGrepNoteNamesTheDirectory(t *testing.T) {
	v := newEnv(t, true, nil)
	v.addFiles(t, map[string]string{"q/b.fk": "func Q\n  uses onlyHere\n  self::$bar\n"})
	r, _ := v.call(t, "rag_search", map[string]any{"workspace_root": v.root, "query": "onlyHere", "path_prefix": "pkg"})
	assert.Contains(t, r.Message, "under "+filepath.Join(v.root, "pkg"))
	r, _ = v.call(t, "rag_search", map[string]any{"workspace_root": v.root, "query": "Foo::$bar"})
	assert.Contains(t, r.Message, `finds "$bar" on 1 lines`)
}

// The cap on the exports listed does not cut the methods of an interface listed.
func TestExportsCapKeepsInterfaceMethods(t *testing.T) {
	v := newEnv(t, false, nil)
	var src strings.Builder
	src.WriteString("package api\n")
	for i := range 6 {
		fmt.Fprintf(&src, "\ntype Repo%d interface {\n", i)
		for c := 'A'; c <= 'H'; c++ {
			fmt.Fprintf(&src, "\t%c%c()\n", c, c+32)
		}
		src.WriteString("}\n")
	}
	for i := range 400 {
		fmt.Fprintf(&src, "\nfunc F%d() {}\n", i)
	}
	v.addFiles(t, map[string]string{"go.mod": goMod, "api/a.go": src.String()})
	var out struct {
		Exports   map[string][]Export `json:"exports"`
		Truncated bool                `json:"truncated"`
	}
	r, _ := v.call(t, "rag_list_package_exports", map[string]any{"workspace_root": v.root, "package": "example.com/app/api"})
	data(t, r, &out)
	assert.True(t, out.Truncated)
	assert.Contains(t, r.Message, "300 exported symbols")
	require.NotEmpty(t, out.Exports["interface"]) // which ones are kept follows their ids
	for _, e := range out.Exports["interface"] {
		assert.Len(t, e.Methods, 8, e.Name)
	}
}

// Over 999 callers through two sources: the message blames the size of the
// answer, not files deleted from disk.
func TestUsagesOverStoreCapMessage(t *testing.T) {
	v := newEnv(t, false, func(c *config.Config) { c.AutoIndex = false })
	var src strings.Builder
	src.WriteString("package api\n\ntype Store interface{ Save() }\n\ntype disk struct{}\n\nfunc (disk) Save() {}\n")
	for i := range 1100 {
		fmt.Fprintf(&src, "\nfunc d%d(d disk) { d.Save() }\n", i)
	}
	for i := range 11 {
		fmt.Fprintf(&src, "\nfunc s%d(s Store) { s.Save() }\n", i)
	}
	v.addFiles(t, map[string]string{"go.mod": goMod, "api/a.go": src.String()})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "api.disk.Save", "limit": 5000})
	require.Equal(t, "ok", r.Status, r.Message)
	assert.NotContains(t, r.Message, "deleted from disk")
	assert.Contains(t, r.Message, "only the first 1010 referencing symbols")
}
