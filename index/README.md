[RagCode](../README.md) › index

# Index Package

`index` runs the indexing pipeline for one workspace root. It walks the tree,
applies the skip rules, parses files into symbols, resolves the relations
between those symbols, embeds them and writes them to the store.

It also keeps two files per root: `state.json`, a snapshot of every indexed
file that makes later runs incremental, and `index_status.json`, the progress
that other processes read. The package writes nothing into the project. Its files
live under `~/.ragcode/index/<collection>/`.

## Objectives

- Parse only what changed, and embed only symbols whose text changed.
- Keep relations correct across files. When a callee moves, disappears or gets
  a rival of the same name, its callers are resolved again even if their own
  files did not change.
- Bound memory. Names and metadata are held for the whole run, symbol bodies one
  batch at a time.
- Survive a kill. The next run notices that the previous one did not finish and
  completes the index.
- Allow one run per root at a time, across processes.

## Where it sits

```mermaid
graph LR
    Engine[engine] -->|Run, one per queued job| Index[index]
    Tools[tools] -->|Skip, Secret, GitIgnored,<br/>ReadStatus, LoadState| Index
    Llama[internal/llama] -->|LockFile| Index
    Update[internal/update] -->|LockFile, WriteAtomic| Index
    Index --> Parser[parser]
    Index --> Embed[embed]
    Index --> Store[store]
    Index --> Config[internal/config]
```

- [engine](../engine/README.md) is the only caller of `Run`. It also reads the
  status, and its watcher uses the same directory rules as the walk
  (`IsLinkedWorktree`, `InOwnHome`).
- [tools](../tools/README.md) checks a file with `Skip` and `Secret` before
  showing it, and reads the status and the state. The text search that
  `rag_search` falls back to follows the same skip rules.
- [internal/llama](../internal/llama/README.md) borrows the file lock.
  [internal/update](../internal/update/README.md) and the engine borrow the lock
  and the atomic write.
- The package runs the `git` binary for the branch, HEAD and the ignore rules.

## Files

| File | Contents |
|------|----------|
| `index.go` | `Run` and all its steps, `Options`, `Status`, the errors. |
| `state.go` | `State`, `Format`, and reading and writing the index files. |
| `walk.go` | The walk, the skip rules, `.gitignore`, linked worktrees, project files. |
| `dir.go` | Where a root's index lives, and RagCode's own home. |
| `running.go` | `Running` and `LockFile`, over the lock below. |
| `lock_unix.go`, `lock_windows.go`, `lock_other.go` | The lock: `flock`, `LockFileEx`, and a no-op elsewhere. |
| `busy.go`, `busy_windows.go`, `busy_other.go` | Recognise a read that failed because another process locked the file. Only Windows has such locks. |

### Tests

`index_test.go` holds the main suite, the line-based fake analyzer and the
`env` helper that the other files use. These names do not say what they cover:

| File | Covers |
|------|--------|
| `budget_test.go` | The limit on source bytes parsed at once, source files over 256 KiB, and what a run may hold in memory during the name pass and while it embeds. |
| `probe_test.go` | When a run may, and may not, start the embedder to ask for the vector size. |
| `racy_test.go` | Files rewritten with the same size and mtime. |
| `twins_test.go` | Several symbols with one qualified name in one file. |
| `owners_test.go`, `cross_language_referrers_test.go`, `resolve_files_test.go` | A files run must resolve the same as a full run. |
| `zz_verify_test.go` | Edge inputs, store failures, cancellation, batch sizes. |

## Key types and functions

### Options

`Options` in `index.go` documents each field. `Files` decides the kind of run:

- `nil` means a full run: walk the tree and purge what is gone.
- A non-nil slice, even an empty one, means a files run. Only these files are
  checked, and the paths in `Deleted` are purged.

A files run is only a request. `Run` widens it to a full run when the index is
missing, empty or incomplete, or has to be rebuilt.

### Status

`Run` returns a `Status`, passes it to `Options.Progress` and saves it in
`index_status.json`.

