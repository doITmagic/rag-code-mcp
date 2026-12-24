[RagCode](../README.md) › index

# Index Package

The `index` package runs the **indexing pipeline for one workspace root**:
walk the tree, apply the skip rules, parse every file into symbols, resolve
the relations between symbols across the whole workspace, embed the symbols
and upsert them into the vector store. It also keeps the per-file snapshot
(`state.json`) that makes later runs incremental, and the progress file
(`index_status.json`) that other processes read.

Nothing is written into the project for indexing: every file this package
owns lives under `~/.ragcode/index/<collection>/`.

## Objectives

- **Incremental runs**: only files whose mtime or size changed since the last
  run (or, for a file indexed within 2 s of its mtime, whose bytes changed)
  are parsed and embedded again.
- **Correct relations**: a caller keeps pointing at the right callee even when
  only the callee's file changed, moved or disappeared.
- **Bounded memory**: parsing is capped by source bytes in flight, and the
  symbols of the workspace are never all held at once.
- **Crash safety**: a run that is killed, cancelled or fails is detected on the
  next run, which widens to a full walk so the index is completed. A run
  cancelled or failed before it changed the index, or one that found nothing
  to do, leaves the previous status (and its counters) in
  `index_status.json`, with the branch of the run that found nothing to do;
  the caller still gets the run's own status.
- **One writer per root**: an exclusive file lock keeps two processes from
  indexing the same root at the same time.

---

## Where it sits

```mermaid
graph LR
    Engine[engine] -->|index.Run per queued job| Index[index]
    Tools[tools] -->|Walk, Skip, Secret, GitIgnored, IsLinkedWorktree, ReadStatus, LoadState, Running, WriteAtomic| Index
    Index --> Parser[parser]
    Index --> Embed[embed]
    Index --> Store[store]
    Index --> Config[internal/config]
    Store --> Vecdb[vecdb]
```

| Direction | Package | What for |
|-----------|---------|----------|
| Called by | [engine](../engine/README.md) | Runs `index.Run` for each queued job; uses `ReadStatus`, `IsLinkedWorktree`, `LinkedWorktreeOf`, `WriteAtomic`, `LockFile` (for `roots.json.lock`), `StateModel` (model check before a search), `ErrLocked`, `ErrHeadChanged`, `ErrTooManyFiles`. |
| Called by | [tools](../tools/README.md) | `Skip`/`Secret` before reading a file, `ReadStatus`/`Running` for server info, `WriteAtomic` for the update-check cache, `LoadState` for package exports; the fallback text search of `rag_search` walks with `IsLinkedWorktree`, `Skip` and `GitIgnored`. |
| Calls | [parser](../parser/README.md) | `parser.ForFile`, `parser.Analyze`, `parser.Normalize`, `parser.MatchQualified`, `parser.ReleaseParsers`. |
| Calls | [embed](../embed/README.md) | `Embedder.Embed`, `Dimension`, `Model`, and `embed.DocText` for the per-model document prefix. |
| Calls | [store](../store/README.md) | Collection lifecycle, `Upsert`, `DeleteByFile`, `ByFile` (kept vectors), `Scroll` (lookups), `CollectionName`. |
| Calls | [internal/config](../internal/config/README.md) | `config.HomeDir()` for the index directory. |
| External | `git` binary | `git rev-parse` for branch/HEAD, `git check-ignore` for `.gitignore` rules. |
| External | `golang.org/x/sync/semaphore` | The parse byte budget. |

---

## Files

| File | Contents |
|------|----------|
| `index.go` | Package doc, `ErrLocked`, `ErrHeadChanged`, `ErrTooManyFiles`, `Options`, `Status`, `ReadStatus`, `Run` and the whole run: scan, two-pass parse, `staleReferrers`, the name index and `resolve`, `embedUpsert`, `record`, progress ticks, `gitHead`, `embedText`. |
| `state.go` | `Entry`, `Format`, `State`, `LoadState`, `StateModel`, `State.Save`, `WriteAtomic`, and `readIndexFile` (the guarded reader for index files). |
| `walk.go` | Size and batch constants, `Walk`, `GitIgnored`, `IsLinkedWorktree`, `LinkedWorktreeOf`, `Skip`, `Secret`, the lockfile list and `readHead`. |
| `dir.go` | `Dir(root)`: the per-root index directory under the global home; `OwnHome` and `InOwnHome`: RagCode's own home, never indexed or watched. |
| `running.go` | `Running(root)`: non-blocking probe of the run lock; `LockFile(path)`: the same cross-process lock on any path (the engine uses it for `roots.json`). |
| `lock_unix.go` | `lock` on Unix: exclusive, non-blocking `flock`; returns `ErrLocked` when held. Build tag `unix`. |
| `lock_windows.go` | `lock` on Windows: exclusive, non-blocking `LockFileEx`; returns `ErrLocked` when held. Build tag `windows`. |
| `busy.go`, `busy_windows.go`, `busy_other.go` | `isBusy`, a var over `fileBusy` (tests fake it): a read error from a lock another process holds, Windows only; `false` elsewhere. |
| `lock_other.go` | `lock` elsewhere: a no-op. Build tag `!unix && !windows`. |

### Tests

