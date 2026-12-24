[RagCode](../../README.md) › [internal](../README.md) › uninstall

# uninstall

Package `uninstall` removes RagCode from the machine: it stops running
servers, removes the `ragcode` entry from every IDE config, cleans the files
RagCode wrote inside each known workspace, deletes `~/.ragcode` (with every
index) and the PATH line, and optionally the Docker containers of earlier
versions.

Both binaries expose it:
[`rag-code-install -uninstall`](../../cmd/rag-code-install/README.md) (with
`-y` and `-docker`) and
[`rag-code-mcp -uninstall`](../../cmd/rag-code-mcp/README.md) (interactive,
no Docker removal). The [installer](../install/README.md) also uses two of its
exported helpers: `Binary` for the install path and `StopProcess` before it
replaces the binary and to stop left-over `llama-server` processes.

## Where it sits

```mermaid
graph LR
    I[cmd/rag-code-install -uninstall] -->|Run| UN[uninstall]
    S[cmd/rag-code-mcp -uninstall] -->|Run| UN
    IN[internal/install] -->|Binary, StopProcess, RemoveOllama| UN
    S -->|RemoveOllama, once at start| UN
    UN -->|HomeDir| CFG[internal/config]
    UN -->|Targets, Remove| IDE[internal/idepaths]
    UN -->|PointerFiles, IDEPointer| ENG[engine]
    UN -->|pgrep/kill or Win32 process API| OS[OS tools]
    UN -->|docker rm, docker volume rm| DOCKER[docker CLI]
```

- **Called by:** [`cmd/rag-code-install`](../../cmd/rag-code-install/README.md),
  [`cmd/rag-code-mcp`](../../cmd/rag-code-mcp/README.md),
  [`install`](../install/README.md).
- **Calls:** [`config`](../config/README.md), [`idepaths`](../idepaths/README.md),
  [`engine`](../../engine/README.md) (only for the known roots, `ReadRoots`, and the
  instruction files that carry the RagCode pointer line), OS process tools and the `docker` CLI.

## Files

| File | Contents |
|:---|:---|
| `uninstall.go` | `Options`, `Binary`, `Run`, `StopProcess`, `RemoveOllama`, `FindOllama`, `DropOllamaContainer`, `RemoveOllamaVolume` (with `Outcome` and `ErrNoDocker`), and the helpers `sameExe`, `removePointer`, `stripPath` and the coloured `step`/`ok`/`warn` printers. |
| `stop_windows.go`, `stop_other.go` | `stopWindows`: the Windows half of `StopProcess` (snapshot, image path match, terminate); a no-op stub elsewhere. |

Tests:

| File | Covers |
|:---|:---|
| `uninstall_test.go` | Full run with a fake `docker`: workspace `.ragcode` and `~/.ragcode` removed, other workspace files kept, the pointer line stripped from `CLAUDE.md` and `.cursor/rules/ragcode.mdc` deleted, only the installer's PATH pair removed from `.bashrc`, other Cursor servers kept, the `ragcode` entry in the old `%APPDATA%\Cursor\mcp.json` removed (other servers kept), exact Docker commands; the prompt for each workspace's `.ragcode`; every file `WriteIDERules` touched gets the pointer stripped; the index under `RAGCODE_HOME/index` goes with the home and no Qdrant is called. |
| `fifo_test.go` | Build tag `unix`. A FIFO at `AGENTS.md` in a known root is skipped instead of blocking `Run`; `CLAUDE.md` still loses its pointer. |
| `stop_unix_test.go` | Build tag `!windows`. `StopProcess` stops the server binary but not processes that only mention its path (a shell, `tail -f`, a launcher wrapper). |
| `stop_test.go` | `sameExe`: the same path in another case or with `..` matches, a same-named file in another folder does not. Runs on every OS. |
| `stop_windows_test.go` | Build tag `windows`. Two copies of the test binary under one unique image name in two folders: `StopProcess` stops the one at `binary` and the other keeps running (`TestStopProcessOnlyStopsThisPath`). |
| `ollama_test.go` | `RemoveOllama` and its steps against a fake `docker` that keeps the container and volume as files: the container and its volume go; a host directory or another volume is never removed; image names (tag, digest, registry prefix accepted, `evil/ollama` and `ollama/ollama-fork` refused); the image without the `/root/.ollama` mount is foreign; no container, a container that vanishes between `ps` and `inspect`, a Docker that does not answer; a failed `rm -f` or `volume rm` with and without the object being gone; `-docker` leaves a foreign container, removes an orphan volume by name and warns when it cannot. |
| `zz_verify_test.go` | Verification tests: garbage `roots.json` and a cancelled context neither panic nor hang, and the home is still removed; closed stdin when an answer is needed fails `Run`; a `RAGCODE_HOME` override is removed and its PATH line stripped while `~/.ragcode` stays; `RAGCODE_HOME` set to the user home or one of its parents is never deleted; files that are not of RagCode in a `RAGCODE_HOME` directory are kept (`TestRunKeepsForeignFilesInRagcodeHome`). |

