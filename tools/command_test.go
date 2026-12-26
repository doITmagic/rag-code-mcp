package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// One command answers for several names, files and line ranges at once.
func TestCommandShow(t *testing.T) {
	fullRows = false
	defer func() { fullRows = true }()
	v := newEnv(t, true, nil)
	run := func(verb string, args ...string) string {
		t.Helper()
		s, err := Command(context.Background(), v.e, v.t.cfg, v.root, verb, args)
		require.NoError(t, err)
		return s
	}
	out := run("show", "Bar", "Foo", "Dup", "other/c.fk", "pkg/a.fk:3-4", "Nothing")
	assert.Contains(t, out, "== pkg/a.fk:3-4 function Bar\nfunc Bar\n  call m/pkg.Foo\nused by 1:\n other/c.fk 3 Baz: call m/pkg.Bar\n")
	assert.Contains(t, out, "used by 1:\n pkg/a.fk 4 Bar: call m/pkg.Foo")
	assert.Contains(t, out, "== pkg/b.fk:1-1 function Dup") // both of that name
	assert.Contains(t, out, "== other/c.fk:1-1 function Dup")
	assert.Contains(t, out, "== other/c.fk (4 lines)\n1 func Dup")
	assert.Contains(t, out, "== pkg/a.fk:3-4\nfunc Bar\n  call m/pkg.Foo\n")
	assert.Contains(t, out, `no indexed symbol named "Nothing"`)

	out = run("uses", "Foo")
	assert.Contains(t, out, "pkg/a.fk\n 4 Bar: call m/pkg.Foo")
	assert.NotContains(t, out, "rag_")
	assert.Contains(t, run("callers", "Foo"), "Baz") // through Bar
	assert.Contains(t, run("find", "Baz"), "other/c.fk:2-4 function Baz")

	_, err := Command(context.Background(), v.e, v.t.cfg, v.root, "drop", []string{"x"})
	assert.Error(t, err)
}

func TestCommandShowReadsTheFileOnDiskAndNoSecrets(t *testing.T) {
	v := newEnv(t, true, nil)
	// edited after the index run: the lines moved
	require.NoError(t, os.WriteFile(filepath.Join(v.root, "pkg/b.fk"), []byte("func New\n\n\nfunc Dup\n  call x.Y\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(v.root, ".env"), []byte("KEY=abc\n"), 0o644))
	out, err := Command(context.Background(), v.e, v.t.cfg, v.root, "show", []string{"Dup", ".env", ".env:1-1", "../x.go:1-2"})
	require.NoError(t, err)
	assert.Contains(t, out, "== pkg/b.fk:4-5 function Dup\nfunc Dup\n  call x.Y\n")
	assert.NotContains(t, out, "KEY=abc")
	assert.Equal(t, 2, strings.Count(out, "secret file"))
}

// Models asked for file:Name, as the answers write it, and for --help.
func TestCommandFileAndNameAndHelp(t *testing.T) {
	fullRows = false
	defer func() { fullRows = true }()
	v := newEnv(t, true, nil)
	out, err := Command(context.Background(), v.e, v.t.cfg, v.root, "show", []string{"other/c.fk:Dup"})
	require.NoError(t, err)
	assert.Contains(t, out, "== other/c.fk:1-1 function Dup")
	assert.NotContains(t, out, "pkg/b.fk")
	for _, verb := range []string{"uses", "callers"} {
		out, err = Command(context.Background(), v.e, v.t.cfg, v.root, verb, []string{"pkg/b.fk:Dup"}) // Baz calls this one
		require.NoError(t, err)
		assert.Contains(t, out, "Baz", verb)
		out, err = Command(context.Background(), v.e, v.t.cfg, v.root, verb, []string{"other/c.fk:Dup"})
		require.NoError(t, err)
		assert.NotContains(t, out, "Baz", verb)
	}
	_, err = Command(context.Background(), v.e, v.t.cfg, v.root, "uses", []string{"--limit", "5", "Foo"})
	assert.ErrorContains(t, err, "takes no options")
	assert.ErrorContains(t, err, "ragcode show NAME")
}

func TestCommandNamesNoLimit(t *testing.T) {
	res, _, _ := answer("ok", "only the first 100 referencing symbols: raise limit for the rest; 3 more", nil, nil, false)
	assert.Equal(t, "only the first 100 referencing symbols; 3 more\n", plain(res, nil, nil))
}