| File | Covers |
|------|--------|
| `index_test.go` | The main suite, with a line-based fake analyzer and a hook embedder: full, incremental, delete, recreate, model and `Format` change, a symbol embedded whole up to the memory bound, `embedText` at the default bound, and another limit re-embedding everything (`TestRunEmbedTokens`), embed failure, parse failures and panics, cancel, `ErrHeadChanged`, relation resolution, `Skip`, `Walk`, `.gitignore`, linked worktrees, symlinks in `Files`, byte-budgeted upsert batches, empty collection with stale state, a crash between a recreate's state save and its drop, moved targets, also one with more callers than a lookup returns (`TestRunMovedTargetWithManyReferrers`), only changed texts embedded again (`TestRunEmbedsOnlyChangedTexts`), ignored files past a submodule that lost its `.git` (`TestGitIgnoredPastABrokenSubmodule`), vanished referrers, a file that changed between the two passes, deleted paths counted only when they were indexed, relation target kinds (`TestResolutionTargetKinds`) and inherited members through the owner's bases (`TestResolutionThroughBases`), in full and files runs, Go bases limited to embeddings (`TestResolutionThroughBasesGoEmbeddingOnly`), a run cancelled before it changed anything keeping the previous `done` status (`TestRunCancelledKeepsDoneStatus`), and a run with nothing to do keeping the last run's counters on disk (`TestRunWithoutChangesKeepsLastCounters`), and a model the embedder cannot serve leaving the old index and state untouched (`TestRunModelChangeUnavailableKeepsIndex`), the WARN for an unreadable directory (`TestWalkWarnsUnreadableDir`), RagCode's own home pruned (`TestWalkSkipsOwnHome`), a failed run that changed nothing keeping the last real counters under its error (`TestRunFailedUnchangedKeepsCounters`), a files run skipping a file inside a linked worktree (`TestRunFilesSkipsLinkedWorktree`), a run with nothing to do recording the current branch (`TestRunWithoutChangesRecordsBranch`), a run with nothing to do after one stopped by `ErrHeadChanged` keeping that run's counters (`TestRunAfterHeadChangedKeepsCounters`), and a file deleted between the scan and the parse purged, not counted as failed (`TestRunFileVanishedDuringRun`), and a full walk over `MaxFiles` refused before parsing, leaving no empty collection and keeping an existing index (`TestRunMaxFiles`), and a repository git refuses (a fake `git` answering `dubious ownership`, exit 128) reported once per run in the log and `Status.Warning`, cleared by the next run once git accepts it (`TestRunReportsGitRefusedRepository`). Its `TestMain` points `RAGCODE_HOME` at a temp dir. It also sets `TMPDIR`, `TMP` and `TEMP` to the symlink-resolved temp dir (macOS `/var` -> `/private/var`, Windows 8.3 short names), so `t.TempDir()` paths compare equal to the resolved paths the product returns. A run that fails while the points of a deleted file are purged leaves the files that referred to them queued for the next one (`TestRunFailureWhilePurgingKeepsCallersQueued`). |
| `busy_unix_test.go` | Build tag `unix`. A file whose read fails with an error classified busy (faked: mode 000) is failed, listed in `Busy`, keeps its old points, and sets `Status.Warning` on disk; the next run that reads it clears both. |
| `busy_windows_test.go` | Windows only. A file opened elsewhere with no sharing reads as busy (`fileBusy`), a missing file does not. |
| `js_object_members_test.go` | With the real JavaScript analyzer: `Obj.f()` through a default or named import of an object literal with a shorthand or `key: ident` member (`export default { getToken }`, `export const api = { read }`) resolves exactly to the function the member names. |
| `racy_test.go` | Racy clean: a file indexed within 2 s of its mtime and replaced by other bytes of the same size under the same mtime is re-indexed, in full and files runs; one whose bytes turned binary leaves the index; an old-mtime file replaced the same way is not opened and not seen (as in git); a racy file left untouched is read again until its mtime is past the window, then its hash is dropped and saved and it is no longer opened; a `state.json` without hashes loads and runs unchanged. `clock` is fixed by the tests. |
| `budget_test.go` | The parse byte budget is respected, and batches still resolve forward references. |
| `go_interface_test.go` | With the real Go analyzer: `r.Find()` on a parameter typed with a workspace interface resolves exactly to the interface's method, `rw.Read()` through an embedded workspace interface to the embedded one's; a call matched by name alone never takes an interface method (`x := newRepo(); x.Find()` stays unique to the implementation, `x.OnlyIface()` unresolved), in a full run and in a files run with the interface only in the store, and in a files run of a file with two interface methods of that name the implementation still comes from the store, also behind 400 interface methods of that name (more than the lookup's first page), in a files run of the caller and of the interfaces' file; a call through a field of an external type (`s.db.Exec()`, `db *sql.DB`) stays unresolved instead of binding by name to a workspace `Exec`, and through a field typed with a workspace interface embedding `io.Closer` it is exact for `Save` and unresolved for `Close`. |
| `go_value_use_test.go` | With the real Go analyzer, two files of one package: a method passed as `s.firmaJSON` (on a local `s := &server{}` and on the receiver) and a function passed as `handler` link exactly to their declarations in the other file, in a full run and from the store; a field read (also one named like a method of another type), a constant, a variable and `http.MethodGet` in the same positions leave no relation at all; a call on a parameter of an external type stays unresolved; a method promoted from an embedded external type (`s.T()` of `struct{ suite.Suite }`) does not fall back to a workspace method of its name, while an owner with workspace bases only still does. |
| `resolve_test.go` | A non-fresh run resolves more than 500 targets through the store; an html call to `window.f` resolves by name to the JavaScript global function `f` (never a variable, a method or module function of that name, a Go symbol, nor from a JS caller), in a full run and from the store; nor a symbol of a Go package or JS module called `window` (real Go, JavaScript and HTML analyzers); a JS `import { n }` of a default-exported declaration resolves by module and name, in a full run and from the store; with the real PHP analyzer, `$cart->items()` binds to the method `items`, not the wider property `$items`; `route('x')` binds to the route named `x` (exact, ambiguous for two, from the store, and after a files run gives an existing route that name, `TestResolveRouteNameToRoute`); a route handler naming a controller without that method is not linked by name to another controller's, while one the controller's base declares is (`TestResolveRouteHandlerNeverByName`). |
| `owners_test.go` | Files runs that must match a full run: both twins shifted by one line keep the caller on the first twin; with the real Python analyzer, `Repo.save()` loses its by-name link when class `Repo` is deleted and gains it when `Repo` is added, and `Child.save()` follows `Child` to its new base; with the real JavaScript analyzer, `Repo.save()` on a default-exported function `Repo` loses its by-name link when `repo.js` is deleted and gets it back when the file returns. |
| `cross_language_referrers_test.go` | Files runs that must match a full run for `html` and `docs` callers of JavaScript symbols (line analyzers for `.js`, `.fkh`, `.fkd`): removing one of two definitions of `f` turns `onclick`-style `window.f` and `util.f` callers from ambiguous to the remaining one; adding a second definition makes them ambiguous; a function that becomes a browser global, or stops being one, links or unlinks the `onclick` caller. |
| `twins_test.go` | Twins in one file resolve to the widest (then first) by qualified name and by name, in a full run and from the store; a qualified name in two files stays ambiguous; a wider twin added later re-resolves the unchanged caller in a files run; `..delta` resolves by name (unique, then ambiguous), never exact. |
| `resolve_files_test.go` | A files run sees the stored candidates too: a target ambiguous in a full run stays ambiguous by exact and suffix match; removing one of two candidates (file deleted, symbol edited away, or one of two same-named methods of one file) makes the unchanged caller unique. |
| `resolve_fix_test.go` | Name and qualified resolution stay within one language (html may cross), targets defined later, inherited-member fallback, an ambiguous `self.m()` made exact by a base method added in a later run, a files run after a failed run widens to a full walk, symlinked `.ragcode` directories and device files are refused, an exact suffix match (Python) turned ambiguous by a new symbol with that suffix, a PHP suffix match only `unique`, a Python suffix never cut inside a package (`json.dumps` vs `src.flask.json.dumps`). |
| `gdscript_test.go` | `extends "res://x.gd"` resolves to the script's class, named by `class_name` or after the file, in full and files runs; `super.run()` in a `class_name` hierarchy (`BaseTrigger.run`, defined in the base's base `Cutscene`) resolves exactly through the bases, also in a files run where the owner is only in the store; a scene node's attached script resolves to the script's class; a script added in a later incremental run re-resolves the unchanged `extends` and scene files that name it by path. |
| `prefix_test.go` | `Run` adds the model's document prefix before embedding. |
| `lock_unix_test.go` | A second run on a locked root gets `ErrLocked`. Build tag `unix`. |
| `lock_test.go` | Two holders of `index.lock` exclude each other, on every platform. |
| `notdir_test.go` | A file of a files run whose parent directory became a file is purged, not counted as failed. |
| `fifo_unix_test.go` | A binary file and a fifo in `Files` are skipped without blocking. Build tag `unix`. |
| `walk_ignored_linux_test.go` | `Walk` opens no file of a git-ignored directory (counted with inotify). Build tag `linux`. |
| `walk_unix_test.go` | `IsLinkedWorktree` refuses a `.git` that is a FIFO, device or oversized file. Build tag `linux`. |
| `zz_verify_test.go` | Verification tests: edge inputs, unreachable store, wrong vector count, pre-cancelled context, explicit files and directory rules, progress cadence, lock release, batch sizes and purge order, lookups stopping on a store error, no WARN for a lookup failed by a cancelled run (`TestLookupCancelledNoWarn`), repos without commits. |

