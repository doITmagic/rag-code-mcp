[RagCode](../README.md) › engine

# Engine Package

The `engine` package manages the workspaces of one server process. A
workspace is a project directory with its own index. The engine checks that a
directory may be a workspace, queues the index runs, watches the files for
edits and runs the searches.

It does not parse or store anything itself. [index](../index/README.md) does
the work of a run, and [store](../store/README.md) holds the result.

The package also writes the rules file and the pointer lines that tell AI
agents to use the RagCode tools.

## Objectives

- Refuse directories that cannot be a project. When a new root looks like a
  part of a project, or like the parent of several, name the directories to ask
  the user about.
- Run one index job at a time per process, so that several projects do not
  embed in parallel on a laptop.
- Lose no request. Requests made during a run are merged and run after it. A
  run that fails for a passing reason keeps its request and is retried.
- Keep the index current through a file watcher and a catch-up run at start.
- Stop cleanly. `Close` stops the watchers and retries, cancels the current run
  and waits for the goroutines.

## Where it sits

```mermaid
graph TD
    Main[cmd/rag-code-mcp] -->|Resume| Engine
    App[internal/app] -->|New, Close| Engine
    Tools[tools] -->|Workspace, ConfirmRoot, Index,<br/>Search, SearchText, Scroll, Status| Engine
    Uninstall[internal/uninstall] -->|ReadRoots, PointerFiles,<br/>IDEPointer| Engine
    Engine -->|Run, locks, status| Index[index]
    Engine -->|embed the query| Embed[embed]
    Engine -->|Search, SearchText, Scroll| Store[store]
    Engine -->|ForFile| Parser[parser]
    Engine --> Config[internal/config]
    Engine --> FS[fsnotify]
```

[internal/app](../internal/app/README.md) builds the engine and closes it.
[cmd/rag-code-mcp](../cmd/rag-code-mcp/README.md) calls `Resume` in the
background at start. Every MCP tool that takes a `workspace_root` goes through
`Engine.Workspace`; see [tools](../tools/README.md).
[internal/uninstall](../internal/uninstall/README.md) needs only the list of
roots and the pointer lines.

The engine also starts the `git` binary, to find the top of a repository and
to see whether an instruction file is tracked. Without git, both checks count
as "no".

## Files

| File | Contents |
|------|----------|
| `engine.go` | `Engine`, root validation, `roots.json`, `Resume`, `Close`, the job queue and its retries |
| `workspace.go` | `Workspace`: `Status`, `Index`, `IndexFiles`, `Search`, `SearchText`, `Scroll`, `Ready` |
| `watch.go` | the file watcher, and which server process watches a root |
| `nonotify_linux.go`, `nonotify_other.go` | `noNotify`, which detects a file system that reports no changes |
| `iderules.go` | `WriteIDERules` and the pointer lines |

### Tests

Most test files are named after what they cover. The others:

| File | Covers |
|------|--------|
| `engine_test.go` | validation, queue, retries, `Resume`, status and IDE rules; it also has `TestMain` and the shared helpers |
| `zz_verify_test.go` | edge cases of the whole package: concurrent and cancelled calls, junk input, double `Close` |
| `busy_test.go` | retries for files another process holds locked |
| `fetching_test.go` | searches during the model download, and lookups that must not touch the embedder |
| `prefix_test.go` | the model's query prefix in `Search` |
| `iderules_fifo_test.go` | a FIFO in place of an instruction file; Unix only |
| `nonotify_linux_test.go`, `watch_linux_test.go` | Linux only |
| `junction_windows_test.go` | Windows only |
| `windows_root_test.go` | the Windows and WSL root rules; most of it runs on every system |

## Key types and functions

### Engine

`New` starts nothing. Call `Resume` to pick up the known roots, and `Close` at
the end.

`Workspace(root)` validates the root and returns its `Workspace`, the same one
on every call. The first call for a root adds it to `roots.json` and starts
its watcher, if watching is on. It does not queue an index run. A new root is
first indexed when `Search` or `Scroll` finds no index (with `auto_index` on),
when the watcher sees an edit, or on `Index`.

`Loaded(root)` returns a workspace only if this process already opened it, and
has no side effects. The root must be the resolved one, as in `roots.json`.
`rag_server_info` uses it to show live progress.

One mutex, `Engine.mu`, guards the workspace map and all job fields of every
`Workspace`. The set of watched directories, `watcher.dirs`, is not under it.
After the watcher has started, only the watch loop may touch that set.

### Workspace

`Root` is the cleaned path with symlinks resolved. `Collection` is `ragcode-`
plus 16 hex characters of the SHA-1 of `Root`, so another spelling of the root
would be another index.

