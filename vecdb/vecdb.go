package vecdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"     // database/sql driver "sqlite"
	_ "modernc.org/sqlite/vec" // vec_distance_cosine
)

// ErrNotFound is returned when a collection does not exist.
var ErrNotFound = errors.New("vecdb: collection not found")

// FileName is the SQLite file of a collection inside its directory.
const FileName = "index.db"

// DB is a directory of collections. It is safe for concurrent use; other
// processes may use the same directory at the same time.
type DB struct {
	dir   string
	mu    sync.Mutex
	conns map[string]*sql.DB
	files map[string]os.FileInfo // the index.db each handle opened
	gen   map[string]uint64      // reopens after the file was deleted or replaced
}

// New returns the database rooted at dir. Nothing touches the disk until a
// collection is created.
func New(dir string) *DB {
	return &DB{dir: dir, conns: map[string]*sql.DB{}, files: map[string]os.FileInfo{}, gen: map[string]uint64{}}
}

// Path is the SQLite file of coll.
func (d *DB) Path(coll string) string { return filepath.Join(d.dir, coll, FileName) }

const schema = `
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS points(
	pk      INTEGER PRIMARY KEY,
	id      TEXT NOT NULL UNIQUE,
	payload BLOB NOT NULL,
	vector  BLOB NOT NULL,
	zero    INTEGER NOT NULL -- 1 for the zero vector, which cosine cannot score
);
CREATE TABLE IF NOT EXISTS fields(
	pk    INTEGER NOT NULL REFERENCES points(pk) ON DELETE CASCADE,
	name  TEXT NOT NULL,
	value TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS fields_lookup ON fields(name, value, pk);
CREATE INDEX IF NOT EXISTS fields_pk ON fields(pk);
`

// validName refuses collection names that would leave dir.
func validName(coll string) error {
	if coll == "" || coll == "." || coll == ".." || strings.ContainsAny(coll, `/\%`+"\x00") {
		return fmt.Errorf("vecdb: invalid collection name %q", coll)
	}
	return nil
}

// conn returns the open handle of coll. Without create, a missing file is
// ErrNotFound and nothing is created.
func (d *DB) conn(coll string, create bool) (*sql.DB, error) {
	if err := validName(coll); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	path := d.Path(coll)
	if db, ok := d.conns[coll]; ok {
		cur, err := os.Stat(path)
		if old := d.files[coll]; old == nil || (err == nil && os.SameFile(old, cur)) {
			return db, nil
		}
		// index.db was deleted or replaced on disk: writing on through this
		// handle would go to an unlinked file no other process sees.
		go db.Close() // waits for queries still running on it
		delete(d.conns, coll)
		delete(d.files, coll)
		d.gen[coll]++
	}
	mode := "rw"
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("vecdb: %w", err)
		}
		mode = "rwc"
	} else if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	// _txlock=immediate: a write transaction takes the write lock at BEGIN,
	// so it waits on busy_timeout instead of failing on a lock upgrade.
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, d.wrap(coll, err)
	}
	uriPath := filepath.ToSlash(abs)
	if len(uriPath) >= 2 && uriPath[1] == ':' {
		uriPath = "/" + uriPath // A Windows drive is a URI path, not a host.
	}
	uri := url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=" + mode + "&_txlock=immediate" +
		"&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, fmt.Errorf("vecdb: open %s: %w", path, err)
	}
	if _, err := db.Exec(schema + textSchema); err != nil {
		db.Close()
		if !create && errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("vecdb: %s: %w", path, err)
	}
	d.conns[coll] = db
	if fi, err := os.Stat(path); err == nil {
		d.files[coll] = fi
	}
	return db, nil
}

// Reopens counts how often coll's handle was dropped because its index.db
// was deleted or replaced on disk. The file now open may hold any state, so
// a caller that sees the count change must resync the collection.
func (d *DB) Reopens(coll string) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.gen[coll]
}

// dim reads the dimension of coll; 0 when the collection does not exist.
func dim(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int, error) {
	var v string
	err := q.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='dim'").Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

// open returns the handle and dimension of an existing collection.
func (d *DB) open(ctx context.Context, coll string) (*sql.DB, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	db, err := d.conn(coll, false)
	if err != nil {
		return nil, 0, err
	}
	n, err := dim(ctx, db)
	if err != nil {
		return nil, 0, d.wrap(coll, err)
	}
	if n == 0 {
		return nil, 0, ErrNotFound
	}
	return db, n, nil
}

// readTx keeps metadata and points in one snapshot across a concurrent Drop.
func (d *DB) readTx(ctx context.Context, coll string) (*sql.Tx, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	db, err := d.conn(coll, false)
	if err != nil {
		return nil, 0, err
	}
	// modernc uses deferred BEGIN for ReadOnly, even with _txlock=immediate.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, d.wrap(coll, err)
	}
	n, err := dim(ctx, tx)
	if err != nil || n == 0 {
		tx.Rollback()
		if err != nil {
			return nil, 0, d.wrap(coll, err)
		}
		return nil, 0, ErrNotFound
	}
	return tx, n, nil
}