---

## Key types and functions

### Options

```go
type Options struct {
    Root       string
    Collection string
    Store      store.Store
    Embedder   embed.Embedder
    Exclude    []string     // directory names pruned at any depth
    Files      []string     // nil = full walk; otherwise only these files are checked
    Deleted    []string     // files to purge from the index
    MaxFiles   int          // a full walk with more indexable files fails with ErrTooManyFiles; 0 = no limit
    EmbedTokens int         // the embedder's input limit in tokens; 0 = embed.DefaultTokens. A change re-embeds everything
    Recreate   bool         // drop the collection under the lock first
    Log        *slog.Logger // nil discards
    Progress   func(Status) // called at most every 500 ms, from the run goroutine
}
```

`Files == nil` means a full walk. A non-nil (even empty) `Files` makes a
"files run" that only checks the listed files plus `Deleted`.

### Status

The progress of a run, returned by `Run`, passed to `Progress` and persisted
to `index_status.json`:

| Field | Meaning |
|-------|---------|
| `Root`, `Branch` | Absolute root and the git branch at the start of the run. |
| `StartedAt`, `EndedAt` | Run times. |
| `Total` | Files to (re)index, including stale referrers added later. |
| `Done` | Files whose symbols are all in the store. |
| `Failed` | Files that did not parse. |
| `Deleted` | Files purged. |
| `Phase` | `scanning`, `parsing`, `embedding`, `done`, `failed`, or `interrupted` (cancelled). |
| `Error` | The error of a failed run. |
| `Recreated` | This run dropped the collection. |
| `Warning` | The run went on with less than asked: `git refused the repository (dubious ownership): .gitignore rules are not applied` (logged once per run as a WARN with the root), or `N file(s) locked by another process were not read (<first path>); their symbols may be out of date until they are indexed again` (joined with `; ` when both apply). |
| `Busy` | Not saved (`json:"-"`). The failed files whose read hit a lock another process holds (`isBusy`: Windows `ERROR_SHARING_VIOLATION` or `ERROR_LOCK_VIOLATION`, an antivirus scan, a sync client or a build tool holding the file; never on other systems). A files run keeps such a file's previous points, so the warning above says they may be stale; the engine retries these files (engine README, "Retry, backoff and lock retry"). |

### Functions

