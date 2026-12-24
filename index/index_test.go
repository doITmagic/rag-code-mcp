package index

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/doITmagic/rag-code-mcp/v2/embed"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lineAnalyzer is a self-contained stand-in for a language analyzer. Each
// "func NAME [-> TARGET]" line is a function in module <basename>; a TARGET
// with a dot is a qualified name, without one a bare name. "method O.NAME"
// is a method of owner O; "class C : base.QN" a class with bases. A line "panic"
// panics, a line "error" fails. "func NAME +N" spans N more lines.
type lineAnalyzer struct{ lang, ext string }

func (a lineAnalyzer) Language() string     { return a.lang }
func (a lineAnalyzer) Extensions() []string { return []string{a.ext} }
func (a lineAnalyzer) Analyze(f parser.File) ([]parser.Symbol, error) {
	module := strings.TrimSuffix(filepath.Base(f.Path), a.ext)
	if a.ext == ".md" {
		return parser.Finalize(f, []parser.Symbol{{Name: module, Kind: parser.KindChunk, Module: module, Content: string(f.Source)}}), nil
	}
	var syms []parser.Symbol
	for i, line := range strings.Split(string(f.Source), "\n") {
		switch {
		case line == "panic":
			panic("bad file")
		case line == "error":
			return nil, errors.New("bad file")
		case strings.HasPrefix(line, "class "): // class C : base.QN ~used.QN ...
			name, bases, _ := strings.Cut(strings.TrimPrefix(line, "class "), " : ")
			s := parser.Symbol{Name: name, Kind: parser.KindClass, Module: module, Content: line, StartLine: i + 1}
			for _, b := range strings.Fields(bases) {
				kind := parser.RelExtends
				if u, ok := strings.CutPrefix(b, "~"); ok { // ~base.QN: uses_type (a named field)
					b, kind = u, parser.RelUsesType
				}
				s.Relations = append(s.Relations, parser.Relation{Kind: kind, TargetName: b[strings.LastIndex(b, ".")+1:], TargetQualifiedName: b, Line: i + 1})
			}
			syms = append(syms, s)
		case strings.HasPrefix(line, "src "): // src path/file.ext: the page or doc imports a file
			ref := strings.TrimPrefix(line, "src ")
			syms = append(syms, parser.Symbol{Name: module, Kind: parser.KindTemplate, Module: module, Content: line, StartLine: i + 1, Relations: []parser.Relation{
				{Kind: parser.RelImports, TargetName: ref, TargetQualifiedName: strings.TrimSuffix(ref, filepath.Ext(ref)), Line: i + 1}}})
		case strings.HasPrefix(line, "method "): // method Owner.Name
			owner, name, _ := strings.Cut(strings.TrimPrefix(line, "method "), ".")
			syms = append(syms, parser.Symbol{Name: name, Owner: owner, Kind: parser.KindMethod, Module: module, Content: line, StartLine: i + 1})
		case strings.HasPrefix(line, "tpl "), strings.HasPrefix(line, "var "), strings.HasPrefix(line, "scene "):
			kind, name, _ := strings.Cut(line, " ")
			k := map[string]parser.Kind{"tpl": parser.KindTemplate, "var": parser.KindVariable, "scene": parser.KindScene}[kind]
			syms = append(syms, parser.Symbol{Name: name, Kind: k, Module: module, Content: line, StartLine: i + 1})
		case strings.HasPrefix(line, "func "):
			name, target, _ := strings.Cut(strings.TrimPrefix(line, "func "), " -> ")
			s := parser.Symbol{Name: name, Kind: parser.KindFunction, Module: module, Content: line, StartLine: i + 1}
			if n, more, ok := strings.Cut(name, " +"); ok {
				s.Name = n
				fmt.Sscan(more, &s.EndLine)
				s.EndLine += s.StartLine
			}
			if n, ok := strings.CutSuffix(s.Name, " as default"); ok { // a JS default export
				s.Name, s.QualifiedName = n, module+".default"
			}
			if n, ok := strings.CutSuffix(s.Name, " as global"); ok { // a JS browser global
				s.Name, s.Metadata = n, map[string]string{"global": "true"}
			}
			if target != "" {
				rel := parser.Relation{Kind: parser.RelCall, Line: i + 1}
				if strings.Contains(target, ".") {
					rel.TargetQualifiedName = target
					rel.TargetName = target[strings.LastIndex(target, ".")+1:]
				} else {
					rel.TargetName = target
				}
				s.Relations = []parser.Relation{rel}
			}
			syms = append(syms, s)
		}
	}
	return parser.Finalize(f, syms), nil
}

func TestMain(m *testing.M) {
	// The product resolves roots with EvalSymlinks; on macOS TMPDIR sits under
	// the /var -> /private/var symlink, so t.TempDir() must be resolved too.
	// On Windows it expands 8.3 short names (RUNNER~1) the same way.
	if d, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		for _, v := range []string{"TMPDIR", "TMP", "TEMP"} { // TMP, TEMP: Windows
			os.Setenv(v, d)
		}
	}
	// Backstop: a test that forgets RAGCODE_HOME must not write index files
	// into the real ~/.ragcode.
	home, err := os.MkdirTemp("", "ragcode-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("RAGCODE_HOME", home)
	parser.Register(lineAnalyzer{"go", ".go"})
	parser.Register(lineAnalyzer{"markdown", ".md"})
	parser.Register(lineAnalyzer{"docs", ".rst"})
	parser.Register(lineAnalyzer{"python", ".py"})
	parser.Register(lineAnalyzer{"php", ".php"})
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// hookEmbedder runs before on every Embed call, so a test can block or fail
// a chosen call.
type hookEmbedder struct {
	embed.Fake
	calls  atomic.Int32
	before func(ctx context.Context, call int32) error
}

func (h *hookEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := h.before(ctx, h.calls.Add(1)); err != nil {
		return nil, err
	}
	return h.Fake.Embed(ctx, texts)
}

type env struct {
	root  string
	store *store.Memory
	emb   *hookEmbedder
	opts  Options
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{root: t.TempDir(), store: store.NewMemory(), emb: &hookEmbedder{before: func(context.Context, int32) error { return nil }}}
	e.opts = Options{Root: e.root, Collection: "c", Store: e.store, Embedder: e.emb, Exclude: []string{"vendor"}}
	return e
}

var writeTick = time.Now().Truncate(time.Second)

func (e *env) write(t *testing.T, rel, content string) string {
	t.Helper()
	p := filepath.Join(e.root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	// Edits inside the same timestamp tick would be invisible to the diff.
	// Whole seconds: ecryptfs (and other filesystems) drop sub-second mtimes set by Chtimes.
	writeTick = writeTick.Add(time.Second)
	require.NoError(t, os.Chtimes(p, writeTick, writeTick))
	return p
}

func (e *env) run(t *testing.T, mod func(*Options)) (Status, error) {
	t.Helper()
	o := e.opts
	if mod != nil {
		mod(&o)
	}
	return Run(context.Background(), o)
}

func (e *env) count(t *testing.T, f store.Filter) int {
	t.Helper()
	hits, err := e.store.Scroll(context.Background(), "c", f, store.MaxScroll)
	require.NoError(t, err)
	return len(hits)
}

func (e *env) symbols(t *testing.T, path string) map[string]parser.Symbol {
	t.Helper()
	hits, err := e.store.Scroll(context.Background(), "c", store.Filter{FilePath: path}, store.MaxScroll)
	require.NoError(t, err)
	out := map[string]parser.Symbol{}
	for _, h := range hits {
		out[h.Symbol.Name] = h.Symbol
	}
	return out
}

// all is every stored symbol of path, including those sharing a name.
func (e *env) all(t *testing.T, path string) []parser.Symbol {
	t.Helper()
	hits, err := e.store.Scroll(context.Background(), "c", store.Filter{FilePath: path}, store.MaxScroll)
	require.NoError(t, err)
	out := make([]parser.Symbol, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Symbol)
	}
	return out
}

func funcs(n int, prefix string) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "func %s%d\n", prefix, i)
	}
	return b.String()
}

func TestRunFull(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func A1\nfunc A2\n")
	e.write(t, "docs/readme.md", "# hi")
	e.write(t, "vendor/v.go", "func V")
	e.write(t, ".env", "SECRET=1")
	e.write(t, "notes.txt", "no analyzer")

	var progress []Status
	st, err := e.run(t, func(o *Options) { o.Progress = func(s Status) { progress = append(progress, s) } })
	require.NoError(t, err)
	assert.Equal(t, "done", st.Phase)
	assert.Equal(t, 2, st.Total)
	assert.Equal(t, 2, st.Done)
	assert.Equal(t, 0, st.Failed)
	assert.False(t, st.EndedAt.IsZero())
	assert.Equal(t, 3, e.count(t, store.Filter{}))
	assert.NotEmpty(t, progress)

	state, err := LoadState(e.root)
	require.NoError(t, err)
	assert.Len(t, state.Files, 2)
	assert.Len(t, state.Files[a].IDs, 2)

	saved, ok := ReadStatus(e.root)
	require.True(t, ok)
	assert.Equal(t, "done", saved.Phase)
	assert.Equal(t, 2, saved.Done)

	// A second full run is a no-op.
	st, err = e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, st.Total)
	assert.Equal(t, 3, e.count(t, store.Filter{}))
}

