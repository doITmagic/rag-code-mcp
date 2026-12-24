[RagCode](../../README.md) › [internal](../README.md) › uninstall

# uninstall

Package `uninstall` removes RagCode from the machine: the running servers, the
client entries, the files RagCode wrote in each workspace, `~/.ragcode` with every
index, and the PATH line.

Both binaries call it. [`rag-code-install -uninstall`](../../cmd/rag-code-install/README.md)
accepts `-y` and `-docker`. [`rag-code-mcp -uninstall`](../../cmd/rag-code-mcp/README.md)
always asks about workspace data and never touches Docker.

The package also holds a few helpers for the installer and the server: where the
binary is installed, how to stop it, and how to remove the Ollama container that
v1 and the v2 pre-releases created.

## Where it sits

```mermaid
graph LR
    I[cmd/rag-code-install] -->|Run| UN[uninstall]
    S[cmd/rag-code-mcp] -->|Run, Binary, Ollama steps| UN
    IN[internal/install] -->|Ask, Mark, Binary, StopProcess, Ollama steps| UN
    UN -->|HomeDir| CFG[internal/config]
    UN -->|Targets, Remove| IDE[internal/idepaths]
    UN -->|ReadRoots, PointerFiles, IDEPointer| ENG[engine]
    UN -->|ServerPaths, ModelName| LL[internal/llama]
    UN -->|pgrep/kill or Win32 process API| OS[OS tools]
    UN -->|container and volume removal| DOCKER[docker CLI]
```

"Ollama steps" are `FindOllama`, `DropOllamaContainer` and `RemoveOllamaVolume`.

## Files

| File | Contents |
|:---|:---|
| `uninstall.go` | `Run`, `Binary`, `StopProcess`, the Ollama functions and the helpers of each step |
| `stop_windows.go` | `stopWindows`, the Windows half of `StopProcess` |
| `stop_other.go` | an empty `stopWindows` for the other systems |

## Key types and functions

### `Run(ctx, Options) error`

`Options.Yes` deletes each workspace's `.ragcode` without asking.
`Options.Docker` also removes the containers of earlier versions. `In` and `Out`
default to stdin and stdout.

A step that cannot be done prints a warning and the run continues. All questions
come before the first change. `Run` returns an error only when it needs an answer
and `In` is closed or the context is cancelled (Ctrl+C). Nothing is changed then.
A context cancelled after the questions does not stop the run.

### `Ask(ctx, in, out, question) (string, error)`

Prints the question and returns the answer in lower case. The installer uses it
too. A cancelled context ends the wait. On a Windows console Ctrl+C also ends the
read as if the input were closed, so after a failed read `Ask` waits up to half a
second for the cancellation.

### `Mark(w, color, s) string`

Colours the sign in front of a message, for this package and the installer. Only
a terminal gets colours, and none when `NO_COLOR` is set.

### `Binary(home string) string`

The path of the installed server: `<home>/bin/rag-code-mcp`, with `.exe` on
Windows. The installer, the updater call in the server and the uninstaller all
take the path from here.

### `RemoveOllama(ctx) (Outcome, error)`

Removes the container `ragcode-ollama` and its volume. RagCode never labelled
that container, so `FindOllama` identifies it by two properties: the image is
`ollama/ollama` (any tag, digest or registry prefix) and something is mounted at
`/root/.ollama`.

| `Outcome` | Meaning |
|:---|:---|
| `Absent` | no container with that name |
| `Ours` | RagCode's container, still there |
| `Foreign` | another container under that name; it is never touched |
| `Removed` | RagCode's container, removed |

The volume is removed only when it is the named volume `ragcode-ollama` and this
container mounted it. A host directory belongs to the user. A volume without a
container is left, because nothing proves whose it is.

When Docker refuses a removal, the code checks whether the object is gone
anyway, and counts that as success. Otherwise the error carries Docker's answer.
`Removed` together with an error means that only the volume is left.
`ErrNoDocker` means Docker could not be asked: it is not on `PATH`, or the daemon
did not answer.

