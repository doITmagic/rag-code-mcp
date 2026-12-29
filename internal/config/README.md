[RagCode](../../README.md) › [internal](../README.md) › config

# config

Package `config` loads RagCode's one configuration file,
`~/.ragcode/config.yaml`. It also provides the process logger and the log
file, which several server processes can write at the same time.

One file serves the whole machine. There are no settings per workspace. The
server reads the file once, at start, so a change takes effect after the MCP
client restarts it.

## Where it sits

```mermaid
graph LR
    MAIN[cmd/rag-code-mcp] -->|Load, NewLogger, OpenLogFile| CFG[config]
    INST[internal/install] -->|Load, HomeDir| CFG
    APP[internal/app] -->|Config, HomeDir| CFG
    LL[internal/llama] -->|Config, HomeDir| CFG
    ENG[engine] -->|Config, HomeDir| CFG
    TOOLS[tools] -->|Config| CFG
    REST[index, internal/update,<br/>internal/uninstall] -->|HomeDir| CFG
```

`config` imports no other package of the module, so that all of them can
import it.

## Files

| File | Contents |
|:---|:---|
| `config.go` | `Config`, its defaults, loading and validation, `HomeDir`, `Redacted`. |
| `default.yaml` | The commented file written to `config.yaml` on first run. It is embedded in the binary. |
| `log.go` | The logger and the rotating log file. |

A new key goes into three places: `Config`, `Default()` and `default.yaml`. A
test fails when the last two disagree.

## Configuration keys

A missing key keeps its default. Unknown keys are ignored, so the config file
of an older RagCode still loads, but a mistyped key goes unnoticed too.