func TestRunIncrementalEdit(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func A1\nfunc A2\n")
	b := e.write(t, "b.go", "func B1\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)

	e.write(t, "a.go", "func A1\nfunc A3\nfunc A4\n")
	for name, files := range map[string][]string{"full": nil, "files": {a}} {
		t.Run(name, func(t *testing.T) {
			st, err := e.run(t, func(o *Options) { o.Files = files })
			require.NoError(t, err)
			assert.Equal(t, 1, st.Total)
			assert.Equal(t, 1, st.Done)
			syms := e.symbols(t, a)
			assert.ElementsMatch(t, []string{"A1", "A3", "A4"}, keys(syms))
			assert.Len(t, e.symbols(t, b), 1)
			// Re-run with the same edit is a no-op: the state has the new mtime.
			st, err = e.run(t, func(o *Options) { o.Files = files })
			require.NoError(t, err)
			assert.Equal(t, 0, st.Total)
			e.write(t, "a.go", "func A1\nfunc A3\nfunc A4\n")
		})
	}
}

func TestRunDelete(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func A1\n")
	b := e.write(t, "b.go", "func B1\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	require.Equal(t, 2, e.count(t, store.Filter{}))

	t.Run("deleted option", func(t *testing.T) {
		require.NoError(t, os.Remove(b))
		st, err := e.run(t, func(o *Options) { o.Files = []string{}; o.Deleted = []string{b} })
		require.NoError(t, err)
		assert.Equal(t, 1, st.Deleted)
		assert.Equal(t, 0, st.Total)
		assert.Equal(t, 0, e.count(t, store.Filter{FilePath: b}))
		state, _ := LoadState(e.root)
		assert.NotContains(t, state.Files, b)
		assert.Contains(t, state.Files, a)
	})
	t.Run("full walk notices", func(t *testing.T) {
		require.NoError(t, os.Remove(a))
		st, err := e.run(t, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, st.Deleted)
		assert.Equal(t, 0, e.count(t, store.Filter{}))
		state, _ := LoadState(e.root)
		assert.Empty(t, state.Files)
	})
	t.Run("file listed but gone", func(t *testing.T) {
		c := e.write(t, "c.go", "func C1\n")
		_, err := e.run(t, func(o *Options) { o.Files = []string{c} })
		require.NoError(t, err)
		require.NoError(t, os.Remove(c))
		st, err := e.run(t, func(o *Options) { o.Files = []string{c} })
		require.NoError(t, err)
		assert.Equal(t, 1, st.Deleted)
		assert.Equal(t, 0, e.count(t, store.Filter{}))
	})
}

func TestRunEmbedFailureKeepsStateConsistent(t *testing.T) {
	e := newEnv(t)
	f1 := e.write(t, "f1.go", funcs(30, "A"))
	f2 := e.write(t, "f2.go", funcs(30, "B"))
	f3 := e.write(t, "f3.go", funcs(10, "C"))
	// 70 symbols: embed calls 1-4 cover the first 64 (one upsert), call 5
	// fails; the run does not retry (the embedder owns transport retries).
	e.emb.before = func(_ context.Context, call int32) error {
		if call >= 5 {
			return errors.New("ollama down")
		}
		return nil
	}
	st, err := e.run(t, nil)
	require.EqualError(t, err, "ollama down")
	assert.Equal(t, "failed", st.Phase)
	assert.Equal(t, "ollama down", st.Error)
	assert.Equal(t, int32(5), e.emb.calls.Load(), "no retry in the run")
	assert.Equal(t, 2, st.Done)

	state, err := LoadState(e.root)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{f1, f2}, keys(state.Files))
	for path, entry := range state.Files {
		assert.Equal(t, len(entry.IDs), e.count(t, store.Filter{FilePath: path}), path)
	}
	saved, ok := ReadStatus(e.root)
	require.True(t, ok)
	assert.Equal(t, "failed", saved.Phase)

	// The next run only redoes the file that did not make it.
	e.emb.before = func(context.Context, int32) error { return nil }
	st, err = e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, st.Total)
	assert.Equal(t, 10, e.count(t, store.Filter{FilePath: f3}))
	assert.Equal(t, 70, e.count(t, store.Filter{}))
}

func TestRunParseFailures(t *testing.T) {
	e := newEnv(t)
	e.write(t, "ok.go", "func A\n")
	e.write(t, "boom.go", "panic\n")
	e.write(t, "bad.go", "error\n")
	st, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, st.Total)
	assert.Equal(t, 1, st.Done)
	assert.Equal(t, 2, st.Failed)
	assert.Equal(t, 1, e.count(t, store.Filter{}))
}

func TestRunCancel(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	e.emb.before = func(ctx context.Context, _ int32) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, e.opts)
		done <- err
	}()
	time.AfterFunc(50*time.Millisecond, cancel)
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("run did not stop within 1 s of cancel")
	}
	state, _ := LoadState(e.root)
	assert.Empty(t, state.Files)
}

func TestRunHeadChanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newEnv(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", e.root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	git("init", "-q", "-b", "main")
	e.write(t, "a.go", "func A\n")
	git("add", ".")
	git("commit", "-qm", "one")

	e.emb.before = func(context.Context, int32) error {
		e.write(t, "b.go", "func B\n")
		git("add", ".")
		git("commit", "-qm", "two")
		return nil
	}
	st, err := e.run(t, nil)
	assert.ErrorIs(t, err, ErrHeadChanged)
	assert.Equal(t, "main", st.Branch)
}

func TestResolution(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", strings.Join([]string{
		"func Foo -> b.Bar",     // exact
		"func Baz -> Dup",       // ambiguous: b.Dup and c.Dup
		"func Qux -> Bar",       // unique by name
		"func Nope -> zzz.Nope", // unresolved
		"func Nope2 -> Nope3",   // unresolved
		"func Many -> b.Dup",    // exact even though the name is ambiguous
		"func Sfx -> pkg.Svc",   // unique by qualified suffix: src.pkg.Svc (exact only in python, gdscript)
	}, "\n"))
	b := e.write(t, "b.go", "func Bar\nfunc Dup\n")
	e.write(t, "c.go", "func Dup\n")
	svc := e.write(t, "src.pkg.go", "func Svc\n")

	check := func(t *testing.T) {
		t.Helper()
		bar := e.symbols(t, b)["Bar"]
		dup := e.symbols(t, b)["Dup"]
		syms := e.symbols(t, a)
		rel := func(name string) parser.Relation { return syms[name].Relations[0] }
		assert.Equal(t, parser.Relation{Kind: parser.RelCall, TargetName: "Bar", TargetQualifiedName: "b.Bar", TargetID: bar.ID, Resolution: parser.ResolutionExact, Line: 1}, rel("Foo"))
		assert.Equal(t, parser.ResolutionAmbiguous, rel("Baz").Resolution)
		assert.Empty(t, rel("Baz").TargetID)
		assert.Equal(t, parser.ResolutionUnique, rel("Qux").Resolution)
		assert.Equal(t, bar.ID, rel("Qux").TargetID)
		assert.Empty(t, rel("Nope").Resolution)
		assert.Empty(t, rel("Nope2").Resolution)
		assert.Equal(t, parser.ResolutionExact, rel("Many").Resolution)
		assert.Equal(t, dup.ID, rel("Many").TargetID)
		assert.Equal(t, parser.ResolutionUnique, rel("Sfx").Resolution)
		assert.Equal(t, e.symbols(t, svc)["Svc"].ID, rel("Sfx").TargetID)
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	t.Run("full run", check)

	// Only a.go is re-parsed: b and c come from the store.
	e.write(t, "a.go", strings.Join([]string{
		"func Foo -> b.Bar", "func Baz -> Dup", "func Qux -> Bar", "func Nope -> zzz.Nope", "func Nope2 -> Nope3", "func Many -> b.Dup", "func Sfx -> pkg.Svc",
	}, "\n")+"\n")
	st, err := e.run(t, func(o *Options) { o.Files = []string{a} })
	require.NoError(t, err)
	require.Equal(t, 1, st.Total)
	t.Run("incremental run", check)
}

