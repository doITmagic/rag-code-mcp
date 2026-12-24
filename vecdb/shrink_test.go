package vecdb

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func diskSize(t *testing.T, d *DB) (n int64) {
	t.Helper()
	for _, suffix := range []string{"", "-wal"} {
		if fi, err := os.Stat(d.Path("c") + suffix); err == nil {
			n += fi.Size()
		}
	}
	return n
}

// bloat stores n MB under "dead" and deletes them again.
func bloat(t *testing.T, d *DB, n int) {
	t.Helper()
	for i := range n {
		var ps []Point
		for j := range 20 {
			ps = append(ps, Point{ID: fmt.Sprintf("dead-%d-%d", i, j), Vector: []float32{1, 0},
				Payload: bytes.Repeat([]byte("x"), 50_000), Fields: map[string][]string{"kind": {"dead"}, "f": {fmt.Sprint(i)}}})
		}
		require.NoError(t, d.Upsert(ctx, "c", ps))
	}
	for i := range n { // file by file, as an index run deletes
		require.NoError(t, d.Delete(ctx, "c", Cond{{Field: "f", Values: []string{fmt.Sprint(i)}}}))
	}
	require.Greater(t, diskSize(t, d), int64(n)*1_000_000, "SQLite keeps the pages of deleted rows")
}

// On a real machine one index had 2,740 of 3,847 MB free, and it stayed so.
func TestShrinkGivesDeletedSpaceBack(t *testing.T) {
	d, c := seeded(t)
	bloat(t, d, 8)
	size := diskSize(t, d)
	require.NoError(t, d.Shrink(ctx, c))
	assert.Equal(t, size, diskSize(t, d), "little to win: the pages are reused")

	bloat(t, d, 20)
	require.NoError(t, d.Shrink(ctx, c))
	assert.Less(t, diskSize(t, d), int64(200_000))
	hits, err := d.Scan(ctx, c, nil, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c"}, ids(hits))

	// Not again by the next run, also not when the last one failed.
	bloat(t, d, 20)
	d.Close() // another server start
	size = diskSize(t, d)
	require.NoError(t, d.Shrink(ctx, c))
	assert.GreaterOrEqual(t, diskSize(t, d), size, "one VACUUM a day")
	db, err := d.conn(c, false)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE meta SET value = value - 90000 WHERE key='vacuum'")
	require.NoError(t, err)
	require.NoError(t, d.Shrink(ctx, c))
	assert.Less(t, diskSize(t, d), int64(200_000))

	assert.ErrorIs(t, d.Shrink(ctx, "none"), ErrNotFound)
}

// A search of another process keeps its snapshot during the VACUUM; index.db
// is cut once it is over, by the next Shrink and without a second VACUUM.
func TestShrinkWithAReader(t *testing.T) {
	d, c := seeded(t)
	bloat(t, d, 20)
	other := New(d.dir)
	defer other.Close()
	tx, _, err := other.readTx(ctx, c)
	require.NoError(t, err)
	defer tx.Rollback()
	count := func(q interface {
		QueryRow(string, ...any) *sql.Row
	}) (n int) {
		require.NoError(t, q.QueryRow("SELECT count(*) FROM points").Scan(&n))
		return n
	}
	require.Equal(t, 3, count(tx))

	start := time.Now()
	require.NoError(t, d.Shrink(ctx, c))
	assert.Less(t, time.Since(start), 8*time.Second, "does not wait out the busy timeout for a reader")
	assert.Greater(t, diskSize(t, d), int64(20_000_000))
	assert.Equal(t, 3, count(tx))
	hits, err := other.Search(ctx, c, []float32{1, 0}, nil, 3)
	require.NoError(t, err)
	assert.Len(t, hits, 3)

	require.NoError(t, tx.Rollback())
	require.NoError(t, d.Shrink(ctx, c))
	assert.Less(t, diskSize(t, d), int64(200_000))
}

// A log that grew under a long read is emptied, in a file with nothing to VACUUM.
func TestShrinkEmptiesALargeLog(t *testing.T) {
	d, c := seeded(t)
	tx, _, err := d.readTx(ctx, c)
	require.NoError(t, err)
	defer tx.Rollback()
	for i := range 20 {
		require.NoError(t, d.Upsert(ctx, c, []Point{{ID: fmt.Sprint(i), Vector: []float32{1, 0}, Payload: make([]byte, 1_000_000)}}))
	}
	require.NoError(t, tx.Rollback())
	fi, err := os.Stat(d.Path(c) + "-wal")
	require.NoError(t, err)
	require.Greater(t, fi.Size(), int64(20_000_000))
	require.NoError(t, d.Shrink(ctx, c))
	fi, err = os.Stat(d.Path(c) + "-wal")
	require.NoError(t, err)
	assert.Zero(t, fi.Size())
}

// Shutdown in the middle: Shrink returns soon and the data is whole.
func TestShrinkCancelled(t *testing.T) {
	d, c := seeded(t)
	bloat(t, d, 40)
	for _, after := range []time.Duration{0, time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond} {
		db, err := d.conn(c, false)
		require.NoError(t, err)
		_, err = db.Exec("DELETE FROM meta WHERE key='vacuum'")
		require.NoError(t, err)
		cctx, cancel := context.WithTimeout(ctx, after)
		start := time.Now()
		_ = d.Shrink(cctx, c) // an error or, on a fast machine, done
		cancel()
		assert.Less(t, time.Since(start), 5*time.Second)
		var ok string
		require.NoError(t, db.QueryRow("PRAGMA integrity_check").Scan(&ok))
		assert.Equal(t, "ok", ok)
		hits, err := d.Scan(ctx, c, nil, 10)
		require.NoError(t, err)
		assert.Len(t, hits, 3)
	}
}
