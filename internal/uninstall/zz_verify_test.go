package uninstall

// Independent verification probes.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Garbage roots.json and a cancelled context: no panic, no hang, home removed.
func TestVerifyRobust(t *testing.T) {
	f := setup(t)
	require.NoError(t, os.WriteFile(filepath.Join(f.home, ".ragcode", "roots.json"), []byte("\x00{broken"), 0o644))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, Options{Yes: true, Docker: true, Out: &bytes.Buffer{}}) }()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run hung")
	}
	assert.NoDirExists(t, filepath.Join(f.home, ".ragcode"))
	assert.DirExists(t, filepath.Join(f.root, ".ragcode"), "garbage roots.json means no roots")
}

// Closed stdin when an answer is needed fails Run instead of looping.
func TestVerifyEOFStdin(t *testing.T) {
	f := setup(t)
	err := Run(context.Background(), Options{In: bytes.NewReader(nil), Out: &bytes.Buffer{}})
	assert.Error(t, err)
	assert.DirExists(t, filepath.Join(f.root, ".ragcode"))
}

// RAGCODE_HOME override: that dir is removed and its bin/ PATH line stripped;
// ~/.ragcode is left alone.
func TestVerifyRagcodeHomeOverride(t *testing.T) {
	f := setup(t)
	custom := t.TempDir()
	t.Setenv("RAGCODE_HOME", custom)
	require.NoError(t, os.MkdirAll(filepath.Join(custom, "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.home, ".zshrc"), []byte("# RagCode MCP\nexport PATH=\""+filepath.Join(custom, "bin")+":$PATH\"\nx=1\n"), 0o644))
	require.NoError(t, Run(context.Background(), Options{Yes: true, Out: &bytes.Buffer{}}))
	assert.NoDirExists(t, custom)
	assert.DirExists(t, filepath.Join(f.home, ".ragcode"), "default home untouched when overridden")
	rc, _ := os.ReadFile(filepath.Join(f.home, ".zshrc"))
	assert.Equal(t, "x=1\n", string(rc))
}

// RAGCODE_HOME set to the user's home (or /) must never be deleted recursively.
func TestRunRefusesHomeAsRagcodeHome(t *testing.T) {
	f := setup(t)
	keep := filepath.Join(f.home, "notes.txt")
	require.NoError(t, os.WriteFile(keep, []byte("mine"), 0o644))
	t.Setenv("RAGCODE_HOME", f.home)
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), Options{Yes: true, Out: &out}))
	assert.FileExists(t, keep)
	assert.Contains(t, out.String(), "not removing")
}

// RAGCODE_HOME set to an ancestor of the user's home (/home) must never be
// deleted recursively either: it holds the home.
func TestRunRefusesHomeAncestorAsRagcodeHome(t *testing.T) {
	f := setup(t)
	keep := filepath.Join(f.home, "notes.txt")
	require.NoError(t, os.WriteFile(keep, []byte("mine"), 0o644))
	t.Setenv("RAGCODE_HOME", filepath.Dir(f.home))
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), Options{Yes: true, Out: &out}))
	assert.FileExists(t, keep)
	assert.Contains(t, out.String(), "not removing")
}

// A directory the user named in RAGCODE_HOME may hold other files: only what
// RagCode writes there goes.
func TestRunKeepsForeignFilesInRagcodeHome(t *testing.T) {
	setup(t)
	custom := filepath.Join(t.TempDir(), "my work [1]")
	t.Setenv("RAGCODE_HOME", custom)
	ours := []string{"config.yaml", "roots.json", "roots.json.lock", "bin/rag-code-mcp", "bin/ragcode", "bin/ragcode.exe.old", "logs/ragcode.log", "logs/ragcode.log.1", "cache/update.json",
		"index/ragcode-0123456789abcdef/index.db", "llama/b12359-cpu/llama-server", "models/embeddinggemma-2-Q8_0.gguf", "run/llama-1.json"}
	mine := []string{"thesis.txt", "bin/my-tool", "bin/ragcode-notes", "models/other.gguf", "run/experiment-1/results.csv", "index/ragcode-notes/a.md",
		"cache/ollama-models/blob", "cache/update.d/a", "llama/b5000-mybuild/llama-cli", "bin/rag-code-mcp-src/main.go"}
	for _, f := range append(slices.Clone(ours), mine...) {
		p := filepath.Join(custom, filepath.FromSlash(f))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("[]"), 0o644))
	}
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), Options{Yes: true, Out: &out}))
	for _, f := range ours {
		assert.NoFileExists(t, filepath.Join(custom, filepath.FromSlash(f)))
	}
	for _, f := range mine {
		assert.FileExists(t, filepath.Join(custom, filepath.FromSlash(f)))
	}
	assert.NoDirExists(t, filepath.Join(custom, "logs"))
	assert.Contains(t, out.String(), "files that are not of RagCode")
}