// A call never binds to a template, scene node or doc chunk, and by name
// only to something callable; a scene node sharing a class's qualified name
// does not make the class ambiguous.
func TestResolutionTargetKinds(t *testing.T) {
	e := newEnv(t)
	src := strings.Join([]string{
		"func Caller -> default", // only a template is named default
		"func Mover -> size",     // only a variable is named size
		"func Ext -> g.Gp",       // g.Gp: a function and a scene node
		"func Reader -> g.cfg",   // exact: a variable may hold a function
	}, "\n") + "\n"
	a := e.write(t, "a.go", src)
	e.write(t, "t.go", "tpl default\nvar size\n")
	g := e.write(t, "g.go", "func Gp\nscene Gp\nvar cfg\n")
	check := func(t *testing.T) {
		t.Helper()
		syms := e.symbols(t, a)
		rel := func(name string) parser.Relation { return syms[name].Relations[0] }
		assert.Empty(t, rel("Caller").TargetID, "call bound to a template")
		assert.Empty(t, rel("Caller").Resolution)
		assert.Empty(t, rel("Mover").TargetID, "call bound by name to a variable")
		var fn, cfg string
		for _, s := range e.all(t, g) {
			switch {
			case s.Name == "Gp" && s.Kind == parser.KindFunction:
				fn = s.ID
			case s.Name == "cfg":
				cfg = s.ID
			}
		}
		assert.Equal(t, fn, rel("Ext").TargetID)
		assert.Equal(t, parser.ResolutionExact, rel("Ext").Resolution)
		assert.Equal(t, cfg, rel("Reader").TargetID)
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	t.Run("full run", check)
	e.write(t, "a.go", src+"\n")
	_, err = e.run(t, func(o *Options) { o.Files = []string{a} })
	require.NoError(t, err)
	t.Run("incremental run", check)
}

// $this->m() / self.m() naming a member the owner class does not define
// resolves through the owner's declared bases (parent class, trait) even
// when the bare name is ambiguous.
func TestResolutionThroughBases(t *testing.T) {
	e := newEnv(t)
	src := "class C : t.T\nfunc C.go -> a.C.search\n"
	a := e.write(t, "a.go", src)
	tf := e.write(t, "t.go", "func T.search\n")
	e.write(t, "u.go", "func U.search\n")
	check := func(t *testing.T) {
		t.Helper()
		r := e.symbols(t, a)["C.go"].Relations[0]
		assert.Equal(t, e.symbols(t, tf)["T.search"].ID, r.TargetID)
		assert.Equal(t, parser.ResolutionExact, r.Resolution)
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	t.Run("full run", check)
	e.write(t, "a.go", src+"\n")
	_, err = e.run(t, func(o *Options) { o.Files = []string{a} })
	require.NoError(t, err)
	t.Run("incremental run", check)
}

// A Go named field (uses_type) does not promote its methods: only the
// embedded type (extends) is a base.
func TestResolutionThroughBasesGoEmbeddingOnly(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "class C : t.T ~u.U\nfunc C.go -> a.C.now\n")
	tf := e.write(t, "t.go", "func T.now\n")
	e.write(t, "u.go", "func U.now\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	r := e.symbols(t, a)["C.go"].Relations[0]
	assert.Equal(t, e.symbols(t, tf)["T.now"].ID, r.TargetID)
	assert.Equal(t, parser.ResolutionExact, r.Resolution)
}

func TestSkip(t *testing.T) {
	root := t.TempDir()
	mk := func(name string, content []byte) string {
		p := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, content, 0o644))
		return p
	}
	big := mk("big.go", nil)
	require.NoError(t, os.Truncate(big, maxFileSize+1))
	large := func(name, head string) string { // over 256 KiB, in lines of 30 bytes
		return mk(name, []byte(head+strings.Repeat("// thirty bytes of a comment.\n", 10_000)))
	}
	cases := []struct {
		name   string
		path   string
		reason string
	}{
		{"source", mk("ok.go", []byte("func A")), ""},
		{"markdown", mk("README.md", []byte("# x")), ""},
		{"no analyzer", mk("notes.txt", []byte("x")), "no analyzer"},
		{"over 1 MiB", big, "over 1 MiB"},
		{"large source", large("structs.go", "package a\n"), ""},
		{"large, long line at the end", mk("App.go", []byte(strings.Repeat("// line\n", 40_000)+strings.Repeat("x", 9000))), ""},
		{"large, code that writes the generated mark", large("gen.go", "package a\nvar h = \"// Code generated by x. DO NOT EDIT.\"\n// do not edit files generated here\n"), ""},
		{"large document", large("CHANGELOG.rst", ""), "over 256 KiB"},
		{"large bundle", mk("index-J3W.go", []byte(strings.Repeat("var a=1;", 40_000))), "over 256 KiB and minified"},
		{"large bundle under a license", large("lib.go", "/*! license */\n"+strings.Repeat("a=1;", 600)+"\n"), "over 256 KiB and minified"},
		{"large generated Go", large("x.pb.go", "// Copyright\n\n// Code generated by protoc-gen-go. DO NOT EDIT.\n"), "over 256 KiB and generated"},
		{"large generated types", large("types.go", "/* eslint-disable */\n// GENERATED CODE - DO NOT MODIFY BY HAND\n"), "over 256 KiB and generated"},
		{"large thrift", large("g0.go", "/**\n * Autogenerated by Thrift Compiler (0.9.2)\n *\n * DO NOT EDIT UNLESS YOU ARE SURE THAT YOU KNOW WHAT YOU ARE DOING\n */\n"), "over 256 KiB and generated"},
		{"large openapi types", large("g1.go", "/**\n * This file was auto-generated by openapi-typescript.\n * Do not make direct changes to the file.\n */\n"), "over 256 KiB and generated"},
		{"large generated, plain block comment", large("g2.go", "/*\nCode generated by mock. DO NOT EDIT.\n*/\n"), "over 256 KiB and generated"},
		{"large autorest", large("g3.go", "// Copyright\n\n// Code generated by Microsoft (R) AutoRest Code Generator.\n"), "over 256 KiB and generated"},
		{"large, go generate in small letters", large("g4.go", "// generated by go run maketables.go; DO NOT EDIT\n"), "over 256 KiB and generated"},
		{"large, about generated files", large("g5.go", "// Generated files start with \"Code generated by gen. DO NOT EDIT.\"\n"), ""},
		{"large, names a generated file", large("g6.go", "// Types generated from the schema live in api.gen.ts, do not edit those; edit this file.\n"), ""},
		{"large, one generated table", large("g7.go", "# The table below was generated once; do not modify the order of the keys\n# Generated from the spec.\n"), ""},
		{"large, wrapped sentence", large("g8.go", "// Package a runs the\n// code generated by protoc.\n"), ""},
		{"large @generated", large("s.go", "/**\n * @generated SignedSource\n */\n"), "over 256 KiB and generated"},
		{"large binary", large("bin2.go", "abc\x00def"), "binary"},
		{"small generated", mk("small.pb.go", []byte("// Code generated by protoc-gen-go. DO NOT EDIT.\n")), ""},
		{"binary", mk("bin.go", []byte("abc\x00def")), "binary"},
		{"min.js", mk("app.min.js", []byte("x")), "minified"},
		{"min.css", mk("app.min.css", []byte("x")), "minified"},
		{"map", mk("app.js.map", []byte("x")), "minified"},
		{"package-lock", mk("package-lock.json", []byte("{}")), "lockfile"},
		{"go.sum", mk("go.sum", []byte("x")), "lockfile"},
		{"Cargo.lock", mk("Cargo.lock", []byte("x")), "lockfile"},
		{".env", mk(".env", []byte("x")), "secret"},
		{".env.local", mk(".env.local", []byte("x")), "secret"},
		{"pem", mk("cert.pem", []byte("x")), "secret"},
		{"key", mk("server.key", []byte("x")), "secret"},
		{"p12", mk("a.p12", []byte("x")), "secret"},
		{"id_rsa.pub", mk("id_rsa.pub", []byte("x")), "secret"},
		{"credentials.json", mk("credentials.json", []byte("{}")), "secret"},
		{"secrets.yaml", mk("secrets.yaml", []byte("x")), "secret"},
		{"Secrets.TOML", mk("Secrets.TOML", []byte("x")), "secret"},
		{".npmrc", mk(".npmrc", []byte("x")), "secret"},
		{".pypirc", mk(".pypirc", []byte("x")), "secret"},
		{".netrc", mk(".netrc", []byte("x")), "secret"},
		{"credentials.go is code", mk("credentials.go", []byte("func A")), ""},
		{"secrets.md is docs", mk("secrets.md", []byte("# x")), ""},
		{"directory", filepath.Join(root, "dir"), "not a regular file"},
	}
	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o755))
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info, err := os.Stat(c.path)
			require.NoError(t, err)
			assert.Equal(t, c.reason, Skip(c.path, info, readHead(c.path)))
			if c.reason != "binary" || info.Size() > largeFile { // a small file is not opened for its head
				assert.Equal(t, c.reason, Skip(c.path, info, nil))
			}
		})
	}
}

func TestWalk(t *testing.T) {
	e := newEnv(t)
	want := []string{
		e.write(t, "a.go", "func A"),
		e.write(t, "docs/guide.md", "# g"),
		e.write(t, "src/deep/x.go", "func X"),
	}
	e.write(t, "vendor/v.go", "func V")
	e.write(t, "src/vendor/w.go", "func W")
	e.write(t, ".git/config.md", "# hidden")
	e.write(t, "node_modules/n.go", "func N")
	e.write(t, "src/app.min.js", "x")
	e.write(t, "src/bin.go", "a\x00b")
	e.write(t, "src/notes.txt", "x")

	got, err := Walk(e.root, []string{"vendor", "node_modules"})
	require.NoError(t, err)
	assert.Equal(t, want, got)

	_, err = Walk(filepath.Join(e.root, "missing"), nil)
	assert.Error(t, err)
}

func TestEmbedText(t *testing.T) {
	const limit = 2000
	s := &parser.Symbol{Kind: parser.KindFunction, QualifiedName: "m.F", Signature: "func F()", Doc: "doc", Content: "body"}
	assert.Equal(t, "function m.F\nfunc F()\ndoc\nbody", embedText(s, limit))

	s.Content = strings.Repeat("é", 2000)
	got := embedText(s, limit)
	assert.LessOrEqual(t, len(got), limit)
	assert.True(t, utf8.ValidString(got))

	// Long Content is cut exactly as the full text would be: the 26-byte
	// header leaves 1974 bytes, 987 two-byte runes.
	assert.Equal(t, "function m.F\nfunc F()\ndoc\n"+strings.Repeat("é", 987), got)
	s.Content = strings.Repeat("x", 1<<20)
	assert.Equal(t, "function m.F\nfunc F()\ndoc\n"+strings.Repeat("x", 1974), embedText(s, limit))
	s.Content = strings.Repeat("é", 986) + "x" + strings.Repeat("é", 1000) // byte 1974 of Content is a continuation byte
	assert.Equal(t, "function m.F\nfunc F()\ndoc\n"+strings.Repeat("é", 986)+"x", embedText(s, limit))
	// A header alone over the limit is cut too.
	assert.Equal(t, "function m.F", embedText(s, 12))
}