| Function | Purpose |
|----------|---------|
| `Run(ctx, Options) (Status, error)` | Index one root. The returned error is also in `Status.Error`. |
| `Walk(root, exclude)` | List indexable files, sorted. Used by `Run`. |
| `Skip(path, info, head)` | Why a file is left out, or `""` when indexed. |
| `Secret(path)` | Whether a file name marks credentials. |
| `IsLinkedWorktree(dir)` | Whether `dir` is a linked git worktree (pruned everywhere). |
| `LinkedWorktreeOf(root, path, known)` | The linked worktree below `root` that contains `path`, or `""`; `known` caches `IsLinkedWorktree` per directory (nil: no cache). Used by files runs and the watcher. |
| `Dir(root)` | `config.HomeDir()/index/<store.CollectionName(root)>`. |
| `OwnHome()`, `InOwnHome(path)` | The resolved global home, and whether a path lies inside it; `Walk` and the engine's watcher prune it. |
| `ReadStatus(root)` | The last persisted `Status`, `false` when missing or unreadable. |
| `LoadState(root)` | The persisted `State`; a missing file is an empty state. |
| `Running(root)` | Whether a run holds the lock right now. |
| `LockFile(path)` | Takes the same cross-process lock as `index.lock` on any path; returns `unlock`, or `ErrLocked` when held. |
| `StateModel(root)` | The embedding model recorded in `state.json`, `""` when there is none. |
| `GitIgnored(root, files)` | The subset of `files` git ignores (tracked files never are; a nested repository follows its own rules, and is left out whole when the repository around it ignores its directory). |
| `WriteAtomic(path, data)` | Temp file plus rename; also used by the engine for `roots.json` and `RAGCODE.md`. |
| `ErrLocked` | Another run holds `index.lock`. |
| `ErrHeadChanged` | Git HEAD moved during the run; the caller should queue a full run. |
| `ErrTooManyFiles` | A full walk found more indexable files than `Options.MaxFiles`; nothing was parsed or embedded. |
| `ErrNewerFormat` | `state.json` has a higher `Format` than this binary: the index was written by a newer RagCode (a server left running after an update). Nothing is changed, `index_status.json` included (the check comes before the run's first status write); the run fails until the server is restarted. |

### State and Format

```go
type Entry struct {
    ModTime int64    `json:"mtime"` // unix nanoseconds
    Size    int64    `json:"size"`
    IDs     []string `json:"ids,omitempty"`
    Hash    string   `json:"hash,omitempty"` // hex SHA-256 of the bytes indexed, only while the mtime is racy
}

type State struct {
    Model  string           `json:"model,omitempty"`  // embedding model of the points
    Format int              `json:"format,omitempty"` // Format of the points
    EmbedTokens int         `json:"embed_tokens,omitempty"` // token limit the points were embedded up to
    Files  map[string]Entry `json:"files"`            // absolute path -> entry
    Projects map[string]string `json:"projects"`      // project file -> what the parsers take from it (see "3. Scan")
}

const Format = 17
```

`Format` is the version of what parsers and the indexer store. It is bumped
when a change must reach files that did not change; a state with another
`Format` is re-indexed from scratch. Version 2: Go `Exported` means package
API, and calls through locals are not package calls. Version 3: Go types of
the same package declared in another file, Python function-local imports and
class-body calls. Version 4: JS root-absolute imports and TypeScript type
uses, Go blank vars keeping their relations, Python signatures stopping at the
def's colon. Version 5: JS methods of an object literal bound to a top-level
const. Version 6: JS aliased imports (tsconfig/jsconfig `paths`, Nuxt/Vite
`~/` and `@/` conventions), calls in top-level initializers and
`export default defineX(...)`; Go goimports-style import names; Python imports
under `if` / `try` / `with`; PHP parameter and return types; GDScript `super`
calls; the Blade end line; relation target kinds and inherited members.
Version 7: JS barrel re-exports followed and `<script setup>` top-level calls
owned by `default`; GDScript `class_name` bases; Go bases limited to embedded
types; a qualified-suffix match is `exact` and a name fallback `unique`.
Version 8: twins (one qualified name in one file) resolve as one target, and a
qualified name that normalizes to a bare name resolves by name; a
qualified-suffix match is `exact` only in Python and GDScript, `unique`
elsewhere. Version 9: JS `await f<T>()` calls, top-level `const`/`let` type
annotations as `uses_type`, one module per `.vue` with two scripts; GDScript
calls in property `set`/`get` bodies; a Go local named like the receiver
shadows it. Version 10: a JS package specifier named like a root file is the
module `node_modules/<specifier>`, never that file's module; a JS chained call
split over lines is on the line of its method name; a PHP class named with a
reserved word (`Object`) keeps its name; Python module-level assignments carry
the calls of their right-hand side. Version 11: a chained call split over
lines is on the line of its method name in PHP, Go and Python too; a Go
external test package (`p_test`) is its own module; an HTML void element
(`<input>`) spans its own tag only; calls in a JS top-level destructuring
declaration belong to the `<script setup>` component; a GDScript scene's
attached script resolves to the script's class; a Python qualified suffix is
never cut inside a package. Version 12: a JavaScript call through a member of an exported object
literal (`export default { f }`, `const api = { k: f }`) targets the
declaration that member names. Version 13: a Go function or method named as a
value (a handler passed, assigned or returned) is stored as a usage when it
links exactly to its declaration. Version 14: a `go.mod` module line with a tab
or a trailing comment gives the module path; a JS named import of a
declaration that is also the default export targets it; a JS re-exported
namespace import no longer fails its importers. Version 15: symbols with
one qualified name on one line of a file get distinct IDs; points carry
`rel_target_owner`; Go route registrations (Echo, Gin, Chi, net/http) are
`route` symbols with a relation to their handler; functions inside the IIFE
or ready callback of a classic browser script and `window.f` globals are
symbols, the browser globals flagged `global` in their metadata; inline html
handlers (reaching only those globals) and Vue template tags, handlers and
expressions are usages; Laravel routes carry group prefixes and their name and link to their handler, `route('x')` links to the route named `x`,
`view()` links to the Blade template, `X::class`, property types, relation
model strings and `$listen` are class usages, a call on a typed parameter or
property targets its class; a broken file keeps the declarations parsed
before the break; a route path is one segment of the normalized qualified
name (`qn_suffixes`). Version 16: a Go route path may name a string const declared
at the top of the same file, or `path.Join` of such consts and literals; a
Gin `Use(mw)` result is a router with its receiver's prefix; a chi sub-router
mounted in the same function gets the `Mount` path as its prefix, and a chi
prefix's trailing `/` is dropped before the path is joined; Go interface methods are method symbols (metadata `interface`) that a name-only match never takes, so a call through a parameter or local typed with a workspace interface links exactly to the interface's method; a Go call through a named field of a non-generic struct declared in the same file targets the field's declared type, so `s.repo.Find()` links to `Repo.Find` and `s.db.Exec()` on an external type is no longer bound by name.
Version 17: a symbol is embedded up to the embedder's token limit (8192 tokens
for the built-in model) instead of its first 2000 bytes.

---

## A run end to end

```mermaid
flowchart TD
    A[Run] --> B[mkdir Dir root, take index.lock]
    B -->|held| L[ErrLocked]
    B --> C{previous index_status.json<br/>phase != done?}
    C -->|yes| C1[Files = nil: widen to full walk]
    C -->|no| D
    C1 --> D[git rev-parse: branch + HEAD<br/>write status 'scanning']
    D --> E[LoadState state.json]
    E --> F{model, Format or<br/>embed token limit changed?}
    F --> E1{index matches: take the size<br/>of the stored collection?}
    E1 -->|no| E3[probe Embedder.Dimension]
    E1 -->|yes| H
    E3 -->|error| E2[fail: index and state untouched]
    E3 --> G{any change, or Recreate?}
    G -->|yes| G1[Recreate: save empty state,<br/>then DeleteCollection]
    G -->|no| H
    G1 --> H[EnsureCollection with the size]
    H --> I{collection new,<br/>recreated or empty?}
    I -->|yes| I1[fresh: empty state, Files = nil]
    I -->|no| J
    I1 --> J[scan: changed + gone files]
    J --> M[pass 1: parse changed files, keep names only]
    M --> N[staleReferrers: files outside the run<br/>whose relations go stale]
    N --> K0[queue those files in the state]
    K0 --> K[purge gone files]
    K --> N1[pass 1 for the stale referrers too]
    N1 --> O[build name index of the run]
    O --> P[pass 2, batch by batch of ~4 MiB source:<br/>parse, resolve, embed, upsert]
    P --> Q{HEAD still the same?}
    Q -->|no| R[ErrHeadChanged]
    Q -->|yes| S[phase done]
```

### 1. Lock and the previous run

`Run` resolves `Root` with `filepath.Abs`, creates `Dir(root)` and takes an
exclusive, non-blocking lock (`flock` on Unix, `LockFileEx` on Windows) on
`Dir(root)/index.lock`. If another process or run holds it, `Run` returns
`ErrLocked` without touching the status file. On other platforms the lock is
a no-op.

If the persisted status of the last run is not `done` (it failed, was
interrupted, or the process was killed mid-run), `Files` is reset to `nil`:
a files-only request is widened to a full walk, because the index is partial.
This is how a run **resumes after a kill**: the mtime/size diff then only
re-does the files that were not recorded.

