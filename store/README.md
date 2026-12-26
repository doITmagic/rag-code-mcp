[RagCode](../README.md) › store

# store: the symbol store

`store` keeps the indexed symbols of a workspace and answers two questions
about them:

- **Search**: which symbols are closest to this vector?
- **SearchText**: which symbols hold these words?
- **Scroll**: which symbols match these exact fields?

A stored point is one [`parser.Symbol`](../parser/README.md) with its
embedding. The whole symbol is stored, and the fields the tools filter on are
indexed next to it. A lookup by name, file or call target therefore never has
to parse a file again.

Each workspace root has one **collection**. The `Store` interface has two
implementations. `SQLite` keeps the collections on disk and is what the server
uses. `Memory` is for tests.

## Where it sits

```mermaid
graph LR
    APP[internal/app] -->|NewSQLite| ST[store.Store]
    ENG[engine] -->|Search, SearchText, Scroll, CollectionExists, VectorSize| ST
    IDX[index] -->|EnsureCollection, CollectionExists, VectorSize, DeleteCollection,<br/>Upsert, DeleteByFile, ByFile, Scroll, Shrink| ST
    TOOLS[tools] -->|Filter, through the engine| ENG
    ST -->|SQLite| VDB[(vecdb)]
    ST -->|Memory| MEM[(maps in RAM)]
```

Only [index](../index/README.md) writes to the store. The [engine](../engine/README.md)
reads on behalf of the [tools](../tools/README.md).

## Files

| File | Contents |
|---|---|
| [`text.go`](text.go) | `SearchText`, and `Words`, which splits text and names into words |
| [`store.go`](store.go) | The `Store` interface, `Filter`, `Item`, `Hit`, `MaxScroll`, `ErrNotFound` |
| [`sqlite.go`](sqlite.go) | `SQLite`, `CollectionName`, and the mapping of symbols and filters to [vecdb](../vecdb/README.md) |
| [`memory.go`](memory.go) | `Memory` |

`TestStoreContract` in `store_test.go` runs the same checks on both
implementations. `zz_verify_test.go` adds the edge cases where they could
drift apart.

## Key types and functions

### `Store`

| Method | What a caller has to know |
|---|---|
| `EnsureCollection` | Creates the collection when it is missing. With another vector size it **deletes every point**, and returns `recreated` as `true`. |
| `CollectionExists`, `VectorSize` | Never create anything. |
| `DeleteCollection` | Returns `ErrNotFound` when the collection is missing. |
| `Shrink` | Gives the space of deleted points back to the disk when it is a large share of the file. Call it after a run, not after every delete. `Memory` has nothing to give back. |
| `Upsert` | Inserts or replaces by `Symbol.ID`. Every vector must have the size of the collection. |
| `DeleteByFile`, `ByFile` | Refuse an empty path, so that a missing value never means "every file". |
| `Search` | Best match first, equal scores ordered by id. With `limit <= 0` it returns nothing, not even an error for a missing collection. |
| `SearchText` | Best match first by BM25: rare words count more, and words of the name and path more than those of the signature, documentation and content. `Words` splits both sides, so `getUser` is found by `get`, `user` and `getUser`. An index written by a release without it has no words until the next run calls `EnsureCollection`, which takes them from the stored symbols without a new embedding. The in-memory store only counts words. |
| `Scroll` | Ordered by id, `Score` is 0. A negative limit means `MaxScroll`. |

Collection names mean nothing to the store. The engine derives them from the
root.

### `Item`, `Hit`

An `Item` is a symbol with its vector, to be written. A `Hit` is a symbol with
its score, as read back. `Score` is the cosine similarity.

### `Filter`

Every field that is set must match. A zero field is ignored.

| Field | Matches when |
|---|---|
| `IDs` | the symbol id is one of these |
| `Language`, `FilePath`, `Name`, `QualifiedName`, `Module` | the symbol's field is equal |
| `PathPrefix` | the file is in this directory or below it |
| `QualifiedSuffix` | the qualified name equals the value or ends with `.` and the value |
| `Kinds` | the symbol's kind is one of these |
| `TargetIDs` | any relation points to one of these symbol ids |
| `TargetQualifiedNames`, `TargetNames` | any relation has one of these target names |
| `TargetOwners` | any relation has a target owned by one of these normalized names, e.g. `pkg.Repo` for `pkg.Repo.save` |
| `AfterID` | the symbol id is greater |