// A symbol over the old 32 KiB cap stays whole at the default limit: only
// the model, through the embedder, cuts by tokens. Over the memory bound the
// text is cut on a rune boundary.
func TestEmbedTextDefaultBound(t *testing.T) {
	limit := embed.DefaultTokens * embedMaxBytesPerToken
	const head = "function m.F\nfunc F()\ndoc\n"
	s := &parser.Symbol{Kind: parser.KindFunction, QualifiedName: "m.F", Signature: "func F()", Doc: "doc"}

	s.Content = strings.Repeat("x", 40000-1) + "\n\treturn nil"
	got := embedText(s, limit)
	assert.Equal(t, head+s.Content, got)
	assert.True(t, strings.HasSuffix(got, "\n\treturn nil"))

	s.Content = strings.Repeat("x", limit)
	assert.Equal(t, head+strings.Repeat("x", limit-len(head)), embedText(s, limit))

	// Byte limit-len(head) of Content is the middle of an é.
	s.Content = strings.Repeat("x", limit-len(head)-1) + strings.Repeat("é", 10)
	got = embedText(s, limit)
	assert.Equal(t, head+strings.Repeat("x", limit-len(head)-1), got)
	assert.True(t, utf8.ValidString(got))
}

// The memory bound stays above the longest run one token can span (about 31
// bytes of spaces and tabs): a whitespace-heavy symbol of the model's whole
// context reaches the embedder uncut, so only the model decides where it ends.
func TestEmbedTextWhitespaceSymbolIsNotCutEarly(t *testing.T) {
	const head = "function m.F\nfunc F()\ndoc\n"
	s := &parser.Symbol{Kind: parser.KindFunction, QualifiedName: "m.F", Signature: "func F()", Doc: "doc"}
	s.Content = strings.Repeat(" \t", (embed.DefaultTokens*31-len(head))/2)
	assert.Equal(t, head+s.Content, embedText(s, embed.DefaultTokens*embedMaxBytesPerToken))
}

// A path named in Options.Deleted is purged from the store even when
// state.json never recorded it (interrupted run, lost state).
func TestRunDeletedPurgesUnrecordedFile(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func A1\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	stray := filepath.Join(e.root, "stray.go")
	require.NoError(t, e.store.Upsert(context.Background(), "c", []store.Item{{Vector: make([]float32, 8), Symbol: parser.Symbol{ID: "stray", Name: "S", FilePath: stray}}}))
	require.Equal(t, 1, e.count(t, store.Filter{FilePath: stray}))

	ts := &traceStore{Memory: e.store}
	st, err := e.run(t, func(o *Options) { o.Store = ts; o.Files = []string{}; o.Deleted = []string{stray} })
	require.NoError(t, err)
	assert.Equal(t, 1, st.Deleted)
	assert.Contains(t, ts.ops, "delete:stray.go")
	assert.Equal(t, 0, e.count(t, store.Filter{FilePath: stray}))
	assert.Equal(t, 1, e.count(t, store.Filter{FilePath: a}))
}

// An upsert batch is also cut by Content bytes: four 3 MiB single-symbol
// files never travel in one 12 MiB message.
func TestRunUpsertBatchByteBudget(t *testing.T) {
	defer func(old int64) { batchBytes = old }(batchBytes)
	batchBytes = 1 << 40 // one batch: only the upsert byte budget cuts
	e := newEnv(t)
	for i := range 50 {
		e.write(t, fmt.Sprintf("f%02d.md", i), strings.Repeat("x", 200<<10))
	}
	ts := &traceStore{Memory: e.store}
	st, err := e.run(t, func(o *Options) { o.Store = ts })
	require.NoError(t, err)
	assert.Equal(t, 50, st.Done)
	assert.Equal(t, 41, ts.maxUpsert, "41 x 200 KiB crosses the 8 MiB budget before the 64-point batch")
	assert.Equal(t, 50, e.count(t, store.Filter{}))
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A files-only run into a missing collection walks the whole tree, or the
// index stays partial forever.
func TestRunFreshCollectionIgnoresFiles(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func A\n")
	e.write(t, "b.go", "func B\n")
	st, err := e.run(t, func(o *Options) { o.Files = []string{a} })
	require.NoError(t, err)
	assert.Equal(t, 2, st.Total)
	assert.Equal(t, 2, e.count(t, store.Filter{}))
}

type cancelStore struct {
	*store.Memory
	cancel context.CancelFunc
}

func (c cancelStore) Upsert(context.Context, string, []store.Item) error {
	c.cancel()
	return errors.New("rpc error: code = Canceled desc = context canceled")
}

// A store error after shutdown is an interrupted run, so Resume restarts it.
func TestRunStoreErrorAfterCancelIsInterrupted(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	ctx, cancel := context.WithCancel(context.Background())
	o := e.opts
	o.Store = cancelStore{e.store, cancel}
	st, err := Run(ctx, o)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "interrupted", st.Phase)
}

// A run cancelled before it changed anything (the catch-up of a session
// that ends at once) keeps the previous done status; one cancelled after
// the store changed reports interrupted.
func TestRunCancelledKeepsDoneStatus(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	st, err := Run(ctx, e.opts)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "interrupted", st.Phase, "the caller still sees the cancel")
	disk, ok := ReadStatus(e.root)
	require.True(t, ok)
	assert.Equal(t, "done", disk.Phase)
	assert.Empty(t, disk.Error)

	e.write(t, "a.go", "func A2\n")
	ctx, cancel = context.WithCancel(context.Background())
	o := e.opts
	o.Store = cancelStore{e.store, cancel}
	_, err = Run(ctx, o)
	assert.ErrorIs(t, err, context.Canceled)
	disk, _ = ReadStatus(e.root)
	assert.Equal(t, "interrupted", disk.Phase)
}

// A run that finds nothing to do (the run queued behind a full one) keeps
// the persisted counters of the last run that changed the index.
func TestRunWithoutChangesKeepsLastCounters(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	e.write(t, "b.go", "func B\n")
	first, err := e.run(t, nil)
	require.NoError(t, err)
	require.Equal(t, 2, first.Done)
	st, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, st.Total, "the caller gets this run's own counters")
	disk, _ := ReadStatus(e.root)
	assert.Equal(t, 2, disk.Done, "the persisted status keeps the last real run")
	// Deleting a path that was never indexed (an editor's temp file) changes nothing either.
	_, err = e.run(t, func(o *Options) { o.Files, o.Deleted = []string{}, []string{filepath.Join(e.root, "notes.tmp")} })
	require.NoError(t, err)
	disk, _ = ReadStatus(e.root)
	assert.Equal(t, 2, disk.Done, "a purge of a never-indexed path keeps the last real run")

	e.write(t, "a.go", "func A2\n")
	_, err = e.run(t, nil)
	require.NoError(t, err)
	disk, _ = ReadStatus(e.root)
	assert.Equal(t, 1, disk.Done, "a run that changed something persists its own counters")
}

func TestRunFilesSkipsSymlink(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	secret := filepath.Join(t.TempDir(), "secret.md")
	require.NoError(t, os.WriteFile(secret, []byte("token"), 0o644))
	link := filepath.Join(e.root, "notes.md")
	require.NoError(t, os.Symlink(secret, link))
	st, err := e.run(t, func(o *Options) { o.Files = []string{link} })
	require.NoError(t, err)
	assert.Equal(t, 0, st.Total)
	assert.Equal(t, 0, e.count(t, store.Filter{FilePath: link}))
}

// An unreadable directory is skipped with a WARN: its files leave the index
// and nothing else would say why.
func TestWalkWarnsUnreadableDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ignores directory permission bits: a 000 directory stays listable")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a 000 directory")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "locked")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644))
	require.NoError(t, os.Chmod(dir, 0o000))
	defer os.Chmod(dir, 0o755)
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	files, err := Walk(root, nil)
	require.NoError(t, err)
	assert.Empty(t, files)
	assert.Contains(t, buf.String(), "level=WARN")
	assert.Contains(t, buf.String(), "unreadable directory skipped")
}

func TestWalkPrunesLinkedWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newEnv(t)
	a := e.write(t, "a.go", "func A\n")
	git := func(args ...string) {
		out, err := exec.Command("git", append([]string{"-C", e.root, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	git("init", "-q")
	git("add", "a.go")
	git("commit", "-qm", "init")
	git("worktree", "add", "-q", "wt/feature")
	require.True(t, IsLinkedWorktree(filepath.Join(e.root, "wt", "feature")))
	assert.False(t, IsLinkedWorktree(e.root))
	files, err := Walk(e.root, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{a}, files)
}

// Files git ignores are left out, by any .gitignore in the tree, also when
// the watcher names one explicitly; a tracked file stays even if a pattern
// matches it.
func TestWalkSkipsGitIgnored(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newEnv(t)
	a := e.write(t, "a.go", "package a\nfunc A() {}\n")
	e.write(t, ".gitignore", "lucrari/\n*.gen.go\n")
	e.write(t, "sub/.gitignore", "c.go\n")
	b := e.write(t, "lucrari/b.go", "package b\nfunc B() {}\n")
	e.write(t, "sub/c.go", "package c\nfunc C() {}\n")
	g := e.write(t, "kept.gen.go", "package a\nfunc G() {}\n")
	git := func(args ...string) {
		out, err := exec.Command("git", append([]string{"-C", e.root}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	git("init", "-q")
	git("add", "-f", "kept.gen.go")
	// A nested repository follows its own rules, not its parent's (*.gen.go
	// is kept in it, y.go is not); one inside a directory the parent ignores
	// (old/, with the repository two levels down) is left out whole.
	e.write(t, ".gitignore", "lucrari/\n*.gen.go\n/old/\n")
	x := e.write(t, "legacy/x.go", "package x\nfunc X() {}\n")
	xg := e.write(t, "legacy/x.gen.go", "package x\nfunc XG() {}\n")
	e.write(t, "legacy/.gitignore", "y.go\n")
	e.write(t, "legacy/y.go", "package x\nfunc Y() {}\n")
	git("-C", "legacy", "init", "-q")
	e.write(t, "old/app/z.go", "package z\nfunc Z() {}\n")
	e.write(t, "old/app/deep/w.go", "package w\nfunc W() {}\n")
	git("-C", "old/app", "init", "-q")
	git("-C", "old/app/deep", "init", "-q")
	files, err := Walk(e.root, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{a, g, xg, x}, files)

	_, err = e.run(t, func(o *Options) { o.Files = []string{b} })
	require.NoError(t, err)
	assert.Zero(t, e.count(t, store.Filter{FilePath: b}))
}

func TestRunRecreate(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	stray := parser.Symbol{ID: "stray", Name: "Stray", FilePath: "gone.go"}
	require.NoError(t, e.store.Upsert(context.Background(), "c", []store.Item{{Vector: make([]float32, 8), Symbol: stray}}))
	st, err := e.run(t, func(o *Options) { o.Recreate = true })
	require.NoError(t, err)
	assert.Equal(t, 1, st.Total, "everything is re-embedded")
	assert.Equal(t, 1, e.count(t, store.Filter{}), "the old collection was dropped")
	assert.True(t, st.Recreated)
}

// dropStore checks, at the moment the collection is dropped, what a kill -9
// right then would leave on disk.
type dropStore struct {
	*store.Memory
	root  string
	files int
}

func (d *dropStore) DeleteCollection(ctx context.Context, name string) error {
	st, _ := LoadState(d.root)
	d.files = len(st.Files)
	return d.Memory.DeleteCollection(ctx, name)
}

// A crash between dropping the collection and saving the new state must not
// leave a state.json listing files the store no longer has: incremental runs
// would then see them as unchanged and never re-embed them.
func TestRunRecreateSavesEmptyStateBeforeDrop(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	ds := &dropStore{Memory: e.store, root: e.root, files: -1}
	_, err = e.run(t, func(o *Options) { o.Recreate = true; o.Store = ds })
	require.NoError(t, err)
	assert.Equal(t, 0, ds.files, "state.json on disk when the collection is dropped")
}

// failStore fails every Upsert that holds a point of file.
type failStore struct {
	*store.Memory
	file string
}

func (f *failStore) Upsert(ctx context.Context, collection string, items []store.Item) error {
	for _, it := range items {
		if it.Symbol.FilePath == f.file {
			return errors.New("disk full")
		}
	}
	return f.Memory.Upsert(ctx, collection, items)
}

// An unchanged caller re-resolved because its callee moved must not be
// forgotten when the run fails after the callee's file was stored: the retry
// still repairs the caller's edge.
func TestRunFailureKeepsStaleCallerQueued(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func Caller -> b.Target\n")
	b := e.write(t, "b.go", "func Target\n"+funcs(63, "P")) // 64 symbols fill one upsert
	_, err := e.run(t, nil)
	require.NoError(t, err)

	e.write(t, "b.go", "\nfunc Target\n"+funcs(63, "P")) // Target moves a line down: new ID
	_, err = e.run(t, func(o *Options) { o.Store = &failStore{e.store, a} })
	require.EqualError(t, err, "disk full")
	target := e.symbols(t, b)["Target"]
	require.Equal(t, 2, target.StartLine, "b.go was stored before the failure")

	_, err = e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, target.ID, e.symbols(t, a)["Caller"].Relations[0].TargetID)
}

// A crash after a recreate saved its empty state but before the drop leaves
// points that no state lists: the next run must not keep the ones of files
// that are gone (deleted or newly ignored) searchable.
func TestRunCrashBeforeDropForgetsGoneFiles(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	b := e.write(t, "b.go", "func B\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	require.NoError(t, os.Remove(b))
	// What the crash leaves: the empty state, the old collection, a status not done.
	st := newState(e.root)
	st.Model, st.Format = e.emb.Model(), Format
	require.NoError(t, st.Save())
	(&run{root: e.root, status: Status{Root: e.root, Phase: "embedding"}}).writeStatus()

	_, err = e.run(t, nil)
	require.NoError(t, err)
	assert.Zero(t, e.count(t, store.Filter{FilePath: b}), "points of the deleted file")
	assert.Equal(t, 1, e.count(t, store.Filter{}))
}

// A collection emptied behind the state's back (an automatic recreate on a
// new dimension that failed half way, a crash after it, a manual delete) is
// re-embedded instead of being reported done while empty.
func TestRunEmptyCollectionWithStaleState(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	e.write(t, "b.go", "func B\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, e.store.DeleteCollection(ctx, "c"))
	_, err = e.store.EnsureCollection(ctx, "c", 8)
	require.NoError(t, err)
	st, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, st.Total, "every file re-embedded")
	assert.Equal(t, 2, e.count(t, store.Filter{}))
}

type namedEmbedder struct {
	embed.Embedder
	name string
}

func (n namedEmbedder) Model() string { return n.name }

// A different model with the same dimension would mix incompatible vectors in
// one collection: the run becomes a recreate.
func TestRunModelChangeRecreates(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	e.write(t, "b.go", "func B\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	st, err := e.run(t, func(o *Options) { o.Embedder = namedEmbedder{o.Embedder, "other-model"} })
	require.NoError(t, err)
	assert.Equal(t, 2, st.Total, "re-embedded with the new model")
	again, err := e.run(t, func(o *Options) { o.Embedder = namedEmbedder{o.Embedder, "other-model"} })
	require.NoError(t, err)
	assert.Equal(t, 0, again.Total, "same model: nothing to do")
}

// A model the embedder cannot serve (a typo, not pulled) fails the run
// before anything is dropped: the index and state of the old model stay.
type deadEmbedder struct{ namedEmbedder }

func (deadEmbedder) Dimension(context.Context) (int, error) { return 0, embed.ErrUnavailable }

func TestRunModelChangeUnavailableKeepsIndex(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	before, err := LoadState(e.root)
	require.NoError(t, err)
	_, err = e.run(t, func(o *Options) { o.Embedder = deadEmbedder{namedEmbedder{o.Embedder, "nosuchmodel"}} })
	require.ErrorIs(t, err, embed.ErrUnavailable)
	after, err := LoadState(e.root)
	require.NoError(t, err)
	assert.Equal(t, before.Model, after.Model)
	assert.Equal(t, before.Files, after.Files)
	hits, err := e.store.Scroll(context.Background(), "c", store.Filter{}, 10)
	require.NoError(t, err)
	assert.Len(t, hits, 1, "points of the old model kept")
}

// A run that fails before it changes the index (a model the embedder cannot
// serve, at catch-up) records its error over the last real counters, and the next run with
// nothing to do keeps them instead of showing 0/0.
func TestRunFailedUnchangedKeepsCounters(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	_, err = e.run(t, func(o *Options) { o.Embedder = deadEmbedder{namedEmbedder{o.Embedder, "nosuchmodel"}} })
	require.Error(t, err)
	disk, ok := ReadStatus(e.root)
	require.True(t, ok)
	assert.Equal(t, "failed", disk.Phase)
	assert.NotEmpty(t, disk.Error)
	assert.Equal(t, 1, disk.Done)
	_, err = e.run(t, nil)
	require.NoError(t, err)
	disk, _ = ReadStatus(e.root)
	assert.Equal(t, "done", disk.Phase)
	assert.Empty(t, disk.Error)
	assert.Equal(t, 1, disk.Done)
	assert.Equal(t, 1, disk.Total)
}

// A state written by an older parser format re-indexes everything once, so a
// parser fix reaches files that did not change.
func TestRunFormatChangeRecreates(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	e.write(t, "b.go", "func B\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	st, err := LoadState(e.root)
	require.NoError(t, err)
	st.Format = Format - 1
	require.NoError(t, st.Save())
	again, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, again.Total, "re-indexed with the new format")
	last, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, last.Total, "same format: nothing to do")
}

// A symbol is embedded whole up to the memory bound of the run (64 bytes a
// token; the model decides below it), and a run with another limit
// re-embeds every file: one collection holds vectors of one limit.
func TestRunEmbedTokens(t *testing.T) {
	e := newEnv(t)
	em := &recEmbedder{}
	e.opts.Embedder = em
	long := "func A " + strings.Repeat("x", 40000) + "\n"
	e.write(t, "a.go", long)
	e.write(t, "b.go", "func B\n")
	longest := func() int {
		n := 0
		for _, s := range em.texts {
			n = max(n, len(s))
		}
		em.texts = nil
		return n
	}

	first, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, first.Total)
	whole := longest()
	assert.Greater(t, whole, len(long), "at the default limit the symbol goes whole, past the old 32 KiB cap")
	assert.Less(t, whole, embed.DefaultTokens*embedMaxBytesPerToken)
	st, err := LoadState(e.root)
	require.NoError(t, err)
	assert.Equal(t, embed.DefaultTokens, st.EmbedTokens)

	same, err := e.run(t, func(o *Options) { o.EmbedTokens = embed.DefaultTokens })
	require.NoError(t, err)
	assert.Equal(t, 0, same.Total, "the default spelled out: nothing to do")

	// Asked for by a files run: still everything, or the collection would mix limits.
	lower, err := e.run(t, func(o *Options) { o.EmbedTokens = 500; o.Files = []string{filepath.Join(e.root, "b.go")} })
	require.NoError(t, err)
	assert.True(t, lower.Recreated)
	assert.Equal(t, 2, lower.Total, "re-embedded with the new limit")
	assert.Equal(t, 500*embedMaxBytesPerToken, longest(), "the bound of the lower limit")
	st, err = LoadState(e.root)
	require.NoError(t, err)
	assert.Equal(t, 500, st.EmbedTokens)

	last, err := e.run(t, func(o *Options) { o.EmbedTokens = 500 })
	require.NoError(t, err)
	assert.Equal(t, 0, last.Total, "same limit: nothing to do")

	// A state written before the limit was recorded.
	st.EmbedTokens = 0
	require.NoError(t, st.Save())
	old, err := e.run(t, func(o *Options) { o.EmbedTokens = 500 })
	require.NoError(t, err)
	assert.Equal(t, 2, old.Total)
}

// The index files live under the global home, so a project gets nothing in
// its tree from a run.
func TestRunKeepsStateOutOfRoot(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(Dir(e.root), "state.json"))
	assert.FileExists(t, filepath.Join(Dir(e.root), "index_status.json"))
	assert.NoDirExists(t, filepath.Join(e.root, ".ragcode"))
	st, ok := ReadStatus(e.root)
	require.True(t, ok)
	assert.Equal(t, "done", st.Phase)
}

// A branch switch moves symbols in more files than one store lookup per
// file or per id could cover: an unchanged caller must still be re-resolved
// to the new target ids, none may dangle.
func TestRunManyMovedTargetsKeepCallersResolved(t *testing.T) {
	e := newEnv(t)
	n := 600
	for i := 0; i < n; i++ { // three callers per target: a batch of ids hits more than MaxScroll points
		e.write(t, fmt.Sprintf("t%d.go", i), fmt.Sprintf("func T%d\n", i))
		e.write(t, fmt.Sprintf("c%d.go", i), fmt.Sprintf("func A%d -> t%d.T%d\nfunc B%d -> t%d.T%d\nfunc C%d -> t%d.T%d\n", i, i, i, i, i, i, i, i, i))
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)

	for i := 0; i < n; i++ { // every target moves one line down: new ids
		e.write(t, fmt.Sprintf("t%d.go", i), fmt.Sprintf("\nfunc T%d\n", i))
	}
	_, err = e.run(t, nil)
	require.NoError(t, err)

	dangling := 0
	for i := 0; i < n; i++ {
		for _, s := range e.symbols(t, filepath.Join(e.root, fmt.Sprintf("c%d.go", i))) {
			for _, rel := range s.Relations {
				if e.count(t, store.Filter{IDs: []string{rel.TargetID}}) != 1 {
					dangling++
				}
			}
		}
	}
	assert.Zero(t, dangling, "callers left with stale target ids")
}

// One symbol with more referrers than a lookup returns: all of them follow it
// when it moves, not only the first store.MaxScroll.
func TestRunMovedTargetWithManyReferrers(t *testing.T) {
	e := newEnv(t)
	target := e.write(t, "t.go", "func T\n")
	const n = store.MaxScroll + 200 // one caller per file: a file is re-resolved whole when any of its callers is found
	for i := range n {
		e.write(t, fmt.Sprintf("c%d.go", i), fmt.Sprintf("func C%d -> t.T\n", i))
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	e.write(t, "t.go", "\nfunc T\n")
	_, err = e.run(t, func(o *Options) { o.Files = []string{target} })
	require.NoError(t, err)
	id := e.symbols(t, target)["T"].ID
	stale := 0
	for i := range n {
		for _, s := range e.all(t, filepath.Join(e.root, fmt.Sprintf("c%d.go", i))) {
			if len(s.Relations) != 1 || s.Relations[0].TargetID != id {
				stale++
			}
		}
	}
	assert.Zero(t, stale, "callers left with a stale target id")
}

// textEmbedder records the texts it is asked to embed.
type textEmbedder struct {
	embed.Fake
	texts []string
}

func (e *textEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.texts = append(e.texts, texts...)
	return e.Fake.Embed(ctx, texts)
}

// Only the symbols whose text changed are embedded again; the others, also
// those moved to other lines or re-resolved because a target moved, keep the
// vector they had.
func TestRunEmbedsOnlyChangedTexts(t *testing.T) {
	e := newEnv(t)
	emb := &textEmbedder{}
	e.opts.Embedder = emb
	a := e.write(t, "a.go", "func A1\nfunc A2\nfunc A3\n")
	c := e.write(t, "c.go", "func C -> a.A3\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	require.Len(t, emb.texts, 4)
	vectors := func() map[string][]float32 {
		out := map[string][]float32{}
		for _, f := range []string{a, c} {
			items, err := e.store.ByFile(context.Background(), "c", f)
			require.NoError(t, err)
			for _, it := range items {
				out[it.Symbol.Name] = it.Vector
			}
		}
		return out
	}
	before := vectors()

	emb.texts = nil
	e.write(t, "a.go", "func A1\nfunc New\nfunc A2\nfunc A3\n") // A2 and A3 move, C follows A3
	_, err = e.run(t, nil)
	require.NoError(t, err)
	require.Len(t, emb.texts, 1)
	assert.Contains(t, emb.texts[0], "New")
	after := vectors()
	for name, v := range before {
		assert.Equal(t, v, after[name], name)
	}
	assert.Equal(t, e.symbols(t, a)["A3"].ID, e.symbols(t, c)["C"].Relations[0].TargetID)

	emb.texts = nil
	_, err = e.run(t, func(o *Options) { o.Recreate = true })
	require.NoError(t, err)
	assert.Len(t, emb.texts, 5, "a recreate embeds everything")
}

// A files-only run whose stale referrer was deleted from disk meanwhile (a
// branch switch the run has not reconciled yet) purges it: not a parse failure.
func TestRunPurgesVanishedReferrer(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func A -> b.B\n")
	b := e.write(t, "b.go", "func B\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)

	require.NoError(t, os.Remove(a))
	e.write(t, "b.go", "\nfunc B\n")
	st, err := e.run(t, func(o *Options) { o.Files = []string{b} })
	require.NoError(t, err)
	assert.Zero(t, st.Failed)
	assert.Equal(t, 1, st.Deleted)
	assert.Zero(t, e.count(t, store.Filter{FilePath: a}))
	state, err := LoadState(e.root)
	require.NoError(t, err)
	assert.NotContains(t, state.Files, a)
}

// A checkout rewrites files while a run indexes them: a target changed or
// removed between the name pass and its own batch must not leave a caller,
// resolved against the first parse, pointing at an id that was never stored,
// past the next run.
func TestRunTargetChangedBetweenPasses(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, e *env, b string){
		"moved":   func(t *testing.T, e *env, b string) { e.write(t, "b.go", "\nfunc B\n") },
		"removed": func(t *testing.T, e *env, b string) { require.NoError(t, os.Remove(b)) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func(old int64) { batchBytes = old }(batchBytes)
			batchBytes = 1 // one file per batch, in path order: a.go before b.go
			e := newEnv(t)
			a := e.write(t, "a.go", "func A -> B\n")
			b := e.write(t, "b.go", "func B\n")
			e.emb.before = func(_ context.Context, call int32) error {
				if call == 1 { // embedding a.go: b.go is not parsed for storage yet
					change(t, e, b)
				}
				return nil
			}
			_, err := e.run(t, nil)
			require.NoError(t, err)
			e.emb.before = func(context.Context, int32) error { return nil }
			_, err = e.run(t, nil)
			require.NoError(t, err)

			for _, rel := range e.symbols(t, a)["A"].Relations {
				if rel.TargetID != "" {
					assert.Equal(t, 1, e.count(t, store.Filter{IDs: []string{rel.TargetID}}), "dangling target id")
				}
			}
		})
	}
}

// A files run after a branch switch lists paths the full run already purged,
// or that never were indexed: they are not counted as deleted.
func TestDeletedCountsOnlyIndexedFiles(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func A1\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	st, err := e.run(t, func(o *Options) {
		o.Files = []string{}
		o.Deleted = []string{filepath.Join(e.root, "never.go"), filepath.Join(e.root, "gone.go")}
	})
	require.NoError(t, err)
	assert.Equal(t, 0, st.Deleted)
	require.NoError(t, os.Remove(a))
	st, err = e.run(t, func(o *Options) { o.Files = []string{}; o.Deleted = []string{a} })
	require.NoError(t, err)
	assert.Equal(t, 1, st.Deleted)
}

// A submodule whose directory lost its .git (a copy of a working tree, an
// interrupted clone) makes git stop at its first file: the ignored files
// after it stay ignored.
func TestGitIgnoredPastABrokenSubmodule(t *testing.T) {
	e := newEnv(t)
	git := gitIn(t, e.root)
	git("init", "-q")
	e.write(t, ".gitignore", "*.gen.go\n")
	a := e.write(t, "a.gen.go", "func A\n")
	var subs []string
	for _, name := range []string{"m1", "m2"} {
		s := e.write(t, name+"/s.go", "func S\n")
		subs = append(subs, s)
		in := gitIn(t, filepath.Dir(s))
		in("init", "-q")
		in("add", ".")
		in("commit", "-qm", "x")
		git("add", name)
	}
	z := e.write(t, "z.gen.go", "func Z\n")
	for _, s := range subs {
		require.NoError(t, os.RemoveAll(filepath.Join(filepath.Dir(s), ".git")))
	}
	ign := GitIgnored(e.root, []string{a, subs[0], subs[1], z})
	assert.Equal(t, map[string]bool{a: true, z: true}, ign)
}

func gitIn(t *testing.T, root string) func(args ...string) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	return func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
}

// A files run never indexes a file inside a linked worktree: the watcher
// queues a new worktree's files before git writes its .git.
func TestRunFilesSkipsLinkedWorktree(t *testing.T) {
	e := newEnv(t)
	git := gitIn(t, e.root)
	e.write(t, "a.go", "func A\n")
	git("init", "-q")
	git("add", "a.go")
	git("commit", "-qm", "init")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	git("worktree", "add", "-q", "wt/feature")
	in := filepath.Join(e.root, "wt", "feature", "a.go")
	st, err := e.run(t, func(o *Options) { o.Files = []string{in} })
	require.NoError(t, err)
	assert.Equal(t, 0, st.Total)
	assert.Equal(t, 0, e.count(t, store.Filter{FilePath: in}))
}

// A run with nothing to do after a branch switch that changed no file keeps
// the last counters but records the branch it ran on.
func TestRunWithoutChangesRecordsBranch(t *testing.T) {
	e := newEnv(t)
	git := gitIn(t, e.root)
	git("init", "-q", "-b", "main")
	e.write(t, "a.go", "func A\n")
	git("add", ".")
	git("commit", "-qm", "one")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	git("checkout", "-qb", "samecontent")
	_, err = e.run(t, nil)
	require.NoError(t, err)
	disk, _ := ReadStatus(e.root)
	assert.Equal(t, "samecontent", disk.Branch)
	assert.Equal(t, 1, disk.Done, "the counters stay those of the last real run")
}

// A run stopped by ErrHeadChanged changed the index: a following run with
// nothing to do keeps its counters, as done, instead of writing zeros.
func TestRunAfterHeadChangedKeepsCounters(t *testing.T) {
	e := newEnv(t)
	git := gitIn(t, e.root)
	git("init", "-q", "-b", "main")
	e.write(t, "a.go", "func A\n")
	git("add", ".")
	git("commit", "-qm", "one")
	e.emb.before = func(context.Context, int32) error {
		git("commit", "-q", "--allow-empty", "-m", "two")
		return nil
	}
	_, err := e.run(t, nil)
	require.ErrorIs(t, err, ErrHeadChanged)
	e.emb.before = func(context.Context, int32) error { return nil }
	st, err := e.run(t, nil)
	require.NoError(t, err)
	require.Equal(t, 0, st.Total, "nothing left to do")
	disk, _ := ReadStatus(e.root)
	assert.Equal(t, "done", disk.Phase)
	assert.Empty(t, disk.Error)
	assert.Equal(t, 1, disk.Done)
	assert.Equal(t, 1, disk.Total)
}

// A file git deletes between the scan and the parse is purged as deleted,
// not counted or logged as a parse failure.
func TestRunFileVanishedDuringRun(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	b := e.write(t, "b.go", "func B\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	e.write(t, "b.go", "func B2\n")
	var logs bytes.Buffer
	st, err := e.run(t, func(o *Options) {
		o.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		o.Progress = func(s Status) {
			if s.Phase == "parsing" {
				_ = os.Remove(b) // after the scan listed it as changed
			}
		}
	})
	require.NoError(t, err)
	assert.Equal(t, 0, st.Failed)
	assert.Equal(t, 1, st.Deleted)
	assert.Equal(t, 0, st.Total)
	assert.Empty(t, logs.String())
	assert.Equal(t, 0, e.count(t, store.Filter{FilePath: b}))
	state, _ := LoadState(e.root)
	assert.NotContains(t, state.Files, b)
}

// A RAGCODE_HOME inside the root is pruned by Walk and refused for an
// explicit file: indexing it would index RagCode's own state files.
func TestWalkSkipsOwnHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RAGCODE_HOME", filepath.Join(root, "rch"))
	for _, f := range []string{"a.go", "rch/index/x/s.go"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, f), []byte("package a\n"), 0o644))
	}
	files, err := Walk(root, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(root, "a.go")}, files)
	f := filepath.Join(root, "rch/index/x/s.go")
	info, err := os.Lstat(f)
	require.NoError(t, err)
	assert.True(t, skipExplicit(root, nil, map[string]bool{}, f, info))
}