`Index(recreate)` and `IndexFiles(changed, deleted)` only queue a run and
return at once. `Index` is reserved for the user's own request, because it
overrides waits and refusals (see [Job queue](#job-queue)).

`Status` adds four fields to `index.Status`:

| Field | Meaning |
|-------|---------|
| `Queued` | a run is waiting, for the current run, the global slot or a retry timer |
| `Running` | a run is in progress, in this process or in another one |
| `LastError` | error of the last run, cleared when the next one starts; also set when the watcher stops because the root was removed |
| `Unwatched` | why edits are not picked up: the watcher could not start, or the file system reports no changes |

The progress counters are those of this process's current or last run, kept in
memory. They come from `index_status.json` on disk in these cases:

- Another process holds the root's `index.lock`. Every server on the root then
  reports that run.
- This process has not run a job yet. If the file shows a run that never
  ended and nobody holds the lock, that run died and the phase reads
  `interrupted`.
- The last run found nothing to do. The counters stay those of the last run
  that changed the index.

### Errors

| Error | When |
|-------|------|
| `*RootError` | the path cannot be a workspace; the text says why |
| `*UnsureRootError` | the path is valid but may not be the top of one project; it carries the candidates |
| `ErrNotIndexed` | the collection is missing; from `Search` also when it was built with another model or vector size |
| `ErrLocked` | shown in `Status.LastError` while another process indexes the root; wraps `index.ErrLocked` |
| `ErrClosed` | `Workspace` was called after `Close` began, or `Close` began while the watcher was being set up |

## Workspaces and root validation

`Workspace` first cleans the path and resolves symlinks. On Linux, a path
below a WSL drive mount (`/mnt/<letter>/`) also takes the spelling found on
disk. That file system ignores case, and `/mnt/c/users/me/app` must not become
a second index next to `/mnt/c/Users/me/app`. A name that matches several
entries is kept as given.

The root is refused with a `*RootError` when it is:

- empty, relative, missing or not a directory;
- a file system root. On Linux that includes `/mnt` and a drive mount such as
  `/mnt/c`;
- the home directory or a parent of it. On Linux that includes
  `/mnt/c/Users` and `/mnt/c/Users/<name>`;
- the temp directory;
- RagCode's own data directory, or anything below it;
- a system directory (see below);
- outside `allowed_workspace_paths`, when that list is set. An entry allows
  itself and everything below it.

Outside Windows, `/proc`, `/sys` and `/dev` are refused with everything below
them. These are refused only as the exact path, since projects do live under
`/var/www` or `/opt`: `/etc`, `/usr`, `/var`, `/bin`, `/sbin`, `/lib`,
`/lib64`, `/boot`, `/opt`, `/srv`, `/usr/bin`, `/usr/sbin`, `/usr/lib` and
`/usr/lib64`.

On Windows, `%SystemRoot%` is refused with everything below it, and
`%ProgramFiles%`, `%ProgramFiles(x86)%` and `%ProgramData%` as exact paths. A
client may start the server without these variables, so each has a default on
`%SystemDrive%`, or on `C:`. The Linux server refuses the default locations of
the same directories on a WSL drive.

A root that no server has opened before gets one more check. It is refused
with an `*UnsureRootError` in these cases:

| Case | Candidates offered |
|------|--------------------|
| it is a subdirectory of a git repository | the top of the repository |
| it is inside a known root and has no project file | that known root |
| it has no project file, and two or more projects lie up to two levels below it | those projects, at most 8 |

A project file is one of `.git`, `go.mod`, `package.json`, `composer.json`,
`pyproject.toml` and `project.godot`. A repository whose top is itself a
refused root does not count, for example dotfiles kept in the home directory.

Nothing is indexed, watched or recorded for a refused root. `ConfirmRoot`
records an unsure root after the user has said that this is the directory they
want. `rag_index_workspace` calls it for `confirm: true`. No server asks again
about a root that is in `roots.json`.

Two platform details matter if you change this code:

- On Windows, exact matches ignore case, but the test for "below an
  `allowed_workspace_paths` entry" does not.
- NTFS junctions resolve like symlinks only because `go.mod` sets
  `godebug winsymlink=0`. Go 1.23 and later otherwise leave them unresolved.

### roots.json

`~/.ragcode/roots.json` is a sorted JSON array of the known roots. Several
servers may write it at once, so each write holds `roots.json.lock`, waiting
up to about 2 seconds for it, and replaces the file atomically.

Read it only through `ReadRoots`, which accepts a missing or empty file and a
UTF-8 BOM (Windows PowerShell 5 writes one). When the file is not valid,
`Resume` logs a warning and resumes nothing. The next root that is opened
moves the file to `roots.json.bad` and starts a fresh list.

`Resume` does not forget a root that is missing from disk right away, because
its drive may just not be mounted. It leaves an empty file named `missing` in
the root's index directory. The next `Workspace` call that finds the root
removes the mark. When the mark is 30 days old (`forgetAfter`), `Resume`
deletes the index directory and drops the root from the list. A missing root
that has no index directory is dropped at once.

A known root that exists but fails validation is skipped at start and stays in
the list.

## Job queue

Each workspace has at most one pending request. It has one of three kinds, in
this order:

| Kind | Queued by | Run |
|------|-----------|-----|
| files | `IndexFiles`: the watcher, the retry for locked files, a tool that met a deleted file | only the listed files |
| full | `Index(false)`, the watcher, catch-up, a search without an index | walk the tree, index what changed |
| recreate | `Index(true)` | drop the collection, then a full run |

"Full" is about the walk, not the work: files that did not change are not parsed
again. `rag_index_workspace` calls this kind `incremental`.

A new request raises the pending kind to the higher of the two. File lists add
up while the pending kind is `files`. A full or recreate run drops them, since
its walk covers those files. `index.Run` turns a files run into a full walk when
the last run did not finish or the collection is missing or empty.

One goroutine per workspace takes the pending request, waits for the global
slot and calls `index.Run`. It repeats until the queue is empty. Then it calls
`debug.FreeOSMemory`, because the Go runtime would keep the memory of a run
for minutes and every client starts its own server.

```mermaid
flowchart TD
    A[Index, IndexFiles, watcher] --> B[merge into the pending request]
    B --> C{runner active or<br/>retry timer armed?}
    C -->|no| E[runner takes the request]
    C -->|yes| Z[the request waits for it]
    Z --> E
    E --> F[wait for the global slot]
    F --> G[index.Run]
    G --> H{result}
    H -->|ok| L{more queued?}
    L -->|yes| E
    L -->|no| M[runner ends]
    H -->|ErrHeadChanged| H1[queue a full run] --> E
    H -->|ErrLocked| I[keep the request,<br/>retry in 2 to 30 s]
    H -->|ErrTooManyFiles, ErrNewerFormat<br/>or root gone| K[no retry]
    H -->|other error| J[keep the request,<br/>retry in 30 s to 10 min]
```

An explicit request, made with `Index`, first stops an armed retry timer. The
user has probably just fixed the cause and should not have to wait.

### Retry, backoff and lock retry

**Another process is indexing the root** (`index.ErrLocked`). This is normal
when several clients are open on one project. The engine tries again after 2,
4, 8, 16 and then every 30 seconds. It is not counted as a failure.

**The run failed**, for example because the embedder is down. The engine tries
again after 30 seconds and doubles the wait up to 10 minutes. A success or a
new request resets the backoff, but only an explicit request cuts short the
wait in progress. If a recreate run had already dropped the collection, its
retry is a full run, so that finished work is kept.

**Git HEAD moved during the run** (`index.ErrHeadChanged`). A full run follows
at once.

**Some files were locked** by an antivirus scan, a sync client or a build tool
on Windows. The run itself succeeds and lists them in `index.Status.Busy`. No
file event arrives when such a lock goes away, so the engine queues a files
run for them after 2, 4, 8, 16 and 30 seconds. It gives up after these five
tries. The files then wait for their next edit, `rag_index_workspace` or the
catch-up run of the next start, and the status keeps a warning. Other requests
are not held back meanwhile.

**Too many files** (`index.ErrTooManyFiles`, over `max_files`). A retry
would fail the same way, so there is none. Later full runs that the engine queues by
itself are dropped, because each would walk the whole tree to be refused
again. File runs are dropped too if there is no index. `Index` still runs, and
a full run that gets through lifts the refusal. When an older index exists, file
runs still index the edited files, and the status keeps the refusal as its error,
because the rest of the tree was not checked.

**The index belongs to a newer RagCode** (`index.ErrNewerFormat`). This
happens to a server left running after an update. It writes nothing to that
index, drops all automatic requests, stops its watcher for good and releases
`watch.lock`. A server of the new version can then watch the root. The old one
has to be restarted.

**The root no longer exists.** The run is not retried and the watcher stops.
`Workspace` returns an error while the root is missing. The first call after
it is back restarts the watcher and queues a catch-up run, if watching is on.

### Catch-up on start (Resume)

`Resume` opens every root in `roots.json`. With `auto_index` on, it queues a
full run for each root that was indexed before, to pick up edits made while no
server was running. The run compares modification times and sizes, so an
unchanged project costs little. It also completes a run that was interrupted.

When another server already watches the root (see
[File watcher](#file-watcher)), this one skips the catch-up run. The watching
server keeps the index current.

## File watcher

A root is watched only when both `watch_enabled` and `auto_index` are on. The
watcher covers the root and all directories below it, except hidden ones,
those named in `exclude_patterns`, linked git worktrees and RagCode's own data
directory. Directories ignored by git are watched too. The watcher also covers
`.git` and `.git/refs`, to notice a branch switch.

All roots share one `fsnotify` instance. The number of inotify instances per
user is small, 128 by default on many Linux systems, and every client starts
its own server.

**One server watches a root.** Several servers can have the same root open,
and one save must not be indexed by each of them. The server that holds
`watch.lock` in the root's index directory is the leader and watches. The
others are followers. They answer searches from the shared index and can still
run jobs, for instance for `rag_index_workspace`; `index.lock` keeps those runs
apart. A follower tries the lock every 5 seconds. When it gets the lock, it
starts watching and queues a catch-up run. On a platform without file locks
every server is a leader.

**A watcher that cannot start** is tried again on every later `Workspace` call.
The same error is logged only once. A subdirectory that cannot be watched is
logged and skipped.

**A file system without change events** is recognised on Linux as 9p, which
WSL2 uses for the Windows drives under `/mnt`. The engine then does not walk
the tree, because that is slow there and the watches would report nothing. It
logs one warning per root and sets `Status.Unwatched`. The server still takes
`watch.lock`.

| Event | Action |
|-------|--------|
| create or write of a file | queued as changed |
| remove or rename of a file | queued as deleted |
| a file no analyzer handles | ignored |
| new directory | watched, and the files already in it are queued; a directory moved in sends no events for them |
| remove or rename of a watched directory | full run |
| `.gitignore`, `go.mod`, `tsconfig*.json`, `jsconfig.json`, `package.json` or `pnpm-workspace.yaml`, at any depth | full run; these can change how other files are indexed |
| `.git/HEAD` or a branch under `.git/refs/heads` | full run |
| `.git` created by `git init` | `.git` is watched, full run |
| a directory that turns into a linked worktree | its watches are dropped, full run to remove its files from the index |
| events were lost (overflow) | the tree is watched again, full run |
| the root itself removed or renamed | the watcher stops; the next `Workspace` call for the root restarts it and catches up |
| permission change only | ignored |

Remote refs, tags and the stash are ignored, since a fetch changes no file in
the working tree. So are `*.lock` files and removals in `.git`. Git writes
`<ref>.lock` and renames it over the ref, and this way the update queues one
run.

**Debounce.** File events collect until none has arrived for `watch_debounce`,
then become one files run. A batch waits at most ten such periods, or a file
that is written all the time would hold back every other edit.

**Reading and handling events are separate**, and must stay so. On Windows,
`fsnotify` adds watches in the same goroutine that delivers events. A loop
that both reads events and adds watches would deadlock with it during a large
checkout. `pump` therefore always reads, and queues for the watch loop. Above
131,072 queued events it reports an overflow.

On Windows each watched directory has an event buffer of 16 KiB instead of
fsnotify's default 64 KiB, to save memory on roots with thousands of
directories. A burst of a few hundred events in one directory can overflow it,
which costs a full run.

## Search and ErrNotIndexed

`Search` embeds the query and looks for the nearest symbols. `Scroll` lists
the symbols that match a filter. It never uses the embedder, so it works while
the model is missing or still downloading.

On a missing collection both return `ErrNotIndexed` and, with `auto_index` on,
queue the run that builds it. When the query cannot be embedded, `Search`
returns the embedder's error and queues nothing.

`Search` does the same when the index was built with another model or another
vector size. Vectors of two models cannot be compared, even when they have the
same size. The model is read from the index's `state.json` before the query is
embedded, and again whenever that file changes, since another server may have
rebuilt the index. `SearchText` and `Scroll` need no vector and still answer.

`Search` and `Ready` do not wait for a download of the runtime or the model,
which can take minutes. `Search` returns an error that wraps `embed.ErrFetching`,
and `Ready` returns `FetchingMsg`. An index run does wait for it.

`Ready` checks the embedder, the store and the collection, in that order. Its
text says what is wrong: low memory, a download in progress, an embedder or
store that does not answer, or a missing index. Use it only for tools that
embed a query.

After a query the engine asks the store whether it had to reopen `index.db`
because the file was deleted or replaced. If so, and `auto_index` is on, it
queues a full run, since the file may now be an older copy.

## IDE rules files

`rag_index_workspace` calls `WriteIDERules` when `auto_create_ide_rules` is on.
The engine never calls it by itself. It writes:

- `.ragcode/RAGCODE.md`, a short guide to the tools for AI agents, and to the
  command `ragcode` when it is installed next to the running server
  (`CommandRules`). The guide names the whole path of the command when the `PATH` of
  the server does not lead to it;
- `.ragcode/.gitignore` with `*`, which keeps the directory out of git without
  touching the project's own ignore file;
- one pointer line, `IDEPointer`, in the agent instruction files.

The pointer goes into `CLAUDE.md`, `AGENTS.md`, `GEMINI.md`,
`.github/copilot-instructions.md`, `.windsurfrules` and `.clinerules`, but
only into those that already exist as files. If `.cursor/rules` exists, it also
goes into `.cursor/rules/ragcode.mdc`, which is created when missing.

The pointer is not added to files tracked by git. A changed tracked file would
leave the working tree dirty and could block a checkout or a pull.

A cloned repository controls all these paths, and a symlink could send a write
to another file. `WriteIDERules` therefore refuses:

- a `.ragcode` that is a symlink, even to a place inside the root;
- an instruction file that is a symlink or not a regular file; reading a FIFO
  would block forever;
- an instruction file whose directory resolves outside the root.

A refused file is reported in the returned error, and the others are still
written. `PointerFiles` lists every path that may hold the line. If you add a
file to `instructionFiles`, the uninstaller finds it through that function.

## Configuration

Defaults and environment variables are in
[internal/config](../internal/config/README.md).

| Key | Effect here |
|-----|-------------|
| `auto_index` | off: no watcher, no catch-up and no run after `ErrNotIndexed`; indexing is left to `rag_index_workspace`, but a tool that meets a deleted file still queues a files run |
| `watch_enabled` | off: no watcher; the other automatic runs stay |
| `watch_debounce` | the quiet period before a files run |
| `exclude_patterns` | directory names that are not watched, not searched for projects, and passed to `index.Run` |
| `allowed_workspace_paths` | the only places where a root may be |
| `max_files`, `embed_max_tokens` | passed to `index.Run`; see [index](../index/README.md) |

### Files written

Under `~/.ragcode`, or `$RAGCODE_HOME` when it is set:

| Path | Contents |
|------|----------|
| `roots.json`, `roots.json.lock` | the known roots and the lock for writing them |
| `roots.json.bad` | a `roots.json` that could not be read |
| `index/<collection>/watch.lock` | held by the server that watches the root |
| `index/<collection>/missing` | present while the root is not on disk; its date is the start of the 30 days |

The other files in `index/<collection>` belong to
[index](../index/README.md) and [store](../store/README.md). In the project
itself only `WriteIDERules` writes.

## Known limitations

- Edits are not picked up in two WSL setups: a Windows drive under `/mnt` used
  by the Linux server, and a `\\wsl.localhost` share used by the Windows
  server, where the watcher cannot start. `rag_index_workspace` or the next
  server start brings the index up to date, and `Status.Unwatched` says so.
  Network file systems such as NFS and SMB are not detected, so nothing warns
  about them.
- Runs wait for the global slot in the order they asked for it. A request made
  right after start waits for the catch-up runs queued before it.
- A branch switch is noticed only through `.git/HEAD` and `.git/refs` in the
  root. Linked worktrees, repositories made with `--separate-git-dir` and
  reftable repositories keep that data elsewhere. Changed files are still
  indexed there, but after a switch that changes no file the status shows the
  old branch until the next run.
- A file that becomes unreadable through `chmod` stays in the index with its
  last content.
- The text of `ErrNotIndexed` suggests waiting for the automatic index even
  when `auto_index` is off.
- If the index directory is deleted while servers run (possible on Linux and
  macOS), the locks in it lose their effect, because their holders keep the
  deleted files open. A second server can then start an index run during the
  current one, and a follower becomes a second watcher of the root.

## Testing

```bash
go test ./engine/
go test -race ./engine/
```

The tests need no model and no network. They use `store.NewMemory()`,
`embed.Fake` and a small analyzer for `.go` files, and replace `Engine.run`
where they need to control a run. Some need the `git` binary. `TestMain` points
`RAGCODE_HOME` at a temporary directory, so your own `~/.ragcode` is not
touched.

## See also

- [index](../index/README.md): what one run does
- [tools](../tools/README.md): the MCP tools built on the engine
- [internal/config](../internal/config/README.md): the configuration keys
