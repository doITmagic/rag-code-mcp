package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/embed"
	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On a real machine 26 deleted projects gave 55,000 of 99,000 log lines and
// kept 4 GB of index for good.
func TestMissingRootsAreForgotten(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	base := t.TempDir()
	there, recent, old := filepath.Join(base, "there"), filepath.Join(base, "recent"), filepath.Join(base, "old")
	neverIndexed := filepath.Join(base, "never")
	require.NoError(t, os.Mkdir(there, 0o755))
	for _, r := range []string{there, recent, old} {
		require.NoError(t, os.MkdirAll(index.Dir(r), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(index.Dir(r), "index.db"), []byte("x"), 0o644))
	}
	b, _ := json.Marshal([]string{neverIndexed, old, recent, there})
	require.NoError(t, os.WriteFile(rootsPath(), b, 0o644))

	var log bytes.Buffer
	resume := func() {
		log.Reset()
		cfg := config.Default()
		cfg.AutoIndex = false
		e := New(cfg, store.NewMemory(), &embed.Fake{}, slog.New(slog.NewTextHandler(&log, nil)))
		e.Resume(context.Background())
		e.Close()
	}
	resume()
	roots, err := ReadRoots()
	require.NoError(t, err)
	assert.Equal(t, []string{old, recent, there}, roots, "a missing root keeps its index at first")
	assert.FileExists(t, filepath.Join(index.Dir(old), "index.db"))
	assert.Equal(t, 1, strings.Count(log.String(), "not on disk\""), "one line for every missing root: %s", log.String())
	assert.Contains(t, log.String(), "roots not on disk and without an index directory, forgotten\" roots=["+neverIndexed)
	assert.NotContains(t, log.String(), "deleted", "nothing was")

	long := time.Now().Add(-forgetAfter - time.Hour)
	require.NoError(t, os.Chtimes(missingMark(old), long, long))
	require.NoError(t, os.Chtimes(missingMark(recent), long, long))
	require.NoError(t, os.Mkdir(recent, 0o755)) // the drive is back
	resume()
	roots, err = ReadRoots()
	require.NoError(t, err)
	assert.Equal(t, []string{recent, there}, roots)
	assert.NoDirExists(t, index.Dir(old))
	assert.Contains(t, log.String(), "roots not on disk for 30 days, forgotten, index directory deleted\" roots=["+old)
	assert.NotContains(t, log.String(), "without an index")
	assert.FileExists(t, filepath.Join(index.Dir(recent), "index.db"))
	assert.NoFileExists(t, missingMark(recent), "back: the time starts again when it goes missing next")
}

// A server that starts before a drive is mounted marks its root missing; the
// root used later that day is not missing since then.
func TestUsedRootIsNotMissing(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n"), 0o644))
	require.NoError(t, os.MkdirAll(index.Dir(root), 0o755))
	require.NoError(t, os.WriteFile(missingMark(root), nil, 0o644))
	cfg := config.Default()
	cfg.AutoIndex = false
	e := New(cfg, store.NewMemory(), &embed.Fake{}, slog.New(slog.DiscardHandler))
	defer e.Close()
	_, err := e.Workspace(root)
	require.NoError(t, err)
	assert.NoFileExists(t, missingMark(root))
}