// A full walk over more indexable files than MaxFiles fails before anything is
// parsed; at the limit, and for a files run, the run goes on.
func TestRunMaxFiles(t *testing.T) {
	e := newEnv(t)
	a := e.write(t, "a.go", "func A\n")
	e.write(t, "b.go", "func B\n")
	e.write(t, "notes.txt", "no analyzer: not counted")

	st, err := e.run(t, func(o *Options) { o.MaxFiles = 1 })
	require.ErrorIs(t, err, ErrTooManyFiles)
	assert.Contains(t, err.Error(), "2 indexable files")
	assert.Contains(t, err.Error(), "max_files (1)")
	assert.Equal(t, "failed", st.Phase)
	exists, err := e.store.CollectionExists(context.Background(), "c")
	require.NoError(t, err)
	assert.False(t, exists, "a refused first run leaves no empty collection")

	st, err = e.run(t, func(o *Options) { o.MaxFiles = 2 })
	require.NoError(t, err)
	assert.Equal(t, 2, st.Done)

	// An indexed workspace: a files run is not counted, and a refused full
	// run keeps the index.
	e.write(t, "a.go", "func A2\n")
	st, err = e.run(t, func(o *Options) { o.MaxFiles = 1; o.Files = []string{a} })
	require.NoError(t, err)
	assert.Equal(t, 1, st.Done)
	_, err = e.run(t, func(o *Options) { o.MaxFiles = 1 })
	require.ErrorIs(t, err, ErrTooManyFiles)
	assert.Equal(t, 2, e.count(t, store.Filter{}))
}