Only `Run` uses `RemoveOllama`. The
[installer](../install/README.md#earlier-ollama-install) and the
[server](../../cmd/rag-code-mcp/README.md#the-container-of-the-ollama-versions)
call the three steps themselves, because they save a file between them that
proves the volume is RagCode's.

### `StopProcess(ctx, binary string)`

Stops every running instance of `binary` except the current process. It is best
effort and reports nothing. It does nothing when the file does not exist.

On Linux and macOS it finds the processes with `pgrep -f`, anchored so that the
command line must start with the full path. A shell or a `tail` that only
mentions the path is left alone. A server started by its bare name is not found
either. The processes get `SIGTERM`, and `SIGKILL` if they are still alive after
5 seconds.

On Windows it compares the image path of each process with `binary`, so a
`rag-code-mcp.exe` running from another folder is left alone. The matching ones
are terminated, with up to 5 seconds of waiting for each.

## The steps

```mermaid
flowchart TD
    Q[ask for each root/.ragcode, unless -y] --> A[StopProcess ~/.ragcode/bin/rag-code-mcp<br/>and the llama-server of each runtime variant] --> B[idepaths: Remove ragcode from every client]
    B --> C[for each root in ~/.ragcode/roots.json]
    C --> C1[strip pointer line from instruction files]
    C1 --> C2{root/.ragcode exists?}
    C2 -- yes --> C3[delete if the answer was yes or -y]
    C --> D[delete ~/.ragcode, with safety check]
    D --> E[strip PATH pair from .bashrc and .zshrc]
    E --> F{-docker?}
    F -- yes --> G[docker rm -f and volume rm of ragcode-qdrant;<br/>RemoveOllama, then volume rm ragcode-ollama]
```

The `llama-server` processes are stopped separately because one can outlive a
RagCode process that was killed.

### IDE entries

`Remove` runs for every [`idepaths`](../idepaths/README.md) target. When
`APPDATA` is set, `%APPDATA%\Cursor\mcp.json` is cleaned too: earlier Windows
installs wrote Cursor's entry there, although Cursor never reads that file.

### Per-workspace data

The workspaces come from `roots.json`, which the [engine](../../engine/README.md)
maintains. If that file is invalid, no workspace is cleaned. A warning says so,
and the file itself is then deleted with the rest of `~/.ragcode`.

For each workspace two things are removed:

- The line `engine.IDEPointer`, from every file in `engine.PointerFiles(root)`.
  These are the agent instruction files, such as `CLAUDE.md`, and
  `.cursor/rules/ragcode.mdc`. The latter is deleted when only its front matter
  is left. A file that is a symlink is skipped, and so is one whose directory
  resolves outside the workspace. Anything else that is not a regular file is
  skipped too, because reading a FIFO would block forever.
- The directory `<root>/.ragcode`. Without `Yes` the user is asked
  `Remove <dir>? [y/N]` at the start of the run. Answering no keeps the
  directory, but the pointer lines are still removed.

### Global directory

The default `~/.ragcode` is deleted whole.

A directory set with `RAGCODE_HOME` may hold other files, so only what RagCode
writes is removed from it, followed by the directories left empty. A warning
names the directory if something remains. The patterns are in the variable
`owned`. **When RagCode starts writing a new file under its home, add it to
`owned`**, or it is left behind on such installs. A new directory also goes in
the list at the end of `removeHome`.

The directory is not touched at all when it is a filesystem root, the user's
home directory or a parent of it, with symlinks resolved. A warning then asks
the user to check `RAGCODE_HOME`.

On Windows a running program cannot delete itself, so `rag-code-mcp -uninstall`
leaves its own `.exe` behind, with a warning.

### PATH line

Only the exact pair of lines the installer wrote is removed from `~/.bashrc` and
`~/.zshrc`: `# RagCode MCP` directly followed by the matching `export`. On
Windows the installer changes no PATH. An entry the user added there by hand
stays.

### Docker (`-docker`)

RagCode no longer uses Docker. The flag removes the containers and volumes of
earlier versions: `ragcode-qdrant` from v1, and `ragcode-ollama` from v1 and the
v2 pre-releases. A host directory that held the models is not touched.

A `ragcode-ollama` container that is not RagCode's is left, with a warning. The
volume `ragcode-ollama`, which holds the downloaded models, is removed by name
even when no container proves it is RagCode's, because the flag is an explicit
request.

## Known limitations

- Continue's file `~/.continue/mcpServers/ragcode.json` is left as
  `{"mcpServers": {}}` instead of being deleted.
- Zed's `settings.json` usually contains comments, which count as invalid JSON
  here. The entry can then be neither written nor removed, and a warning says so.

## Testing

```bash
go test ./internal/uninstall/
```

The tests run against a temporary `HOME`. Those that need shell scripts, such as
the fake `docker`, skip on Windows. Three files have build tags: `fifo_test.go`
(`unix`), `stop_unix_test.go` (`!windows`) and `stop_windows_test.go`
(`windows`). `prompt_test.go` covers Ctrl+C at a question and the colours.
`zz_verify_test.go` covers damaged input, a closed stdin and the
protection of a custom `RAGCODE_HOME`.

## See also

- [install](../install/README.md): what is being undone
- [engine](../../engine/README.md): `WriteIDERules`, which adds the pointer lines