| YAML key | Default | Meaning |
|:---|:---|:---|
| `embed_runtime` | `auto` | Which llama.cpp build runs the model: `auto`, `cpu` or `vulkan`. |
| `embed_model` | empty | Absolute path of your own `.gguf` model, instead of the downloaded one. See [below](#embed_model). |
| `llama_server` | empty | Absolute path of your own `llama-server` binary, instead of the downloaded one. |
| `embed_threads` | a third of the logical CPUs, at least 2 | CPU threads for the model. `0` lets llama.cpp choose, which means every performance core. |
| `embed_max_tokens` | `2048` in a new `config.yaml`; `8192` when the file does not have the key | How much of one symbol the model reads, from `256` to `32768` tokens. See [below](#embed_max_tokens). |
| `embed_idle_stop` | `30m` | How long the model stays loaded after the last use, [also by another session](../../embed/README.md#one-server-for-several-processes). At most 2 minutes [after an index run that read long texts](../../embed/README.md#idle-stop). At least `1m`, or `0` for never stopping. |
| `embed_warm_start` | `false` | Load the model in the background at start. It downloads nothing, and needs twice `min_free_memory_mb` of free memory. |
| `min_free_memory_mb` | `750` | Free memory needed to load the model. See [below](#min_free_memory_mb). |
| `log_level` | `info` | `debug`, `info`, `warn` or `error`. |
| `log_max_size_mb` | `10` | Size at which the log file is rotated. Must be positive. |
| `exclude_patterns` | `node_modules`, `vendor`, `target`, `build`, `dist`, `__pycache__` | Directories that are not indexed or watched, at any depth. These are exact names, not glob patterns. Hidden directories are always skipped. |
| `max_files` | `20000` | A workspace with more indexable files than this is not indexed. `0` means no limit. |
| `allowed_workspace_paths` | empty | When set, only workspaces under these absolute paths can be used. |
| `auto_index` | `true` | Index a workspace on first use, at server start and when files change. With `false`, indexing is left to `rag_index_workspace`. |
| `watch_enabled` | `true` | Watch indexed workspaces for changes. Needs `auto_index`. |
| `watch_debounce` | `1s` | How long the watcher waits for changes to settle. |
| `auto_create_ide_rules` | `true` | Let `rag_index_workspace` write `.ragcode/RAGCODE.md` in the workspace, and a pointer line to it in the rule files of the AI clients. |
| `auto_update` | `true` | Install newer releases at server start. See [update](../update/README.md). |
| `update_source` | empty | Where releases come from. Empty means GitHub. For testing, a directory with the release archive and `checksums.txt`, or a URL that answers like the GitHub release API. |

Some behaviour is easy to trip over:

- A list in the file replaces the default list. To add one directory to
  `exclude_patterns`, repeat the others. An empty `exclude_patterns:` turns
  off all exclusions by name except hidden directories.
- Durations need a unit: `30m`, `1s`. Only `0` works without one.
- Numbers must not be negative.
- `embed_threads`, `embed_model` and `llama_server` are commented out in
  `default.yaml`. The file would otherwise pin the CPU count or a path of the
  machine it was written on.

`auto` picks Vulkan when it finds an NVIDIA driver and a Vulkan loader, and
the CPU otherwise. With `auto`, only an NVIDIA
card is used. macOS has a single build, with Metal. See
[llama](../llama/README.md).

With `embed_idle_stop: 0`, a RagCode killed on Windows or macOS leaves its
model server running until the next RagCode start removes it.

`max_files` protects against a wrong root, such as a home directory, which
could cost hours of embedding. Only a [full run](../../engine/README.md#job-queue)
counts the files. A files run, which the watcher queues for an edit, does not.

### `embed_model`

The index stores which model made it. A different model file therefore
re-embeds every workspace after a restart, even under the same file name.
[llama](../llama/README.md#model-name-and-the-index) explains how RagCode tells
two files apart, and which edits it misses.

Change the file while RagCode is stopped. If it is replaced while RagCode runs,
[loading it is refused](../../embed/README.md#model-check) until you restart
RagCode or put the old file back.

### `embed_max_tokens`

One token is about 3 to 4 bytes of code, so 2048 tokens cover a function, class
or section of roughly 6 KB. A longer symbol is found by its first part only. Its
stored content stays complete, and a search for a name or a text still finds it.

In 13 projects with 187,000 symbols, 1.2% were longer than 6 KB. A search that
describes something deep inside such a symbol rarely finds it at any limit: it
was among the first 10 results in 8% of the cases with 8192 tokens, 7% with 4096
and 5% with 2048. In exchange, one symbol keeps a laptop processor busy for about
10 seconds instead of a minute, during which a search has to wait, and the
embedding server stays under 0.7 GB instead of 1.5 GB.

v2.0.0 and v2.0.1 wrote `8192` into `config.yaml`. That value stays, and so does
the index made with it.

The built-in model takes at most 8192 tokens, so a higher value is refused
unless `embed_model` is set. With your own model, use its context length. A
higher value is harmless for the result, but each long symbol then costs an
extra refused request.

The [embed README](../../embed/README.md#speed-on-one-machine) has more
measurements.

Changing the value re-embeds each workspace on its next index run.

### `min_free_memory_mb`

With less free memory than this, a call that has to load the model answers
`low_memory` instead of making the machine swap. `0` turns the check off.

The check covers loading only. A model already loaded is not checked again,
and a long symbol can raise its memory later. On a CPU machine short of
memory, lower `embed_max_tokens` as well.

### Environment overrides

| Variable | Overrides |
|:---|:---|
| `RAGCODE_EMBED_RUNTIME` | `embed_runtime` |
| `RAGCODE_EMBED_MODEL` | `embed_model` |
| `RAGCODE_LLAMA_SERVER` | `llama_server` |
| `MCP_LOG_LEVEL` | `log_level` |
| `RAGCODE_UPDATE_SOURCE` | `update_source` |
| `RAGCODE_ALLOWED_PATHS` | `allowed_workspace_paths`, as a list separated by `:`, or by `;` on Windows |
| `RAGCODE_HOME` | No key. It moves the whole `~/.ragcode` directory. |

The environment wins over the file, and the server's `-log-level` flag wins
over both. An empty variable changes nothing.

A `RAGCODE_ALLOWED_PATHS` that holds only separators or spaces is refused and the
server does not start, because an empty list would allow every path.

## Key functions

### `HomeDir() string` and `DefaultPath() string`

`HomeDir` returns `$RAGCODE_HOME` or `~/.ragcode`. Build every path under the
RagCode directory from it, never from the user's home. The result is always
absolute, because `llama-server` runs in its own directory and would not find
a relative path.

### `Load(path string) (Config, error)`

`Load` starts from `Default()`, applies the file, then the environment, and
validates the result. When the file is missing, it writes `default.yaml`
there and creates the directory.

On error it also returns the partly filled `Config`. Do not use it.

### `Validate() error`

Returns the first invalid field. `Load` already calls it. Call it again after
you change a field by hand, as the server does for `-log-level`.

### `Redacted(raw string) string`

Hides the password in a `user:password@` URL. Use it for `update_source` in
every message and log line. In a mistyped URL that cannot be parsed, it hides
everything before the last `@`. A user name without a password is hidden too,
since it is often a token, as in `https://<token>@host`.

### `NewLogger(level string, w io.Writer) *slog.Logger`

Returns a text logger. An unknown level becomes `info` without an error, so
validate the level first.

## Log file and rotation

`OpenLogFile(path, maxMB)` opens the file for appending. A file over the limit
is renamed to `<path>.1`, which replaces the previous backup. The size is
checked at open and then every 1000 writes, so the file can grow past the
limit in between.

Several server processes write to the same file, and any of them may rotate
it. Before each write, the writer checks that the path still leads to the file
it holds open, and reopens it if not. Otherwise it would go on writing to the
renamed backup. A log file that was deleted is created again the same way.

On Windows, a file that another process holds open cannot be renamed. The two
moments of rotation handle this differently:

- During writes the failure is ignored. The file keeps growing, and the
  rotation is tried again 1000 writes later.
- At open, `OpenLogFile` returns the error. The server then logs to stderr
  for as long as it runs.

## Testing

```bash
go test ./internal/config/
```

`zz_verify_test.go` holds the odd inputs: wrong types, unwritable directories,
concurrent writes during a rotation. No test touches the real `~/.ragcode`.

## See also

- [cmd/rag-code-mcp](../../cmd/rag-code-mcp/README.md): loads the config and opens the log
- [engine](../../engine/README.md): indexing, watching and allowed paths
- [embed](../../embed/README.md): what the `embed_*` keys do to `llama-server`
