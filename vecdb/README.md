[RagCode](../README.md) › vecdb

# vecdb: the embedded vector database

`vecdb` stores **collections** of **points** in SQLite files. A point has an
id, a vector, a payload of bytes and some keyword fields. The package answers
exact cosine searches, and lists points by their keyword fields.

It exists so that RagCode needs no database server. SQLite comes from
[`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) and the vector
function from `modernc.org/sqlite/vec`, which is sqlite-vec translated to Go.
Neither needs a C compiler, so the server builds with `CGO_ENABLED=0`.

The package imports nothing from this module and knows nothing about symbols
or workspaces. Keep it so: it could then move to its own repository unchanged.
[store](../store/README.md) gives the data its meaning.

## Where it sits

```mermaid
graph LR
    ENG[engine / index] --> ST[store.SQLite]
    ST -->|Ensure, Upsert, Delete, Search, SearchText, FillText, Scan, Points, Shrink, Drop| VDB[vecdb.DB]
    VDB --> F1[(~/.ragcode/index/ragcode-aaaa/index.db)]
    VDB --> F2[(~/.ragcode/index/ragcode-bbbb/index.db)]
```

`store.SQLite` is the only caller.

## Files

| File | Contents |
|---|---|
| [`doc.go`](doc.go) | Package documentation |
| [`vecdb.go`](vecdb.go) | `DB`, the schema, connections, and the life of a collection: `Ensure`, `Exists`, `Dim`, `Shrink`, `Drop` |
| [`query.go`](query.go) | Points and conditions: `Upsert`, `Delete`, `Search`, `Scan`, `Points` |
| [`text.go`](text.go) | The word index: `SearchText`, `FillText` |

`concurrency_test.go` hooks into the SQLite operations to force a given
interleaving of two callers. `vecdb_unix_test.go` has the `unix` build tag and
is skipped for root.

## On disk

```
<dir>/                 ~/.ragcode/index
└── <collection>/      ragcode-1a2b3c4d5e6f7a8b
    ├── index.db       the database
    ├── index.db-wal   SQLite write-ahead log
    └── index.db-shm   SQLite shared memory for the log
```

Only `Ensure` creates anything. The other files in a collection directory
belong to [index](../index/README.md) and [engine](../engine/README.md).

Reading needs write access too, because SQLite in WAL mode has to create the
`-wal` and `-shm` files even for a query. A search in a read-only directory
fails.

### Schema

```sql
CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE points(
    pk      INTEGER PRIMARY KEY,
    id      TEXT NOT NULL UNIQUE,
    payload BLOB NOT NULL,
    vector  BLOB NOT NULL,        -- little-endian float32
    zero    INTEGER NOT NULL      -- 1 for the zero vector, which cosine cannot score
);
CREATE TABLE fields(
    pk    INTEGER NOT NULL REFERENCES points(pk) ON DELETE CASCADE,
    name  TEXT NOT NULL,
    value TEXT NOT NULL
);
CREATE INDEX fields_lookup ON fields(name, value, pk);
CREATE INDEX fields_pk ON fields(pk);
CREATE VIRTUAL TABLE text USING fts5(title, body, content='', contentless_delete=1);  -- rowid = pk
```

`meta` holds the row `dim`, with the vector size. **A collection exists
exactly when that row exists.** A file without it counts as missing. A second
row, `vacuum`, appears when `Shrink` first compacts the file. It is the Unix
time of the last attempt.

`fields` has one row per value, so a field can hold several values for a
point.

## Key types and functions

### `DB`

`New(dir)` returns a `DB` and touches nothing on disk. A `DB` is safe for
concurrent use, and several processes may use the same directory. After
`Close` it stays usable, and the next call opens what it needs.

| Method | What a caller has to know |
|---|---|
| `Ensure` | Creates the collection. With another vector size it **deletes every point** and returns `recreated` as `true`. |
| `Drop` | Empties the collection and shrinks the file. A missing collection is `ErrNotFound`. The file itself stays, because Windows cannot delete one that another process holds open. |
| `Shrink` | Gives free space in the file back to the disk when there is a lot of it. See [Free space](#free-space). |
| `Upsert` | Inserts or replaces by id, in one transaction. The fields of a replaced point are replaced as well. |
| `Delete` | Refuses an empty condition, which would match everything. |
| `Search`, `SearchText`, `Scan` | With `limit <= 0` they return nothing and do not look at the collection, so a missing one is not reported. |
| `Points` | Returns vectors and payloads, but not the fields. It has no limit. |
| `FillText` | Adds the words of points that have none. Call it before relying on `SearchText` for a file an older release may have written. |
| `Reopens` | See [Transactions and WAL](#transactions-and-wal). |

### `Point`, `Match`, `Cond`, `Hit`

A `Cond` is a list of matches that must all be true. An empty `Cond` matches
every point. A `Match` is true when any value stored under `Field` is one of
`Values`. Without `Values` it matches nothing.

Two fields change what a `Match` does:

- `After` compares the point id instead, and the other fields are ignored. It
  gives the next page of a `Scan`.
- `Wide` says that the match fits a large share of the points, as a language
  does.

The order of the matches decides the speed. Those up to and including the
first that is not `Wide` are read from the `fields_lookup` index. The rest are
checked one by one on the points found so far. Put the match that fits the
fewest points first, and mark the broad ones `Wide`. When all of them are
broad, reading their lists is faster than checking point by point.

### `ErrNotFound`

The collection was never created or was dropped. `Exists` returns `false`
instead.

## Behaviour details

### Cosine search

The search is exact. It scores every point that passes the condition, and
there is no approximate index. A score of 1 means the same direction. A pair
with a zero vector scores 0.

The time grows with the number of points. For vectors of 768 dimensions,
`BenchmarkSearch15k` took 29 ms for all 15,000 points and 13 ms with a filter
on one field (2026-12-24, Linux, i9-14900K). At that rate 100,000 points take
about 0.2 s.

Windows can be much slower. A real index of 20,702 points (256 MB) took 520 ms
on Windows 11 with NTFS and Defender, and the first search after a boot took
20 s (2026-11-12). A search without a condition reads the whole `points`
table, through a page cache of only 2 MB.

`PRAGMA mmap_size` brought that search down to about 150 ms. It is not set,
because with a memory map an I/O error or a truncated file kills the process
instead of returning an error.

### Word search

`Upsert` puts the words of `Point.Title` and `Point.Text` into the FTS5 table
`text`, which keeps no copy of them. `SearchText` returns the points that hold
any of the words, or all of them, ordered by BM25 with the title weighing eight
times the text. It added 4% to the size of 14 indexes (1.9 GB), and a search
took 4 ms at the median (2026-12-26, Linux, i9-14900K).

Two triggers on `points` remove the words of a deleted or replaced point. They
also run when an older release, which does not know the table, writes the file.
`FillText` adds the words that are missing. For 31,797 points it took 3.3 s on
two cores.

### Size and dimension checks

`Upsert` and `Search` compare each vector with the stored size and fail with
`vecdb: vector size 3, collection "c" has 4`. `Upsert` does this inside its
write transaction, before it writes. Another process may have changed the size
just before, and one wrong vector rejects the whole batch.

### Transactions and WAL

| Setting | Effect |
|---|---|
| `journal_mode(WAL)` | Readers and the writer do not block each other. |
| `busy_timeout(10000)` | A writer waits up to 10 s for another one. |
| `synchronous(NORMAL)` | The usual setting for WAL. A process killed during a write leaves the last committed state. |
| `foreign_keys(1)` | Deleting a point deletes its fields. |
| `_txlock=immediate` | A write transaction takes the write lock when it begins. Without this it could fail later, when it upgrades its lock. |

Each collection keeps one open handle. Before a call uses it, `conn` checks
that `index.db` is still the file that was opened. If someone deleted or
replaced the file, the handle is closed and the file now on disk is opened. If
there is none, the collection is missing. Without this check, writes would go
to a deleted file that no other process sees.

`Reopens` counts these cases. The new file may hold any state, such as an old
copy restored by hand, so a caller that sees the count change has to bring the
collection up to date.

### Free space

SQLite does not return the space of deleted rows to the disk. It keeps their
pages in the file and reuses them. `Drop`, and an `Ensure` that changes the
size, therefore always run `VACUUM`. `Shrink` runs it when more than half of the
pages and at least 16 MiB are free. Otherwise it only reads a few numbers, which
takes well under a millisecond.

`VACUUM` copies the live rows into a temporary file and back through the log,
and a checkpoint then cuts `index.db`:

- **Time.** A file of 1.8 GB with 0.5 GB of live data took 2.4 s, and one of
  526 MB with 155 MB of live data took 0.8 s (2026-12-24, Linux, SSD).
- **Disk space.** It needs up to the live size in the temporary directory of the
  system and the same again next to `index.db`. On a full disk it fails, the
  data stays as it was and the space it took is free again.
- **Searches** go on during it, in this process and in others. A read that began
  before it keeps its old data, and `index.db` cannot be cut until that read
  ends. The checkpoint waits 2 s for it. After that the next `Shrink` or the last
  process to close the file does the work.
- **A cancelled context** stops it. The final copy into `index.db` cannot be
  stopped once it runs. A process killed in the middle leaves the last
  committed data.
- **Repeats.** `Shrink` runs `VACUUM` at most once in 24 hours per collection,
  also when it failed. It writes the time into `meta` before it starts.

The log, `index.db-wal`, normally stays at about 5 MB. A long read during many
writes makes it grow, and SQLite does not cut it afterwards. `Shrink` empties
it when it has reached 16 MiB.

### Snapshot reads across Drop

`Search`, `Scan` and `Points` read the vector size and the points in one
read-only transaction. If another process drops the collection meanwhile, the
read returns either the complete old data or `ErrNotFound`, never a part.

### Collection names and URI escaping

A name must not be empty, `.` or `..`, or contain `/`, `\`, `%` or a NUL byte.
It could otherwise lead out of the directory.

SQLite is opened with a `file:` URI. The path is escaped, so directories with
`#`, `?`, `%` or spaces work. A Windows drive needs a `/` in front, or it
would be read as a host name.

SQLite errors carry the path of the file.

### Contexts

A call with a cancelled context returns `ctx.Err()` without touching the
database, and context errors are never wrapped with the path. The first call
on a collection opens the file without the context, so it can wait out the
busy timeout even after a cancel.

## Example

```go
d := vecdb.New(t.TempDir())
defer d.Close()

if _, err := d.Ensure(ctx, "c", 3); err != nil {
    return err
}
err := d.Upsert(ctx, "c", []vecdb.Point{
    {ID: "a", Vector: []float32{1, 0, 0}, Payload: []byte(`{"name":"a"}`),
        Fields: map[string][]string{"kind": {"function"}, "dir_parts": {"/w/pkg", "/w", "/"}}},
    {ID: "b", Vector: []float32{0, 1, 0}, Fields: map[string][]string{"kind": {"method"}}},
})

hits, err := d.Search(ctx, "c", []float32{1, 0.1, 0},
    vecdb.Cond{{Field: "kind", Values: []string{"function", "method"}}}, 10)
```

## Testing

```bash
CGO_ENABLED=0 go test ./vecdb/
CGO_ENABLED=0 go test -run '^$' -bench BenchmarkSearch15k ./vecdb/
```

## See also

- [store](../store/README.md): the symbol store built on `vecdb`
- [index](../index/README.md): owns the other files in a collection directory
