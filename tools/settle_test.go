package tools

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
)

// At its start every server looks for files changed since the last run, and
// with several servers they wait for each other. An answer that said "complete"
// next to "another process is indexing" made an agent check all of it, so it
// waits for the short runs and says one thing about the long ones.
func TestAnswerWaitsForAShortRun(t *testing.T) {
	v := newEnv(t, true, func(c *config.Config) { c.AutoIndex = false })
	defer func(d time.Duration) { settleFor = d }(settleFor)
	settleFor = 5 * time.Second
	lock := filepath.Join(index.Dir(v.root), "index.lock")
	unlock, err := index.LockFile(lock)
	require.NoError(t, err)
	time.AfterFunc(300*time.Millisecond, unlock)
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Foo"})
	assert.Equal(t, "ok", r.Status)
	assert.Equal(t, "done", r.Index.State)
	assert.NotContains(t, r.Message, "index is complete")

	settleFor = 50 * time.Millisecond
	v.t.settled.Clear()
	unlock, err = index.LockFile(lock)
	require.NoError(t, err)
	defer unlock()
	w, err := v.e.Workspace(v.root)
	require.NoError(t, err)
	w.Index(false) // finds the lock taken
	require.Eventually(t, func() bool { return w.Status().LastError != "" }, 5*time.Second, 5*time.Millisecond)
	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Foo"})
	assert.Equal(t, "ok", r.Status)
	assert.Equal(t, "updating", r.Index.State)
	assert.Empty(t, r.Index.Error)
	assert.Contains(t, r.Message, "the index is complete up to its last run")

	start := time.Now()
	settleFor = 5 * time.Second
	v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Foo"})
	assert.Less(t, time.Since(start), 2*time.Second, "one wait in a while, not one per question of a long run")
}