// After a refused full run a files run still indexes its files and keeps the
// refusal, also over a partial index and past a failure of its own.
func TestRunFilesAfterRefusal(t *testing.T) {
	for _, before := range []string{"done", "interrupted"} {
		t.Run(before, func(t *testing.T) {
			e := newEnv(t)
			a := e.write(t, "a.go", "func A\n")
			e.write(t, "b.go", "func B\n")
			_, err := e.run(t, nil)
			require.NoError(t, err)
			prev, _ := ReadStatus(e.root)
			(&run{root: e.root, status: Status{Root: e.root, StartedAt: prev.StartedAt, Phase: before}}).writeStatus()
			_, err = e.run(t, func(o *Options) { o.MaxFiles = 1 })
			require.ErrorIs(t, err, ErrTooManyFiles)

			files := func(o *Options) { o.MaxFiles = 1; o.Files = []string{a} }
			src := "func A\n"
			for i := range 3 { // the last one finds nothing to do
				if i < 2 {
					src += fmt.Sprintf("func A%d\n", i)
					e.write(t, "a.go", src)
				}
				if i == 1 { // a run that fails does not lose the refusal
					ok := e.emb.before
					e.emb.before = func(context.Context, int32) error { return errors.New("embedder down") }
					_, err = e.run(t, files)
					e.emb.before = ok
					require.Error(t, err)
					require.NotErrorIs(t, err, ErrTooManyFiles)
				}
				st, err := e.run(t, files)
				require.NoError(t, err)
				assert.Contains(t, st.Error, "max_files (1)")
				disk, _ := ReadStatus(e.root)
				assert.Equal(t, "failed", disk.Phase)
				assert.Contains(t, disk.Error, "max_files (1)")
				assert.Len(t, e.symbols(t, a), min(i, 1)+2)
			}
			_, err = e.run(t, nil)
			require.NoError(t, err)
			disk, _ := ReadStatus(e.root)
			assert.Equal(t, "done", disk.Phase)
			assert.Empty(t, disk.Error+disk.Refused)
		})
	}
}

// A referrer re-indexed because its target moved is not read once it became a
// symlink: the link may point out of the root.
func TestReferrerTurnedSymlinkIsPurged(t *testing.T) {
	e := newEnv(t)
	target := e.write(t, "a.go", "func Target\n")
	caller := e.write(t, "b.go", "func Caller -> a.Target\n")
	if _, err := e.run(t, nil); err != nil {
		t.Fatal(err)
	}
	if got := e.symbols(t, caller)["Caller"].Relations[0].TargetID; got == "" {
		t.Fatal("setup: caller did not resolve")
	}
	secret := filepath.Join(t.TempDir(), "secrets.txt")
	if err := os.WriteFile(secret, []byte("func PRIVATE_TOKEN_12345\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(caller); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, caller); err != nil {
		t.Fatal(err)
	}
	e.write(t, "a.go", "\nfunc Target\n")
	if _, err := e.run(t, func(o *Options) { o.Files = []string{target} }); err != nil {
		t.Fatal(err)
	}
	hits, err := e.store.Scroll(context.Background(), "c", store.Filter{}, store.MaxScroll)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if strings.Contains(h.Symbol.Content, "PRIVATE_TOKEN_12345") {
			t.Fatal("outside-root secret was embedded and stored through a stale referrer symlink")
		}
	}
}