func (d *DB) wrap(coll string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("vecdb: %s: %w", d.Path(coll), err)
}

// Ensure creates coll when missing. When it exists with another dimension
// its points are dropped and recreated is true.
func (d *DB) Ensure(ctx context.Context, coll string, n int) (recreated bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if n <= 0 {
		return false, fmt.Errorf("vecdb: invalid dimension %d", n)
	}
	db, err := d.conn(coll, true)
	if err != nil {
		return false, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, d.wrap(coll, err)
	}
	defer tx.Rollback()
	old, err := dim(ctx, tx)
	if err != nil {
		return false, d.wrap(coll, err)
	}
	switch {
	case old == n:
		return false, nil
	case old != 0:
		if _, err := tx.ExecContext(ctx, "DELETE FROM fields; DELETE FROM points"); err != nil {
			return false, d.wrap(coll, err)
		}
		recreated = true
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES('dim', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", strconv.Itoa(n)); err != nil {
		return false, d.wrap(coll, err)
	}
	if err := tx.Commit(); err != nil {
		return false, d.wrap(coll, err)
	}
	if recreated {
		_ = shrink(ctx, db) // best effort: the pages are reused otherwise
	}
	return recreated, nil
}

// shrink gives the space of deleted rows back to the disk: SQLite keeps their
// pages in the file. Readers do not stop it and are not stopped. A VACUUM that
// fails (full disk, cancelled) leaves the data as it was, but may leave a large
// log behind, so the checkpoint runs either way.
// shortcut: needs up to twice the live size free for a moment and does not look first, check the free space when a user reports a full disk.
func shrink(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "VACUUM")
	checkpoint(ctx, db)
	return err
}

// checkpoint moves the log into index.db and empties it. PASSIVE copies without
// waiting; TRUNCATE then waits for the readers of old data, and gives up after
// 2 s: the next Shrink, or the last process to close the file, does it.
func checkpoint(ctx context.Context, db *sql.DB) {
	_, _ = db.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)")
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
}

const (
	shrinkMin   = 16 << 20       // bytes to win below which Shrink does nothing
	shrinkEvery = 24 * time.Hour // between two VACUUMs of one collection
)

// Shrink gives disk space back when more than half of coll's file, and at least
// shrinkMin, is free pages, or when the log is that large; otherwise it only
// reads three numbers. The time of a VACUUM is kept in the file before it
// starts, so one that fails or is killed is not repeated by every run or server
// start, and a disk too full for that note is left alone.
func (d *DB) Shrink(ctx context.Context, coll string) error {
	db, _, err := d.open(ctx, coll)
	if err != nil {
		return err
	}
	var pages, free, pageSize int64
	if err := db.QueryRowContext(ctx, "SELECT page_count, freelist_count, page_size FROM pragma_page_count, pragma_freelist_count, pragma_page_size").Scan(&pages, &free, &pageSize); err != nil {
		return d.wrap(coll, err)
	}
	if free*2 > pages && free*pageSize >= shrinkMin {
		var last int64
		if err := db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='vacuum'").Scan(&last); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return d.wrap(coll, err)
		}
		if time.Since(time.Unix(last, 0)).Abs() >= shrinkEvery { // Abs: a clock that was ahead
			if _, err := db.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES('vacuum', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
				return d.wrap(coll, err)
			}
			return d.wrap(coll, shrink(ctx, db))
		}
	}
	// A log grown under a long read, or a VACUUM not yet moved into index.db.
	size := func(path string) int64 {
		fi, err := os.Stat(path)
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	if max(size(d.Path(coll)+"-wal"), size(d.Path(coll))-pages*pageSize) >= shrinkMin {
		checkpoint(ctx, db)
	}
	return nil
}

// Exists reports whether coll exists. It never creates anything.
func (d *DB) Exists(ctx context.Context, coll string) (bool, error) {
	_, _, err := d.open(ctx, coll)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Dim returns the vector dimension of coll, ErrNotFound when it is missing.
func (d *DB) Dim(ctx context.Context, coll string) (int, error) {
	_, n, err := d.open(ctx, coll)
	return n, err
}

// Drop deletes every point of coll and the collection itself. The file
// stays (another process may hold it open; Windows cannot delete it then);
// Exists reports false afterwards. Missing collections are ErrNotFound.
func (d *DB) Drop(ctx context.Context, coll string) error {
	db, _, err := d.open(ctx, coll)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return d.wrap(coll, err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "DELETE FROM meta WHERE key='dim'")
	if err != nil {
		return d.wrap(coll, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound // dropped by another process meanwhile
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM fields; DELETE FROM points"); err != nil {
		return d.wrap(coll, err)
	}
	if err := tx.Commit(); err != nil {
		return d.wrap(coll, err)
	}
	_ = shrink(ctx, db) // best effort: the pages are reused otherwise
	return nil
}

// Close closes every open collection. The DB stays usable: a later call
// reopens what it needs.
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var errs []error
	for name, db := range d.conns {
		errs = append(errs, db.Close())
		delete(d.conns, name)
	}
	return errors.Join(errs...)
}