## Key types and functions

### `Options`

```go
type Options struct {
    Yes    bool      // remove every <root>/.ragcode without asking
    Docker bool      // also remove the ragcode-ollama (earlier v2) and ragcode-qdrant (v1) containers
    In     io.Reader // default os.Stdin
    Out    io.Writer // default os.Stdout
}
```

### `Run(ctx, Options) error`

Runs every step below. A step that cannot be done (IDE missing, Docker not
installed, file locked) prints a warning and the run continues. The only
error `Run` returns is a failure to read an answer from `In` (for example
stdin closed while a question is pending).

### `Binary(home string) string`

`<home>/bin/rag-code-mcp`, plus `.exe` on Windows. The single definition of
where the server is installed.

### `RemoveOllama(ctx) (Outcome, error)`

Removes the `ragcode-ollama` container and volume of the v2 versions that
embedded through Ollama. `FindOllama` decides first (`docker ps -a --filter
name=^ragcode-ollama$`, then `docker container inspect`): the container is
RagCode's only when its image is `ollama/ollama` (any tag, digest or registry
prefix) and it mounts `/root/.ollama`, which RagCode v1 and v2 both set. The
`Outcome` is `Absent`, `Ours`, `Foreign` (another container with that name,
never touched) or `Removed`. The volume is removed only when it is the named
volume `ragcode-ollama` mounted by that container (`DropOllamaContainer`, then
`RemoveOllamaVolume`); a host directory (`-models-dir`, v1) is never touched
and a volume with no container is left. A refused `docker rm -f` or `docker
volume rm` counts as done when the container or volume is gone by then;
otherwise the error carries Docker's answer, with `Removed` when only the
volume is left. The error is `ErrNoDocker` when Docker could not be asked (not
on `PATH`, or the daemon did not answer). The installer calls it on every run;
the server calls the three steps itself once per home, on its first start, to
keep the proof of the volume in a file between them
([rag-code-mcp](../../cmd/rag-code-mcp/README.md)).

### `StopProcess(ctx, binary string)`

Stops every running instance of `binary` except the current process, best
effort. Does nothing when `binary` does not exist. `Run` calls it for the
server and for the `llama-server` of each runtime variant
(`llama.ServerPaths`), because a server whose RagCode process was killed can
outlive it; the files go with `~/.ragcode` (`llama/`, `models/`, `run/`).

| OS | How |
|:---|:---|
| Linux, macOS | `pgrep -f '^<binary>( \|$)'` (anchored, so argv[0] must be the binary itself), `kill -TERM`, poll every 100 ms for up to 5 s, then `kill -KILL` for the survivors. |
| Windows | A process snapshot (`golang.org/x/sys/windows`); for each process with the same image name, `QueryFullProcessImageName` must be the same file as `binary` (case-insensitive path or `os.SameFile`), then `TerminateProcess` and up to 5 s of waiting. A `rag-code-mcp.exe` started from another folder (an IDE's server, another install) is left alone. |

## The steps

```mermaid
flowchart TD
    A[StopProcess ~/.ragcode/bin/rag-code-mcp<br/>and the llama-server of each runtime variant] --> B[idepaths: Remove ragcode from every IDE]
    B --> C[for each root in ~/.ragcode/roots.json]
    C --> C1[strip pointer line from instruction files]
    C1 --> C2{root/.ragcode exists?}
    C2 -- yes --> C3[ask unless -y, then delete]
    C --> D[delete ~/.ragcode, with safety check]
    D --> E[strip PATH pair from .bashrc and .zshrc]
    E --> F{-docker?}
    F -- yes --> G[docker rm -f and volume rm of ragcode-qdrant;<br/>RemoveOllama, then volume rm ragcode-ollama]
```

### IDE entries

`Remove` on every `idepaths.Targets()` entry, plus `%APPDATA%\Cursor\mcp.json`
when `APPDATA` is set: earlier Windows installs wrote Cursor's entry there, a
file Cursor never reads (it reads `~/.cursor/mcp.json` on every OS). Other
servers in each file are kept.

### Per-workspace data

The list of workspaces comes from `~/.ragcode/roots.json` (a JSON array of
paths, maintained by the [engine](../../engine/README.md)); read with
`engine.ReadRoots`, so a UTF-8 BOM is accepted); an invalid file prints a
warning and no per-workspace folder is removed. For each root:

- **Pointer lines.** For every path in `engine.PointerFiles(root)` (the agent
  instruction files and `.cursor/rules/ragcode.mdc`), lines equal to
  `engine.IDEPointer` are removed. `ragcode.mdc` is deleted when only its
  front matter (`---\nalwaysApply: true\n---\n`) is left. Symlinks are never
  followed, like the writer, and a path that is not a regular file (a FIFO
  would block the read forever) is skipped.
- **`<root>/.ragcode`** (with `RAGCODE.md`) is deleted. Without `Yes` the user
  is asked `Remove <dir>? [y/N]`; anything but `y`/`yes` keeps it.

### Global directory

The default `~/.ragcode` is removed recursively: binary, `config.yaml`, logs,
`roots.json`, the runtime, the model and every index under `index/`. A
directory set by `RAGCODE_HOME` may hold other files: only the ones RagCode
writes are removed (`owned`), then the directories left empty, and a warning
names the directory when something else is left in it.
Because `RAGCODE_HOME` is user input, the directory is **not** removed when it
resolves (following symlinks) to the user's home directory or one of its
parents (`/home`), or is a filesystem root; a warning tells the user to check `RAGCODE_HOME`.

On Windows the running `rag-code-mcp.exe` cannot delete itself, so
`rag-code-mcp -uninstall` there leaves a warning for that file.

### PATH line

From `~/.bashrc` and `~/.zshrc`, only the exact two-line pair the installer
wrote is removed: `# RagCode MCP` immediately followed by
`export PATH="<home>/bin:$PATH"`. A lone `# RagCode MCP` line or a different
export is kept. On Windows the installer changed no PATH, so there is nothing
to undo.

### Docker (`-docker`)

RagCode no longer uses Docker; the flag removes what earlier versions left.
For `ragcode-qdrant` (v1) and `ragcode-ollama` (earlier v2):
`docker rm -f <name>` then `docker volume rm <name>`. For `ragcode-ollama` the
container goes through `RemoveOllama` (a container that is not RagCode's is
left, with a warning), and the volume is then removed by name even without a
container, because this flag is the explicit request; a refusal from Docker
is shown. Removing that volume deletes the models Ollama had downloaded. A
host directory given to the old installer with `-models-dir` is not touched.

## Known limitations

- Continue's dedicated file `~/.continue/mcpServers/ragcode.json` is left as
  `{"mcpServers": {}}` instead of being deleted.
- Zed's default `settings.json` is JSONC, which counts as invalid JSON here, so
  on a typical Zed setup the entry is neither written nor removed; a warning
  says so.

## Usage

```go
err := uninstall.Run(ctx, uninstall.Options{Yes: true, Docker: true})
```

```bash
rag-code-install -uninstall -y -docker
~/.ragcode/bin/rag-code-mcp -uninstall   # asks for each workspace
```

## Testing

```bash
go test ./internal/uninstall/
```

`stop_unix_test.go` has the build tag `!windows`. The other tests use shell
scripts (a fake `docker`) and skip on Windows. All tests run against a
temporary `HOME` with `RAGCODE_HOME` cleared or pointed at a temp directory.

## See also

- [internal](../README.md)
- [install](../install/README.md): what is being undone
- [idepaths](../idepaths/README.md): the IDE config files
- [engine](../../engine/README.md): `WriteIDERules`, `roots.json`
- [cmd/rag-code-install](../../cmd/rag-code-install/README.md), [cmd/rag-code-mcp](../../cmd/rag-code-mcp/README.md): the `-uninstall` flags