- `PathPrefix` compares whole directories: `/w/mod` does not cover
  `/w/models/x.go`.
- `QualifiedSuffix` compares normalized names, in which `::`, `\`, `/` and
  `->` are all `.`, except inside a route path. It follows the rules of
  `parser.MatchQualified`. A value that normalizes to nothing, such as `::`,
  matches no symbol.
- `QualifiedName` is compared as it is, without normalizing.
- In a list field, an empty string is a value like any other.
  `TargetIDs: []string{""}` finds the symbols with an unresolved relation.

### `MaxScroll`

One `Scroll` returns at most 1000 hits. A page with exactly that many may be
incomplete. To read the next one, repeat the filter with `AfterID` set to the
id of the last hit. A caller that does not page has to tell its user that the
answer may be cut.

### `ErrNotFound`

The collection does not exist. Callers check `store.ErrNotFound` and never see
the error of `vecdb`.

### `CollectionName(root)`

Returns `ragcode-` and the first 16 hex digits of the SHA-1 of the cleaned
root. It does not resolve symlinks. The engine does that before it calls.

## The SQLite implementation

`NewSQLite(dir)` touches nothing on disk. Each collection becomes one file,
`<dir>/<collection>/index.db`, when `EnsureCollection` creates it. The server
passes `~/.ragcode/index` as `dir`.

A symbol is stored as JSON, plus the indexed fields that `Filter` needs.
`vecdb` can only compare exact values, so two of the lookups are prepared at
write time:

- `qn_suffixes` lists every suffix of the normalized name. `a.b.c` is stored
  as `a.b.c`, `b.c` and `c`. A route path such as `/static/app.js` counts as
  one segment, so no suffix starts inside it.
- `dir_parts` lists every directory above the file. `/w/pkg/x.go` is stored
  under `/w/pkg`, `/w` and `/`. On Windows the separator is `\`, in the stored
  directories and in the filter.

**If you add a field to `Filter`, change three places: `fields` and `cond` in
`sqlite.go`, and `matches` in `memory.go`.** Points already stored do not have
the new field until they are indexed again, so the change also needs a new
`Format` in [index](../index/README.md). That re-indexes every workspace of
every user. Check first whether an existing field can answer the question.

The order in `cond` matters for speed. `vecdb` looks up the first match in its
index and checks the others on what is left, so the fields that fit the fewest
symbols come first. Directory, kind and language fit many symbols and are
marked `Wide`. See [vecdb](../vecdb/README.md).

`Reopens` is not part of the interface. It counts how often an `index.db` was
found deleted or replaced on disk. With `auto_index` on, the engine queues a full
run when the count changes, because the new file may hold anything.

## The in-memory implementation

`Memory` is safe for concurrent use and scans every point on each call. It
follows the same rules as `SQLite`, but a test may notice these differences:

- `ByFile` returns the symbols in random order. `SQLite` orders them by id.
- `Reopens` does not exist.

## Example

```go
st := store.NewSQLite(filepath.Join(config.HomeDir(), "index"))
defer st.Close()

col := store.CollectionName("/home/me/project")
if _, err := st.EnsureCollection(ctx, col, len(vec)); err != nil {
    return err
}
err := st.Upsert(ctx, col, []store.Item{{Vector: vec, Symbol: sym}})

// Every symbol whose qualified name ends in "User.find", in any language.
hits, err := st.Scroll(ctx, col, store.Filter{QualifiedSuffix: "User.find"}, 20)

// Callers of a symbol.
callers, err := st.Scroll(ctx, col, store.Filter{TargetIDs: []string{sym.ID}}, store.MaxScroll)

// The 10 nearest methods in one directory.
near, err := st.Search(ctx, col, queryVec, store.Filter{
    PathPrefix: "/home/me/project/internal",
    Kinds:      []parser.Kind{parser.KindMethod},
}, 10)
```

## Testing

```bash
go test ./store/
go test -race ./store/   # needs CGO on most platforms
```

## See also

- [vecdb](../vecdb/README.md): the database under `SQLite`
- [parser](../parser/README.md): the `Symbol` that is stored
- [index](../index/README.md): writes the store