| Field | Meaning |
|-------|---------|
| `Total` | Files to index, including the callers added by [staleReferrers](#5-stalereferrers). |
| `Done` | Files whose symbols are all in the store. |
| `Failed` | Files that could not be read or parsed. |
| `Deleted` | Files purged from the index. |
| `Phase` | `scanning`, `parsing`, `embedding`, `done`, `failed`, or `interrupted` when the context was cancelled. |
| `Error` | The error of a run that ended `failed` or `interrupted`. |
| `Refused` | The `ErrTooManyFiles` message of the last full run. Files runs keep it; a full run that gets through clears it. |
| `Recreated` | This run dropped the collection. |
| `Complete` | Only while the run is in progress: the run before it ended as `done` and the index is kept, so only files changed since then can be missing or out of date. |
| `Warning` | The run went on, but git refused the repository or some files were locked. |
| `Busy` | The failed files that another process held locked. Not saved to disk; the engine retries them. |

A file that fails does not fail the run, which still ends `done`. The file keeps
its previous symbols in the store and its old state entry, so every later full
run tries it again. For locked files, `Warning` says that their symbols may be
out of date.

### Functions

The doc comments cover the rest. These have a contract that is easy to miss:

| Function | Watch out for |
|----------|---------------|
| `Skip(path, info, head)` | With a `nil` head it cannot detect a binary file of up to 256 KiB. A larger source file it opens itself to read the head. |
| `GitIgnored(root, files)` | Files outside a git work tree are never ignored. |
| `LoadState(root)` | A missing file is an empty state and no error. A corrupt one gives an empty state and the error. |
| `Running(root)` | Always `false` where the lock is a no-op. |
| `LockFile(path)` | Does not wait. Returns `ErrLocked` when the lock is held. |
| `WriteAtomic(path, data)` | Creates the parent directory and replaces a symlink at `path` instead of following it. |

`Run` returns these errors for the caller to act on:

| Error | Meaning |
|-------|---------|
| `ErrLocked` | Another run holds `index.lock`. The files on disk are not touched. |
| `ErrNewerFormat` | A newer RagCode wrote this index. The files on disk are not touched, and only a restart into the installed version helps. |
| `ErrTooManyFiles` | A full walk found more than `Options.MaxFiles` indexable files. Nothing was parsed. |
| `ErrHeadChanged` | Git HEAD moved during the run. The caller should queue a full run. |

### State and Format

`state.json` maps each absolute path to the mtime, the size and the symbol IDs
it was indexed with. It also records what the vectors depend on: the model, the
embed token limit and `Format`.

`Format` is the version of what the parsers and the indexer store, now 17. Bump
it when a change must also reach files that did not change, and add a line to the
history in the comment above the constant. A bump makes every user re-embed
every workspace, because a state with an older `Format` is indexed from scratch.

Without a bump, an improved parser reaches only the files that change and those
that failed, which every run tries again. A file that an older parser read in
part counts as indexed and keeps its missing symbols until it changes or the
index is recreated (`rag_index_workspace` with `mode: "recreate"` and `force: true`).

A state with a higher `Format` is refused with `ErrNewerFormat`. This happens
when an old server keeps running after an update. If it rebuilt the index in its
own format, the old and the new server would undo each other's work at every
change.

## A run end to end

```mermaid
flowchart TD
    A[Run] --> B[take index.lock]
    B -->|held| L[ErrLocked]
    B --> C[read the previous status<br/>not done: widen to a full run]
    C --> D[load state.json]
    D -->|higher Format| N[ErrNewerFormat]
    D --> E[read branch and HEAD<br/>write status 'scanning']
    E --> F{state and collection<br/>match the embedder?}
    F -->|yes| G[take the stored vector size]
    F -->|no| H[ask the embedder for the size]
    H -->|error| X[fail, old index untouched]
    H --> R[if recreating: save an empty state,<br/>then drop the collection]
    G --> I[EnsureCollection<br/>new or empty: start fresh with a full run]
    R --> I
    I --> J[scan: changed and gone files]
    J --> K[pass 1: parse changed files, keep names]
    K --> M[staleReferrers: other files<br/>whose relations go stale]
    M --> O[mark those files as changed in the state,<br/>purge the gone files, run pass 1 on the marked ones]
    O --> P[pass 2, in batches of about 1 MiB of source:<br/>parse, resolve, embed, upsert]
    P --> Q{HEAD unchanged?}
    Q -->|no| S[ErrHeadChanged]
    Q -->|yes| T[done] --> U[Shrink: give free<br/>disk space back]
```

### 1. Lock and the previous run

The run takes an exclusive lock on `index.lock` without waiting. On systems with
neither `flock` nor `LockFileEx` the lock does nothing. That is safe, since two
runs over one root produce the same points.

If the last saved phase is not `done`, the index may be partial, so a files run
is widened to a full one. This is how a killed run resumes: the files it had
recorded are unchanged and only the rest is indexed. The exception is a full run
refused for `MaxFiles`, since the walk would be refused again: the files run
indexes its files, returns no error and leaves `Phase` `failed` with the refusal
in `Error`.

### 2. Model, Format and recreate

One collection must hold one kind of vector. The run drops the collection and
embeds everything again when `Options.Recreate` is set, or when any of these
differs from the state:

- the embedding model, even if the new one has the same vector size;
- `Format`;
- the embed token limit, because the vector of the first part of a symbol is not
  the vector of the whole symbol.

The run then needs the vector size. If the state matches and lists files, and
the collection exists, it uses the stored size. This is why a restart on an
unchanged workspace does not load the model. In every other case it asks the embedder, and it does
so before dropping anything. A model that cannot start therefore leaves the old
index as it was.

A recreate saves the empty state first and drops the collection second. A crash in
between then never leaves a state that lists files the store no longer has.

`EnsureCollection` creates the collection, or replaces one whose vector size
differs. The run is fresh when the collection is new, was replaced, or is empty.
The one exception is a state that lists only files without symbols, where an empty
collection is correct.

The opposite can happen too: the store has points but the state lists no file, for
example because `state.json` was unreadable. The collection is then dropped and
the run is fresh. Otherwise the symbols of files deleted in the meantime would
stay searchable forever.

A fresh run starts with an empty state, walks everything and skips the store
lookups of steps 5 to 7.

### 3. Scan

A file is changed when the state does not have it, or has another mtime or size.
Contents are normally not compared.

The exception is a file read within 2 seconds of its mtime. A second
write in the same timestamp tick could leave the same mtime and size, so the
state also keeps a hash of the bytes. Later runs read such a file and compare.
Once the mtime is old enough the hash is dropped and the file is no longer
opened. Git calls such files "racily clean" and compares their contents too.

A full run purges every state entry that the walk did not list. It also compares
the project files with `State.Projects`. When the key of one changes, or such a
file appears or goes, every Go or JavaScript file below it is parsed again.
Without this, files nobody edited would keep symbols and links under the old
import path.

| Project file | Its key |
|---|---|
| `go.mod` | the module line |
| `tsconfig*.json`, `jsconfig.json` | the whole content |
| `package.json` or `pnpm-workspace.yaml` that declares a workspace | the names, directories and entry points of all its packages |
| any other `package.json` | none |

A new version or dependency in a `package.json` therefore parses nothing again.
The first full run over an index that has no key yet for such a monorepo parses
its JavaScript files once. Only the symbols that this version reads differently
are embedded again.

If the walk finds more than `MaxFiles` files, the run stops with
`ErrTooManyFiles`. A collection that was just created or empty is deleted, so
the workspace reads as not indexed and not as an index without results. An
existing index is kept.

A files run applies the rules of the walk to each listed path. It does not count
files against `MaxFiles` and does not look at project files or at files newly
matched by a `.gitignore`. Those need a full run. A path in `Deleted` is purged
even if the state does not know it, since an interrupted run may have left its
points behind.

### 4. Two-pass parse

Relations can point to any file, so all names must be known before the first one
is resolved. Keeping every parsed symbol would make memory grow with the
workspace. The run parses twice instead:

- Pass 1 parses all changed files and keeps the names, places and metadata of
  the symbols, plus the bases of classes and interfaces. The rest of a file is
  dropped as soon as that file is parsed.
- Pass 2 parses again in batches of about 1 MiB of source. Each batch is
  resolved, embedded and stored before the next one is parsed.

Two workers parse, with at most 64 KiB of source in progress between them. A
larger file is parsed alone. The JavaScript and Python analyzers also parse
modules that a file imports, one at a time
([`ParseImported`](../parser/README.md#tree-sitter-helpers-tsgo)), so at most one
such module is parsed next to the file that needs it. Tree-sitter needs from a
hundred to a thousand times the size of a file while it parses (Go files do not
go through it), and a laptop needs its CPU for the embedding model. A panic in
an analyzer counts as a failure of that file.

On a computer without a GPU the embedding takes minutes to hours and the parsing
seconds. So the run drops the parsers and grammars before it embeds a batch
(`parser.ReleaseParsers`), and calls `debug.FreeOSMemory` then and every 10
seconds while it embeds.

Files can change while the run works:

- `parseOne` calls `Lstat` before it reads. If a write lands in between, the
  state holds the older mtime and the next run picks the file up again.
- A file deleted before pass 1 reaches it is purged and is not a failure. This is
  common during a checkout.
- A file that grew past its size limit since the walk is recorded without symbols.
- If pass 2 finds other IDs than pass 1, or finds the file gone, the state also
  keeps the pass 1 IDs and gets a zero mtime. Callers may already point at those IDs, and
  the next run has to see them vanish.

Every run releases the parsers when it ends.

### 5. staleReferrers

A symbol ID is a hash that includes the start line, so adding a line at the top
of a file gives every symbol below it a new ID. Files outside the run then point at IDs that no
longer exist. A new symbol can also become the target of a call that had none, or
make a unique match ambiguous.

`staleReferrers` finds the files whose relations the run may change, and `Run`
parses and resolves them too. The result must be the same as after a full run.
It looks for callers affected by:

- an ID that vanished;
- an added symbol, matched by qualified name, or by name where the old link was
  a guess or missing. An extra symbol with an existing qualified name in a file
  counts as added, but a symbol that only moved does not;
- a removed symbol that was one of several candidates, since the link may now be
  unique;
- a file that holds several symbols of one qualified name, because an edit can
  change which of them is chosen (see twins in [Resolve](#6-resolve));
- an owner that was added or removed, or whose bases changed, because
  `X.m()` is resolved through `X`;
- a new top-level class in a GDScript file, which other scripts and scenes name
  by path;
- a JavaScript function that became a browser global or stopped being one, for
  inline HTML handlers;
- a Laravel route name that was given, dropped or moved.

If you add a way to resolve a target in `resolve`, add the matching lookup here.
Otherwise files runs and full runs will disagree.

The found files get a zero mtime in the state, which is saved before the gone
files are purged. Once the old points are deleted nothing names their callers any
more, so a run that dies later could not find them again.

Lookups go 500 values at a time and read every page. After one store error the
run logs a WARN and stops looking, and the remaining callers keep stale targets.

### 6. Resolve

`resolve` fills `TargetID` and `Resolution` on each relation. Candidates come
from the run and from the store together. Points in the store that belong to
files of the run are ignored, because they are about to be replaced.

What the [parser](../parser/README.md) knew about the target decides the order.
The first step that finds a candidate wins:

| Step | Applies to | Result |
|------|------------|--------|
| 1. Same qualified name | Every relation with a `TargetQualifiedName` | `exact` |
| 1b. Same name in the declaration file | JavaScript: `decl.T` is `decl.d.T` when only `decl.d.ts` declares `T` | `exact` |
| 2. Qualified name ends with the target | Same | `exact` in Python and GDScript, `unique` elsewhere |
| 3. The one top-level class of the module | `extends` of a whole module, or the script attached to a GDScript scene node . GDScript inner classes (metadata `gd=inner`) do not count | `exact` |
| 4. Top-level symbol of that name in the module | JavaScript, for `import { n }` of a declaration that is also the default export | `exact` |
| 5. Member of a base of the owner | `X.m()` where `X` inherits `m` | `exact` |
| 6. Name only | The owner exists but neither it nor its own bases declare the member, or the parser gave no qualified name | `unique` |

More than one candidate at the winning step gives `ambiguous` and no
`TargetID`.

A suffix is not equally trustworthy in every language. Python `src/` layouts and
short GDScript class names are legitimately written relative to some root. In
other languages a suffix is a guess: a PHP call to `Status::run()` of a global
class would match `HealthCheck\WP_CLI\Status::run`. In Python the part cut off
must not be a package, or `json.dumps` would match `src.flask.json.dumps`.

In step 5 only the bases the owner declares itself are tried, not the bases of
those. In Go only embedded types count, since a named field's methods are not
promoted.

The name is not always tried. If the owner is unknown, the target is most
likely in a dependency and stays unresolved. The same goes for a Go owner that
embeds an external type: `s.T()` on a testify suite must not link to a workspace
method called `T`. A route handler names its controller, so a missing method is
never looked up in another controller. A target such as `..delta`, which has no
qualifier left after normalizing, goes from step 1 to its name.

The relation also limits what it may point at:

- Code never links to another language. Relations from `html` and `docs` do, on
  purpose. Their `imports` relations name a file, not a symbol, and stay without
  a `TargetID`.
- Only `imports` relations may target a template, scene node, doc chunk, route or
  hook. Otherwise `->default(0)` could link to a Blade view named `default`.
- A call matched by name alone never binds to a variable, a constant or a Go
  interface's method. An exact match may name a variable, because it can hold a
  function. If a function or method of that name is in the same file, it wins
  over the variable, so `$cart->items()` takes the method and not the property.

Several symbols can share a qualified name in one file: overloads, getter and
setter pairs, Python redefinitions. The code calls them twins. They count as one
candidate. The one spanning the most lines wins, then the first. The same name
in two files stays ambiguous, for example in Go files with different build tags.

Two targets have their own rule. `window.f` from an inline HTML handler links by
name, and only to a JavaScript browser global (see
[web](../parser/web/README.md)). `route:x` from PHP or Blade links to the
Laravel route named `x`, whatever its URI, and is `exact` when one route has the
name (see [php](../parser/php/README.md)).

The Go analyzer cannot tell a function passed as a value from a variable or
field read, so it reports both with `Value` set. Only one that links `exact` to
a function or method is kept. All others are dropped before storing, because a
field read `c.Model` would otherwise link by name to some method `Model`.

After one failed store lookup the run asks no more. Targets that only the store
has then stay unresolved until their caller is indexed again. The failure is a
WARN unless the run was cancelled.

### 7. Embed and upsert

The text of a symbol is its kind, qualified name, signature, doc and content,
wrapped with the document prefix of the model (`embed.DocText`). The indexer does
not guess whether the text fits the model. The [embedder](../embed/README.md)
cuts a text the model refuses. The only cut here is a memory bound of 64 bytes
per token of the limit. With a limit of 8192 tokens that is 512 KiB, so
it matters only for a symbol that is most of a very large file. The stored content
is always whole.

A symbol whose text did not change keeps its stored vector. After an edit only
the symbols whose text changed are embedded, and a file that is parsed again only
because a target moved costs no embedding.

Texts are embedded 16 at a time. Points are stored 64 at a time, or sooner when
their content reaches 8 MiB, because a whole file can be one symbol. The old
points of a file are deleted right before its first new ones are stored. The file
enters the state only when all its symbols are in the store, so a run that dies
halfway through a file indexes that file again.

Any error from the embedder or the store in this step ends the run. Retries belong to the
embedder and the engine.

### 8. Progress and the end of the run

`Progress` is called at most every 500 ms, from the goroutine of the run, and once
before the run changes anything in the index.
`state.json` and `index_status.json` are saved at most every 2 seconds. All
three also happen when parsing starts, when `staleReferrers` has marked files, and
when the run ends.

HEAD is read again after the last batch. If it moved, the run ends as `failed`
with `ErrHeadChanged`, although what it stored is kept.

A run that did not touch the index should not replace the counters of the run
that built it, or the status would show 0 of 0 files. If the previous run ended
`done` or `failed`, the file on disk therefore keeps its counters. The caller still
gets the status of its own run.

| This run | On disk |
|----------|---------|
| Had nothing to do | Previous counters, `done`, current branch |
| Was cancelled before any change | Previous status, unchanged |
| Failed before any change | Previous counters under this run's `failed` and error |

After a run without an error, also one with nothing to do, `Run` calls
`Store.Shrink` while it still holds `index.lock`. It gives the space of deleted
symbols back to the disk when that is more than half of `index.db`
([vecdb](../vecdb/README.md#free-space)). The status on disk already says `done`
by then, so a shutdown during it does not leave an unfinished run. If it fails,
the run logs a WARN and still succeeds.

## Walk and Skip rules

`Walk` returns the indexable files in lexical order. These directories are pruned
at any depth below the root:

- hidden ones, such as `.git` and `.venv`;
- those whose name is in `exclude_patterns`. These are plain names, not globs;
- linked git worktrees, which hold a second copy of the code. Submodules are
  kept;
- RagCode's own home. If it lay inside a root, each run would write files there
  and the watcher would queue the next run.

Symlinked directories are not entered. An unreadable directory is logged as a
WARN and its files leave the index on that run.

A file must have an analyzer and pass `Skip`, which returns the reason for
leaving it out:

| Reason | Rule |
|--------|------|
| `not a regular file` | Symlinks, FIFOs, devices. They are never opened. |
| `over 1 MiB` | Usually bundles or generated code, and costly for tree-sitter. |
| `over 256 KiB` | Documents, data files, HTML and Godot scenes only. A changelog or a dump of that size adds hundreds of chunks that are not worth a search. |
| `path is not valid UTF-8` | The store keeps paths as JSON text and could not return the same path. |
| `minified` | `*.min.js`, `*.min.css`, `*.map`. |
| `lockfile` | `package-lock.json`, `yarn.lock`, `pnpm-lock.yaml`, `composer.lock`, `go.sum`, `Cargo.lock`, `poetry.lock`. |
| `secret` | The name marks credentials, see below. |
| `no analyzer` | No parser is registered for the file. |
| `binary` | A NUL byte in the first 8 KiB. |
| `over 256 KiB and minified` | A larger source file with a line over 2 KiB in its first 8 KiB: a bundle, or data such as a font in base64. |
| `over 256 KiB and generated` | A larger source file with a header that says so in its first 8 KiB, see below. |

Source files of up to 256 KiB are indexed even when they are generated. In large
projects the central file is often hand-written and over that size, so size alone
decides only from 1 MiB.

A line marks the file as generated when it starts, after the comment characters,
with one of these:

- `@generated`
- `Code generated by`, `via` or `from`
- `This file is generated`, also `was`, `has been`, `auto-generated`,
  `automatically generated`, and `code` or `module` for `file`
- `Generated by` and similar, when `do not edit` or `do not modify` follows within
  200 characters, on the same line or below

A comment that only mentions generated code does not count. A header in other
words is not recognised, and the file is then indexed.

`Secret` matches these names, ignoring case:

- `.env`, `.env.*`, `id_rsa*`, `.npmrc`, `.pypirc`, `.netrc`;
- `*.pem`, `*.key`, `*.p12`, `*.pfx`;
- `credentials` and `secrets` with no extension or one of `.json`, `.yaml`,
  `.yml`, `.toml`, `.ini`, `.xml`, `.properties`, `.conf`, `.cfg`, `.txt`. A
  `credentials.go` is code and is indexed.

The checks of the content come last because they have to open the file, and on
Windows each first open can cost an antivirus scan. The walk does not open files
that git ignores, nor files the state already knows with the same size and mtime.
A full run with nothing to do therefore opens no source file, apart from recently
written ones that still have a hash and source files over 256 KiB, of which every
walk reads the first 8 KiB.

### .gitignore handling

The file list is piped to `git check-ignore`, so every `.gitignore` and the
user's global excludes apply. Tracked files are never ignored. Without `git`, or
outside a work tree, nothing is ignored.

A directory with its own `.git` follows its own rules. If the repository around
it ignores that directory, all its files are ignored.

Git stops at the first path inside a submodule that lost its `.git`, which would
leave every later path unchecked. The files of that submodule are then taken out
of the list, counted as not ignored, and git is asked again.

Git also refuses a repository owned by another user ("dubious ownership"), for
example when a server in WSL runs as root. No ignore rule applies then, and
ignored folders do get indexed. The run logs a WARN and sets `Status.Warning`.
RagCode does not override `safe.directory`, because a repository's config can run
programs. The user can add the root to `safe.directory` or run the server as the
owner.

## Known limitations

- A hidden file with a source extension (`pkg/.hidden.py`) is indexed. Only
  hidden directories are pruned.
- A secret inside a file with an ordinary name is not detected.
- A bundle of 256 KiB to 1 MiB that is neither minified nor marked as generated,
  such as a vendored `leaflet-src.js`, is indexed. So is a data table, for example
  a character set in Go. Put its directory in `exclude_patterns`.
- Replacing an old file with other bytes of the same size and the same old mtime
  (`tar -x`, `cp -p`, `rsync -a`) is not noticed.
- A member inherited from a base of a base resolves by name only.
- A Go function used as a value is dropped when its target does not exist yet. If
  the target appears later, the link appears only when the file using it is
  indexed again.
- A caller that names a function owner by a short name (`Repo.save()` where
  `Repo` is a JavaScript function) keeps its old link until its own file changes.
  Looking up every suffix for functions would cost too many queries.
- In a files run that holds two or more JavaScript functions or methods named `f`,
  an `onclick="f()"` misses a browser global `f` that is only in the store.
- The ownership warning covers the repository of the root, not nested ones.

## On-disk layout

```text
~/.ragcode/index/                # $RAGCODE_HOME/index when set
└── ragcode-<16 hex digits>/     # Dir(root), from the SHA-1 of the root path
    ├── index.db                 # the vectors and symbols (vecdb)
    ├── index.db-wal, index.db-shm
    ├── state.json               # State
    ├── index_status.json        # Status of the current or last run
    ├── index.lock               # held during a run
    ├── watch.lock               # held by the server that watches the root (engine)
    └── missing                  # marks a root that is not on disk (engine)
```

This package owns `state.json`, `index_status.json` and `index.lock`. The first
two are written to a temporary file and renamed, so a reader never sees half a
file. They are read only if they are regular files of at most 1 GiB in a real
directory, so a symlink planted there is not followed.

## Configuration

The [engine](../engine/README.md) copies these keys into `Options`.
[internal/config](../internal/config/README.md) documents them and their
defaults.

| Key | Effect here |
|-----|-------------|
| `exclude_patterns` | `Options.Exclude` |
| `max_files` | `Options.MaxFiles` |
| `embed_max_tokens` | `Options.EmbedTokens`. A change re-embeds everything. |
| `embed_model` | Reaches the run as `Embedder.Model()`. A change re-embeds everything. |

## Testing

```bash
go test -race ./index/
```

The tests use `store.NewMemory()` and `embed.Fake`, so they need no model and no
network. Those that need the `git` binary are skipped or fail without it.
`TestMain` points `RAGCODE_HOME` at a temporary directory, so the real
`~/.ragcode` is never touched. Some files build only on Unix, Linux or Windows.
`walk_unix_test.go` needs Linux, despite its name.

For a change in `resolve` or `staleReferrers`, test a full run and a files run of
the same edit and compare them.

## See also

- [engine](../engine/README.md): queues and retries runs, watches files.
- [parser](../parser/README.md): the symbols and relations a run stores.
- [embed](../embed/README.md): the embedder, prefixes and cutting by tokens.
- [store](../store/README.md) and [vecdb](../vecdb/README.md): where points live.