### 2. Model, Format and recreate

The state's `Model`, `Format` and embed limit are compared first: they need no
embedder. Then the vector size is settled. When nothing changed, the state lists
files and the collection exists, the size is the one stored with the collection
(`Store.VectorSize`), and the embedder is not asked: a server restart on an
unchanged workspace does not load the model, and a run with a file to embed
starts it at its first `Embed`. In every other case (`Recreate`, a changed model,
`Format` or limit, an empty state, a missing collection, a store that cannot
tell the size) the embedder is probed for its dimension (`Embedder.Dimension`)
before anything is dropped. A model it cannot serve (a missing or broken model
file, an embedder that cannot start) fails the run here, before the state or the
collection change, so the index of the previous model survives.

The state's `Model` is compared with `Embedder.Model()`. Vectors of two
models must never share a collection, so a different model forces a
recreate, whatever the vector dimension. An index made with Ollama's
`embeddinggemma-2:270m` carries that name, while the built-in model is named
`embeddinggemma-2-Q8_0`, so the first run after upgrading re-embeds the
workspace. A non-empty state with another
`Format` forces one too.

On recreate the empty state is saved **before** the collection is dropped:
after a crash in between, a stale `state.json` would otherwise match every
file and no incremental run would re-embed them.

Then `EnsureCollection` creates the collection with that size
(when the collection exists with another vector size, the store drops and recreates it and reports `recreated`). The run is
**fresh** when the collection did not exist, was recreated, or holds no
points although the state lists some (an interrupted first run, a failed
recreate, a manual delete). When the collection holds points but the state
lists no file (a crash between a recreate's state save and its drop, an
unreadable `state.json`), the collection is dropped and the run is fresh too:
otherwise the points of files deleted or ignored meanwhile would stay
searchable forever. A collection that holds nothing although the state lists files is probed for the embedder's size before it is filled again. A fresh run starts from an empty state and walks
everything, since a files-only run on an empty store would leave a partial
index nothing ever completes. A fresh run also skips every store lookup.

### 3. Scan

- Full run (`Files == nil`): `Walk` lists the files; every state entry not
  seen on disk is **gone**. With `MaxFiles > 0` and more files listed than
  that, the run fails here with `ErrTooManyFiles` (the message gives the
  count and names `max_files`). When the collection was empty or just
  created (a first run, a recreate) it is deleted, so the workspace reads as
  not indexed instead of answering "no results"; an index that already holds
  points is kept as it is. A files run is not counted.
- Files run: each listed path is made absolute, checked with `os.Lstat`,
  filtered by `GitIgnored` and by `skipExplicit` (must lie under the root,
  outside hidden or excluded directories and linked worktrees, checked with
  `LinkedWorktreeOf` and a per-directory cache, and pass `Skip`). A listed file that
  fails these checks but is in the state is gone. Every `Deleted` path not
  seen is gone, even one the state never recorded, because an interrupted run
  may have left its points.
