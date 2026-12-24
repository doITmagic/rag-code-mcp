package uninstall

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// onPrompt is an Out that calls fn when the n-th question is printed.
type onPrompt struct {
	bytes.Buffer
	n  int
	fn func()
}

func (p *onPrompt) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("? [")) {
		if p.n--; p.n == 0 {
			p.fn()
		}
	}
	return p.Buffer.Write(b)
}

// Ctrl+C at a question ends Run with nothing changed, also what earlier
// questions got a yes for.
func TestRunCtrlCAtPromptChangesNothing(t *testing.T) {
	f := setup(t)
	second := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(second, ".ragcode"), 0o755))
	roots := filepath.Join(f.home, ".ragcode", "roots.json")
	require.NoError(t, os.WriteFile(roots, []byte(`["`+f.root+`","`+second+`"]`), 0o644))
	files := []string{roots, filepath.Join(f.root, "CLAUDE.md"), filepath.Join(f.home, ".bashrc"), filepath.Join(f.home, ".cursor", "mcp.json")}
	before := map[string]string{}
	for _, p := range files {
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		before[p] = string(data)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in, w := io.Pipe() // stays open: only the first question gets an answer
	defer w.Close()
	go func() { _, _ = w.Write([]byte("y\n")) }()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, Options{In: in, Out: &onPrompt{n: 2, fn: cancel}}) }()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Run still waits for an answer after Ctrl+C")
	}
	for _, p := range files {
		data, _ := os.ReadFile(p)
		assert.Equal(t, before[p], string(data), p)
	}
	assert.DirExists(t, filepath.Join(f.root, ".ragcode"))
	assert.DirExists(t, filepath.Join(second, ".ragcode"))
}

// A closed stdin fails Run before anything is changed.
func TestRunClosedStdinChangesNothing(t *testing.T) {
	f := setup(t)
	require.Error(t, Run(context.Background(), Options{In: strings.NewReader(""), Out: io.Discard}))
	cursor, _ := os.ReadFile(filepath.Join(f.home, ".cursor", "mcp.json"))
	assert.Contains(t, string(cursor), "ragcode")
}

// Colours go to a terminal only, and not when NO_COLOR is set.
func TestColorsOnlyOnTerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	print := func(w io.Writer) { step(w, "a"); ok(w, "b"); warn(w, "c") }
	var buf bytes.Buffer
	print(&buf)
	assert.Equal(t, "==> a\n✓ b\n! c\n", buf.String())

	p := filepath.Join(t.TempDir(), "out")
	file, err := os.Create(p)
	require.NoError(t, err)
	print(file)
	require.NoError(t, file.Close())
	data, _ := os.ReadFile(p)
	assert.Equal(t, "==> a\n✓ b\n! c\n", string(data))
}
