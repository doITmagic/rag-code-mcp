package index

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An index left bloated by an older version shrinks at the catch-up run of a
// server start, which has nothing else to do.
func TestRunShrinksABloatedIndex(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	dir := t.TempDir()
	st := store.NewSQLite(dir)
	defer st.Close()
	e.write(t, "a.go", "func A\n")
	run := func() {
		s, err := e.run(t, func(o *Options) { o.Store = st })
		require.NoError(t, err)
		require.Equal(t, "done", s.Phase)
	}
	run()
	dim, err := st.VectorSize(ctx, "c")
	require.NoError(t, err)
	for i := range 20 {
		require.NoError(t, st.Upsert(ctx, "c", []store.Item{{Vector: make([]float32, dim), Symbol: parser.Symbol{
			ID: fmt.Sprint("gone", i), FilePath: "/gone.go", Content: strings.Repeat("x", 1_000_000)}}}))
	}
	require.NoError(t, st.DeleteByFile(ctx, "c", "/gone.go"))
	size := func() (n int64) {
		for _, f := range []string{"index.db", "index.db-wal"} {
			if fi, err := os.Stat(filepath.Join(dir, "c", f)); err == nil {
				n += fi.Size()
			}
		}
		return n
	}
	require.Greater(t, size(), int64(20_000_000))
	run()
	assert.Less(t, size(), int64(1_000_000))
	hits, err := st.Scroll(ctx, "c", store.Filter{Name: "A"}, 5)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
}

// fullDisk cannot shrink.
type fullDisk struct{ store.Store }

func (fullDisk) Shrink(context.Context, string) error {
	return errors.New("database or disk is full")
}

func TestFailedShrinkDoesNotFailTheRun(t *testing.T) {
	e := newEnv(t)
	e.write(t, "a.go", "func A\n")
	var log bytes.Buffer
	s, err := e.run(t, func(o *Options) {
		o.Store = fullDisk{e.store}
		o.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	require.NoError(t, err)
	assert.Equal(t, "done", s.Phase)
	assert.Contains(t, log.String(), "cannot give free disk space back")
	saved, ok := ReadStatus(e.root)
	require.True(t, ok)
	assert.Equal(t, "done", saved.Phase)
}