- A file is **changed** when it is not in the state or its mtime (ns) or size
  differs. Contents are not compared, with one exception, the "racy clean"
  rule git uses for its index: a file whose mtime was not at least 2 seconds
  older than the moment it was read for indexing (`parser.Racy`; 2 s covers
  FAT32's tick, ecryptfs keeps whole seconds of a set mtime) is recorded with
  `Hash`, the SHA-256 of the bytes indexed. Its stat could stay the same
  under different bytes: a same-size write in the same timestamp tick, or a
  tool that sets mtimes (`tar -x`, `cp -p`, `rsync -a`). A scan reads such a
  file and compares the hash: different is changed, the same is unchanged,
  and once the mtime is more than 2 s older than that read the hash is
  dropped and saved, so the file is not read again on later runs. The walk
  does not take a file with a hash as known text either, so its binary check
  opens it. Entries without a hash (every file indexed well after its last
  write, and every `state.json` written before hashes existed) are never
  opened. A same-stat replacement of a file whose mtime is old (`tar -x` of
  other content over an old file, same size, same mtime) is not seen, as in
  git; an edit through an editor always gives a new mtime.
- A full run also compares the project files (`ProjectLanguage`: `go.mod`,
  `tsconfig*.json`, `jsconfig.json`) with `State.Projects`: the module line of
  a `go.mod`, the content of the others. When one changed, appeared or went,
  every Go or JavaScript file under its directory is parsed again
  (`projectsChanged`): with another module line the packages that were not
  edited would keep their old import path, and no caller would find them. The
  texts that stay the same keep their vectors. A state written before
  `Projects` existed only records them.

Gone files are purged with `DeleteByFile` and removed from the state; their
symbol IDs are remembered for `staleReferrers`.

### 4. Two-pass parse

Parsing runs on 2 workers with at most 256 KiB of source being parsed at once
(a weighted semaphore), whatever the CPU count: tree-sitter needs hundreds of
times a file's size while it parses, and a laptop needs its CPU for the embedding model.
A panic in an analyzer is recovered and counted as a parse failure. The file
is `stat`ed before it is read, so a write in between leaves a newer mtime on
disk than in the state and the next run picks it up again. A file that grew
past 256 KiB since the walk is indexed as empty. A file that no longer exists
when it is parsed (git deleted it during a checkout or rebase, or its parent
directory became a file again: `not a directory`) is not a parse
failure: it is logged at debug level, left out of `Total`, and purged as gone
when that happens in pass 1 (see 7. for pass 2).

- **Pass 1** parses every changed file but keeps only `ID`, `QualifiedName`,
  `Name`, `Language`, `Kind`, `Module`, `Owner`, `FilePath`, `StartLine` and
  `EndLine` of each symbol, plus the
  `extends` / `implements` / `uses_type` targets of a class or interface:
  enough for `staleReferrers` and the name index.
- **Pass 2** parses again, in batches of about 4 MiB of source, and each batch
  is resolved, embedded and upserted before the next is parsed. The memory of
  a run does not grow with the size of the workspace.

When a full run ends, `parser.ReleaseParsers()` frees the parser buffers.

### 5. staleReferrers

Symbol IDs hash the start line, so a symbol that moves gets a new ID. Files
**outside** the run may hold relations whose target ID the run removes, or may
name a symbol the run adds (they hold no target ID, or a unique one the new
symbol makes ambiguous). `staleReferrers` finds those files so they are
re-parsed and re-resolved in the same run:

1. Collect the IDs that vanish: those of gone files, plus old IDs of re-parsed
   files that are no longer produced.
2. Look up the old points of files that gained an ID, to tell a symbol that
   only moved (same file and qualified name) from a truly new one. They are
   counted: one more symbol of a qualified name in a file than before (a new
   overload or accessor, a twin) is new, since it may become the target.
3. Query the store for points whose `TargetIDs` contain a vanished ID.
4. For each language, query for points targeting the new symbols'
   `TargetQualifiedNames`, and for points with a matching `TargetName` whose
   relation was resolved by name or not at all, or by a qualified suffix that
   a new symbol also has (`pkg.Svc` with a new `lib.pkg.Svc`: no longer unique),
   or is ambiguous with an owner (`self.Save()` that fell back to two unrelated
   `Save`: a new `Base.Save` on the owner's base makes it exact). For a new
   top-level class, also query points whose `extends` (or GDScript
   `uses_type`) `TargetQualifiedName` is its module: `extends
   "res://x/y.gd"` and a scene node's attached script name the script, and
   resolve takes its one top-level class.
   The `TargetName` lookups here and in step 5 keep referrers of the symbol's
   own language plus `html` and `docs` ones, which resolve into code of any
   language (`onclick="f()"` names a JavaScript `f`), as resolve does.
   A kept JavaScript function whose `global` metadata differs from its
   stored point (it became a browser global, or stopped being one) adds the
   `html` points with its `TargetName`. A Laravel route name (metadata
   `name`) whose route IDs the run changes (the old route points of deleted
   files and of the run's `.php` files against the new ones: a name given,
   dropped or moved) adds the points with a `route:<name>` relation to it
   (`TargetName` is the name).
5. Read the names of the vanished IDs; for a vanished candidate that is not
   still in its own file under the same qualified name (it only moved), query
   for points with that `TargetName` whose relation is ambiguous: one
   candidate fewer may make it unique. The same name left on
   another owner in that file (`Alpha.Close` after `Beta.Close` is deleted)
   or in another file of the run does not count as kept. The points of gone
   files are purged only after this step, so their names can still be read,
   and after the files outside the run it found are saved in the state as
   changed: a run that fails from here on leaves them to the next one, which
   could no longer find them once the old points are gone.
6. Twins: the kept IDs of a qualified name the re-parsed file holds more
   than once are looked up like vanished ones, since an edit may leave an ID
   on a twin that is no longer the chosen one (the lines shifted, or the
   other twin grew wider).
7. Owners: `X.m()` resolves through its owner `X` (by name when `X` exists
   without `m`, through `X`'s bases when it inherits `m`). For every symbol
   the run adds or removes, and for every class of a re-parsed file whose
   bases differ from its old point's, query for points with a relation whose
   `TargetOwners` holds the symbol's qualified name or one of its suffixes;
   for a function or method (a JavaScript function `Repo` with `Repo.save()`)
   only its full qualified name, which keeps the extra lookups at one per 500
   added or removed functions (measured: 20,000 renamed functions in 1,000
   files take 160 lookups instead of 120; every suffix would take 240). A
   caller naming a function owner by a short name keeps its old link until
   its own file changes.

Lookups are batched, 500 values per query, and read page by page
(`store.Filter.AfterID`) until the last hit, so a symbol with thousands of
referrers has all of them re-resolved. After one store error a warning is
logged and the remaining callers keep stale target IDs. A referrer that no longer exists
on disk is purged instead of parsed. Fresh runs skip this step.

### 6. Resolve

A name index of every symbol in the run maps normalized qualified names,
every dot-boundary suffix of them, and `(language, name)` pairs to IDs. For
each relation:

- With a `TargetQualifiedName`: an exact match (run and store candidates
  together, so a files run sees what a full run sees) is
  `ResolutionExact`. Otherwise a unique qualified-suffix match is taken:
  `ResolutionExact` in Python (`src/` layouts) and GDScript (the short
  `<Class>.m`), whose qualified names are legitimately written relative. In
  Python the cut-off part must be a source root, not a package: a candidate
  whose cut-off directory holds an `__init__.py` is dropped, so the stdlib
  `json.dumps` never matches `src.flask.json.dumps`;
  `ResolutionUnique` in every other language, where it is a guess (a PHP file
  without a namespace calling `Status::run()` of a global `\Status` would
  otherwise bind as exact to `HealthCheck\WP_CLI\Status::run`). If the owner (`a.b` of `a.b.m`,
  matched exactly or by suffix) does not define the member (inherited through
  a parent class, trait or embedded type), the bases the owner declares
  (one level; an owner in the store, not in this run, brings its stored
  bases, so a files run of the caller alone answers as a full run) are tried as `<base>.m`, exactly or by suffix
  (`ResolutionExact`). A base is the qualified name of an `extends`,
  `implements` or `uses_type` relation, or its bare name when it has none
  (GDScript `class_name Pickup extends BaseTrigger`). In Go only `extends` (an
  embedded type) counts: a named field's methods are not promoted. If no base
  has it and the owner exists, it falls back to the bare name
  (`ResolutionUnique`: only `unique` means matched by name), except for the
  handler relation of a `route` symbol: it names its controller, so a
  controller without that method (`'Backend\StatisticsController@uploadImage'`)
  leaves it unresolved instead of linking another controller's
  `uploadImage`; and except for a Go
  owner that embeds a type no workspace symbol matches (an external one,
  `struct{ suite.Suite }`): the member most likely comes from it, so the call
  stays unresolved instead of linking a testify `s.T()` to a workspace
  `CustomTime.T`. Bases of bases are not followed: their call resolves by
  name, when the name is unique. An `extends` whose target is a whole module (GDScript
  `extends "res://x/y.gd"`), or a GDScript `uses_type` of one (a scene node's
  attached script), takes that module's one top-level class
  (`ResolutionUnique`). In JavaScript, `m.n` with no match takes module `m`'s
  top-level symbol named `n`: a declaration both named and default-exported
  is qualified `m.default`, while `import { n }` names `m.n`. An `html`
  call to `window.f` (an inline `onclick="f()"` handler, see
  [web](../parser/web/README.md)) takes the JavaScript browser global named
  `f` (metadata `global`: a top-level function of a classic script or a
  `window.f` global, never a method nor a function of an ES module), by name
  (`ResolutionUnique`; ambiguous when several files define it), and only so:
  the qualified lookups are skipped, so a Go package or a JavaScript module
  called `window` holding an `f` never takes it. Likewise a PHP (or Blade)
  `route:x` (`route('x')`, see [php](../parser/php/README.md)) takes the
  Laravel routes whose metadata `name` is `x`, whatever their URI (the
  route's qualified name): `ResolutionExact` when one, ambiguous when
  several, none otherwise; the store is scrolled once per run for its named
  PHP routes, all of them. When the run
  itself holds two or more other callables named `f`, the store is not asked,
  so a global only in the store is missed.
- A `TargetQualifiedName` that normalizes to a bare name (`..delta`) has no
  qualifier: without an exact match it skips the suffix lookup and is matched
  by name (`ResolutionUnique` or ambiguous), so a name-only guess is never
  `exact`.
- Twins, the symbols sharing a qualified name in one file (TypeScript overload
  signatures and their implementation, getter/setter pairs, merged
  declarations, Python redefinitions), are one candidate in every lookup: the
  widest line span, then the lowest start line. The pick depends on that file
  only, so a full and a files run agree. The same qualified name in two files
  (Go build-tagged variants) stays ambiguous. A function or method and a
  symbol of another kind of one name (a PHP property `$items` and its method
  `items()`) are not twins: a call takes the method. A variable in another
  file than the function of its name (`var umask = syscall.Umask` beside a
  build-tagged `func umask`) stays a candidate, so that call is ambiguous.
- With only a `TargetName`: matched by `(language, name)`.
- Code never resolves into another language, by name or qualified name; only
  relations from `docs` and `html` (links, scripts, `onclick` handlers) cross
  into code on purpose.
- Only `imports` relations may target a template, scene node, doc chunk,
  route or hook; a `call` matched by name alone binds only to something
  callable, never a variable or constant (an exact match may: a variable can
  hold a function, unless a function or method is among the candidates, so
  `$cart->items()` takes the method `items`, not the property `$items`), and
  never a Go interface's method (metadata `interface`, kept from the store
  payload in a files run): a bare-name or owner-fallback match on an operand
  of unknown type (`x := f(); x.Find()`) stays with the concrete method, and a
  name only an interface declares stays unresolved (interface methods of
  the run sharing the name do not stop the store lookup, so a files run of
  their file still finds the one implementation in an unchanged file; the
  store is asked for 20 symbols of the name, and for all of them when that page is full and holds fewer than two a call may
  bind to, since interface methods, variables and the stale points of the
  run's own files could hide the implementation), while
  `r.Find()` with
  `r Repo` matches `<module>.Repo.Find` exactly, and a method of an embedded
  workspace interface through the owner's bases. So a Godot scene node sharing its class's qualified name
  does not make an `extends` ambiguous, and `->default(0)` does not bind to a
  Blade view named `default`.
- One ID sets `TargetID`; several set `ResolutionAmbiguous`.
- A value use (`Value`: a Go function or method named as a value, such as a
  handler passed to `mux.HandleFunc`) is kept only when it links
  `ResolutionExact` to a function or method; the suffix and bare-name
  fallbacks are skipped for it. Every other value use (unresolved,
  ambiguous, or linked to a variable, constant, type or field) is dropped
  from the symbol before the upsert: never a usage, never counted as an
  unresolved name, never stored. `unique` is not enough: a field read
  `c.Model` falls back to the bare name and would bind to a same-named method
  of another type. A dropped value use is not seen by `staleReferrers`, so a
  target added in a later files run links only when the registering file is
  re-indexed.

Store lookups take up to 20 hits, are cached per key, ignore points of files
in the run (stale until their upsert) and stop for the rest of the run after
one store error. There is no lookup cap here. A failed lookup (here or in
the referrer pass) is a WARN, except when the run was cancelled (the server
stopping): that run is interrupted and resumes on the next start.

### 7. Embed and upsert

Symbols are embedded 16 at a time and upserted in batches of 64 items or
8 MiB of `Content`, whichever comes first (a whole file can be one symbol).
Each embed text is `kind qualifiedName\nsignature\ndoc\ncontent`, cut on a rune
boundary only at a memory bound of 64 bytes per token of `Options.EmbedTokens`
(512 KiB for the default 8192 tokens; files over 256 KiB are never indexed, so
it bites only for a limit under 4096), then wrapped with `embed.DocText` for
the model. The bound is not a density estimate: a symbol under it goes whole
and the embedder cuts a text the model refuses by the token count the server
reports, so a symbol that fits the model's limit is embedded whole. What lies
beyond the limit is not in the vector; the stored `Content` is
whole either way.
A symbol whose embed text is already in the store under the same file keeps
its stored vector (`keptVectors`, by the SHA-256 of the text): in an edited
file only the symbols whose text changed are embedded, and a file re-resolved
because a target moved costs no embedding at all. A fresh or recreated
collection embeds everything.
Transport retries are the embedder's job; a vector count that does not match
the text count fails the run.

A file's old points are deleted right before its first new points land, and
the file is **recorded** in the state only once every one of its symbols is
in the store. A file with no symbols is purged and recorded at once. If a
file's IDs in pass 2 differ from pass 1 (a checkout in progress), the entry
keeps both sets of IDs and a zero mtime, so the next run re-parses it and sees
the pass-1 IDs vanish. A file that disappeared between the passes keeps its
pass-1 IDs in the state for the same reason.

### 8. Progress and the end of the run

`Progress` is called at most every 500 ms; `state.json` and
`index_status.json` are written at most every 2 s, and always when
parsing starts and when the run ends (the status alone is also written at
the start, in phase `scanning`). After the last batch, `Run` reads HEAD again; if it
moved, the run ends with `ErrHeadChanged` (the engine queues a full run). A
cancelled context ends with phase `interrupted`; any other error with
`failed`. A run cancelled before it changed the index (no file purged or
upserted, no recreate, not a fresh collection; typically the catch-up run of
a session that ends right away) returns `interrupted` to its caller but writes
the previous status back when that one was `done`, so the next session does
not report a complete index as interrupted. A run that found nothing to do
writes the previous counters back too, as `done` and with its own branch (a
`git checkout -b` that changes no file). A previous run stopped by
`ErrHeadChanged` counts as a previous `done` here: it changed the index, so
its counters are the last real ones. A run that fails before it changes the
index (embedder unavailable at catch-up, an unknown model) writes the previous counters
back under its own `failed` phase and error, and the next run with nothing to
do turns them into `done` again instead of showing 0/0. A failed run that did
change the index writes its own status.

---

## Walk and Skip rules

`Walk(root, exclude)` uses `filepath.WalkDir`, keeps going past unreadable
entries and returns a lexically sorted list. An unreadable directory is logged
as a WARN (`index: unreadable directory skipped, its files are not indexed`)
through the default logger, since its indexed files leave the index on that
run. A directory deleted while the walk runs (`fs.ErrNotExist`) is not
logged: it is gone, not unreadable, and its files leave the index silently.

Pruned directories, at any depth below the root:
- hidden directories (name starts with `.`), so `.git`, `.venv`, `.ragcode`;
- directories whose **name** is in `exclude` (`exclude_patterns`);
- linked git worktrees: a `.git` that is a small regular file (at most 4 KiB)
  of the form `gitdir: <path>`, where `<path>/commondir` exists. A submodule's
  gitdir has no `commondir`, so submodules are kept;
- RagCode's own home (`OwnHome`: `RAGCODE_HOME` or `~/.ragcode`, absolute and
  symlink-resolved), so a non-hidden `RAGCODE_HOME` inside a root never
  indexes its own state files. The engine's watcher skips it too, since every
  run writes there and would queue the next run. Files named in
  `Options.Files` under it are skipped the same way.

Files must have an analyzer (`parser.ForFile`) and pass `Skip`:

| Reason | Rule |
|--------|------|
| `not a regular file` | Symlinks, FIFOs, devices. FIFOs and devices are never opened. |
| `over 256 KiB` | Bundles and generated code; also tree-sitter memory. |
| `path is not valid UTF-8` | A name with bytes that are not UTF-8 (Unix allows them): the store keeps paths as JSON text and could not give the path back. |
| `minified` | `*.min.js`, `*.min.css`, `*.map`. |
| `lockfile` | `package-lock.json`, `yarn.lock`, `pnpm-lock.yaml`, `composer.lock`, `go.sum`, `cargo.lock`, `poetry.lock`. |
| `secret` | `Secret(path)`: `.env`, `.env.*`, `id_rsa*`, `.npmrc`, `.pypirc`, `.netrc`, `*.pem`, `*.key`, `*.p12`, `*.pfx`, and `credentials`/`secrets` with no extension or a data extension (`.json`, `.yaml`, `.yml`, `.toml`, `.ini`, `.xml`, `.properties`, `.conf`, `.cfg`, `.txt`). `credentials.go` is code and is kept. A secret inside an ordinarily named file is not caught. |
| `no analyzer` | No registered parser for the extension. |
| `binary` | A NUL byte in the first 8 KiB. `Walk` checks it last, after the `.gitignore` filter, so a file git ignores is listed but never opened (on Windows every open costs an antivirus scan, about 10 ms for a file not opened since boot). A run's full walk (`walk`) does not open either a file the state has with the same size and modification time and no `Hash`: it was text when it was indexed, so a catch-up with nothing changed opens no file. |

### .gitignore handling

After the walk, `GitIgnored` pipes the file list to
`git -C <repo> check-ignore --stdin -z`, so every `.gitignore` and the user's
excludes apply, and tracked files are
never ignored. A directory with its own `.git` below the root is a separate
repository and is checked against its own rules, not its parent's; when
the repository around it ignores that directory (`/php-app/` in the parent's
`.gitignore`, `php-app/legacy/.git`), every file in it is ignored. Files
outside any git work tree (or with no `git` installed) are never ignored.
Files runs apply the same check to the listed files. git stops at the first
path inside a submodule whose directory lost its `.git`, which would leave
every later path "not ignored": that submodule's files are taken out of the
list (they count as not ignored) and git is asked again.

A repository git refuses (exit 128, `detected dubious ownership`: the server
runs as another user than the owner, as with a WSL server run as root, a
sudo-cloned repository or a docker volume) fails every `check-ignore`, so no
`.gitignore` rule applies and ignored folders get indexed. The run detects it
on its `git rev-parse` of HEAD (run with `LC_ALL=C`, matched on git's
message), logs `index: git refused the repository (dubious ownership):
.gitignore rules are not applied` with the root once per run and saves it in
`Status.Warning`, which the tools show as `index.warning`. `safe.directory` is
never overridden: repository config can run programs, so the user decides
(`git config --global --add safe.directory <root>`, or run the server as the
owner). Only the root's repository is checked, not nested ones.

---

### Known limitations

- Only hidden directories are pruned; a hidden file with a source extension
  (`pkg/.hidden.py`) is indexed, with a qualified name such as
  `pkg..hidden.hidden_fn`.

## On-disk layout

All under `config.HomeDir()`: `$RAGCODE_HOME` or `~/.ragcode`.

```text
~/.ragcode/
└── index/
    └── ragcode-<16 hex of sha1(root)>/   # Dir(root), one per workspace root
        ├── index.db             # the vector store (store.SQLite via vecdb)
        ├── index.db-wal, -shm   # SQLite WAL files
        ├── state.json           # State: model, format, per-file entries
        ├── index_status.json    # Status of the current or last run
        ├── index.lock           # flock target for one run at a time
        └── watch.lock           # flock held by the watching server (engine)
```

`index.db` is written by [store](../store/README.md) /
[vecdb](../vecdb/README.md); `watch.lock` by the
[engine](../engine/README.md) (`LockFile`); the other three files belong to
this package.
`state.json` and `index_status.json` are written with `WriteAtomic` (temp
file in the same directory, `chmod 0644`, rename), so readers never see a
truncated file and a symlink at the path is replaced, not followed. They are
read with `readIndexFile`, which refuses a parent that is not a real
directory, anything that is not a regular file, and files over 1 GiB.

---

## Configuration

The package takes no config struct; the [engine](../engine/README.md) maps
these keys from [internal/config](../internal/config/README.md) into `Options`:

| Key | Effect here |
|-----|-------------|
| `exclude_patterns` | `Options.Exclude`: directory names pruned at any depth. |
| `max_files` | `Options.MaxFiles`: the limit of indexable files of a full walk (default `20000`, `0` = none). |
| `embed_max_tokens` | `Options.EmbedTokens`: how much of a symbol is embedded (default `8192`). The state records it (`embed_tokens`); a run with another value drops the collection and re-embeds every file, like a model change. |
| `embed_model` | Through the embedder's `Model()` (the file name without `.gguf` plus a fingerprint of the file, or the built-in name); a change recreates the collection. |
| `RAGCODE_HOME` (env) | Moves `Dir(root)` with the rest of the home. |

---

## Testing

```bash
go test ./index/
go test -race ./index/
```

No build tags are needed to run the suite; `lock_unix_test.go` and
`fifo_unix_test.go` only build on Unix and `walk_unix_test.go` and `walk_ignored_linux_test.go` only on Linux. The tests use `store.NewMemory()`
and `embed.Fake`, need the `git` binary, and never touch the real
`~/.ragcode` (`TestMain` sets `RAGCODE_HOME` to a temp directory).

---

## See also

- [engine](../engine/README.md): queues and retries runs, watches files.
- [parser](../parser/README.md): the analyzers that produce symbols and relations.
- [embed](../embed/README.md): the embedder and the document prefixes.
- [store](../store/README.md) and [vecdb](../vecdb/README.md): where points live.
- [tools](../tools/README.md): `rag_index_workspace` and the readers of the status.