// A referrer whose directory became a symlink is not read: Walk would not enter it.
func TestReferrerBehindSymlinkedDirIsPurged(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	e := newEnv(t)
	target := e.write(t, "target.go", "func Target\n")
	caller := e.write(t, "sub/caller.go", "func Caller -> target.Target\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	require.NotEmpty(t, e.symbols(t, caller)["Caller"].Relations[0].TargetID)

	private := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(private, "caller.go"), []byte("func PrivateToken_SECRET123\n"), 0o600))
	require.NoError(t, os.RemoveAll(filepath.Join(e.root, "sub")))
	require.NoError(t, os.Symlink(private, filepath.Join(e.root, "sub")))
	e.write(t, "target.go", "\nfunc Target\n")
	_, err = e.run(t, func(o *Options) { o.Files = []string{target} })
	require.NoError(t, err)
	hits, err := e.store.Scroll(context.Background(), "c", store.Filter{Name: "PrivateToken_SECRET123"}, 10)
	require.NoError(t, err)
	if len(hits) != 0 {
		t.Fatalf("private content outside workspace was indexed through symlinked referrer parent: %q", hits[0].Symbol.Content)
	}
}

// A file replaced by a symlink between the scan and the parse is not followed.
func TestParseDoesNotFollowFileReplacedBySymlink(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	e := newEnv(t)
	path := e.write(t, "public.md", "Public documentation\n")
	private := filepath.Join(t.TempDir(), ".env")
	require.NoError(t, os.WriteFile(private, []byte("API_KEY=SECRET456\n"), 0o600))
	swapped := false
	_, err := e.run(t, func(o *Options) {
		o.Progress = func(s Status) {
			if s.Phase == "parsing" && !swapped {
				swapped = true
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Symlink(private, path))
			}
		}
	})
	require.NoError(t, err)
	for _, s := range e.symbols(t, path) {
		if strings.Contains(s.Content, "SECRET456") {
			t.Fatalf("parse followed replacement symlink and indexed private .env content: %q", s.Content)
		}
	}
}

// Two same-named variables in the run do not hide the stored function a call binds to.
func TestStoredFunctionWinsOverRunVariables(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	e := newEnv(t)
	caller := e.write(t, "caller.go", "func Caller -> Run\n")
	target := e.write(t, "target.go", "func Run\n")
	v1 := e.write(t, "v1.go", "var Run\n")
	v2 := e.write(t, "v2.go", "var Run\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	want := e.symbols(t, target)["Run"].ID
	require.Equal(t, want, e.symbols(t, caller)["Caller"].Relations[0].TargetID)
	e.write(t, "caller.go", "func Caller -> Run\n\n")
	e.write(t, "v1.go", "var Run\n\n")
	e.write(t, "v2.go", "var Run\n\n")
	_, err = e.run(t, func(o *Options) { o.Files = []string{caller, v1, v2} })
	require.NoError(t, err)
	rel := e.symbols(t, caller)["Caller"].Relations[0]
	if rel.TargetID != want || rel.Resolution != parser.ResolutionUnique {
		t.Fatalf("incremental run lost the unchanged callable target: target_id=%q resolution=%q; want the stored Run function", rel.TargetID, rel.Resolution)
	}
}

// Deleting one of two candidates while the other only moves makes the call unique.
func TestAmbiguityClearedWhenOtherCandidateDeleted(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	e := newEnv(t)
	caller := e.write(t, "caller.go", "func Caller -> Run\n")
	keep := e.write(t, "keep.go", "func Run\n")
	remove := e.write(t, "remove.go", "func Run\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	require.Equal(t, parser.ResolutionAmbiguous, e.symbols(t, caller)["Caller"].Relations[0].Resolution)

	e.write(t, "keep.go", "\nfunc Run\n")
	require.NoError(t, os.Remove(remove))
	_, err = e.run(t, func(o *Options) {
		o.Files = []string{keep}
		o.Deleted = []string{remove}
	})
	require.NoError(t, err)
	want := e.symbols(t, keep)["Run"].ID
	rel := e.symbols(t, caller)["Caller"].Relations[0]
	if rel.TargetID != want || rel.Resolution != parser.ResolutionUnique {
		t.Fatalf("caller remains %q with target_id=%q after ambiguity disappeared; want unique surviving target", rel.Resolution, rel.TargetID)
	}
}

// An index written by a newer RagCode is left alone: re-indexing it down would
// make the two versions rebuild it in turns.
func TestNewerFormatIsNotReindexed(t *testing.T) {
	e := newEnv(t)
	f := e.write(t, "a.go", "func A\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	st, err := LoadState(e.root)
	require.NoError(t, err)
	st.Format = Format + 1
	require.NoError(t, st.Save())
	e.write(t, "a.go", "\nfunc A\n")
	_, err = e.run(t, nil)
	require.ErrorIs(t, err, ErrNewerFormat)
	st, err = LoadState(e.root)
	require.NoError(t, err)
	assert.Equal(t, Format+1, st.Format)
	assert.Len(t, e.symbols(t, f), 1, "the newer index keeps its points")
}

// A full walk does not open a file the state has with the same size and
// modification time: on Windows every first open is an antivirus scan, and a
// catch-up with nothing changed opened all 2340 files of a root (20 s).
// Proven by a file whose bytes became binary under an unchanged stat: it
// stays; with a new modification time it is read and dropped. The mtime is
// an hour old: one within two seconds of the run (writeTick's) is racy, and a
// racy file is opened to compare its bytes (racy_test.go).
func TestWalkDoesNotOpenUnchangedFiles(t *testing.T) {
	e := newEnv(t)
	p := e.write(t, "a.go", "func A")
	old := time.Now().Truncate(time.Second).Add(-time.Hour)
	require.NoError(t, os.Chtimes(p, old, old))
	_, err := e.run(t, nil)
	require.NoError(t, err)
	require.NotEmpty(t, e.all(t, p))
	info, err := os.Stat(p)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p, []byte("fun\x00 A"), 0o644))
	require.NoError(t, os.Chtimes(p, info.ModTime(), info.ModTime()))
	s, err := e.run(t, nil)
	require.NoError(t, err)
	assert.Zero(t, s.Deleted)
	assert.NotEmpty(t, e.all(t, p))

	require.NoError(t, os.Chtimes(p, info.ModTime(), info.ModTime().Add(time.Minute)))
	s, err = e.run(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, s.Deleted)
	assert.Empty(t, e.all(t, p))
}

// F1 (WSL, Z13): git refuses a repository owned by another user (exit 128,
// "dubious ownership"), so no .gitignore rule applies. The run says so in
// its status and logs it; git's check is never bypassed. A fake git answers
// every call the way git does then.
func TestRunReportsGitRefusedRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script as git")
	}
	bin, path := t.TempDir(), os.Getenv("PATH")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho \"fatal: detected dubious ownership in repository at '$2'\" >&2\nexit 128\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
	e := newEnv(t)
	e.write(t, "a.go", "package a\nfunc A() {}\n")
	var logBuf bytes.Buffer
	st, err := e.run(t, func(o *Options) { o.Log = slog.New(slog.NewTextHandler(&logBuf, nil)) })
	require.NoError(t, err)
	assert.Contains(t, st.Warning, "dubious ownership")
	assert.Contains(t, st.Warning, ".gitignore rules are not applied")
	saved, ok := ReadStatus(e.root)
	require.True(t, ok)
	assert.Equal(t, st.Warning, saved.Warning)
	assert.Equal(t, 1, strings.Count(logBuf.String(), "level=WARN"), logBuf.String())
	assert.Contains(t, logBuf.String(), "root="+e.root)

	t.Setenv("PATH", path) // the owner fixed: a run with nothing to do clears it
	st, err = e.run(t, nil)
	require.NoError(t, err)
	assert.Empty(t, st.Warning)
	saved, _ = ReadStatus(e.root)
	assert.Empty(t, saved.Warning)
}

// purgeStore fails DeleteByFile of file.
type purgeStore struct {
	*store.Memory
	file string
}

func (p *purgeStore) DeleteByFile(ctx context.Context, collection, file string) error {
	if file == p.file {
		return errors.New("disk full")
	}
	return p.Memory.DeleteByFile(ctx, collection, file)
}

// A run that ends between the points of two deleted files forgot the callers
// of the first one: it was in no state any more, so the next run, done, left
// them linked to a symbol that no longer exists.
func TestRunFailureWhilePurgingKeepsCallersQueued(t *testing.T) {
	e := newEnv(t)
	a, b := e.write(t, "a.go", "func Target\n"), e.write(t, "b.go", "func Other\n")
	c := e.write(t, "c.go", "func Caller -> a.Target\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	require.NotEmpty(t, e.symbols(t, c)["Caller"].Relations[0].TargetID)

	require.NoError(t, os.Remove(a))
	require.NoError(t, os.Remove(b))
	_, err = e.run(t, func(o *Options) { o.Store = &purgeStore{e.store, b} })
	require.EqualError(t, err, "disk full")
	_, err = e.run(t, nil)
	require.NoError(t, err)
	assert.Empty(t, e.symbols(t, c)["Caller"].Relations[0].TargetID, "the target is gone")
}
