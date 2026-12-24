[RagCode](../../README.md) › [cmd](../README.md) › rag-code-mcp

# rag-code-mcp (the MCP server binary)

`rag-code-mcp` is the program AI clients (Claude Code, Cursor, VS Code, Zed,
...) start to talk to RagCode. It loads the configuration, opens the log file,
builds the server with [`internal/app`](../../internal/app/README.md) and then
serves MCP until it is stopped.

It exists as its own tiny `main` package so that everything worth testing
lives in importable packages; this file only decides *how* to serve
(stdio or HTTP) and handles process-level concerns: flags, signals, memory
limit, logging destination and shutdown.

## Where it sits

```mermaid
graph TD
    IDE[AI client / IDE] -->|stdio or HTTP| MAIN[rag-code-mcp main]
    MAIN --> CFG[internal/config<br/>Load, NewLogger, OpenLogFile]
    MAIN --> APP[internal/app<br/>New, Close]
    MAIN -->|-uninstall| UN[internal/uninstall]
    APP --> ENG[engine]
    APP --> TOOLS[tools]
    MAIN -->|go Engine.Resume| ENG
```

- **Called by:** the IDE (the command and `--config` argument are written into
  its MCP config by [`internal/idepaths`](../../internal/idepaths/README.md)),
  or by hand.
- **Calls:** [`internal/config`](../../internal/config/README.md),
  [`internal/app`](../../internal/app/README.md),
  [`internal/uninstall`](../../internal/uninstall/README.md), the
  [`engine`](../../engine/README.md) (`Resume`) and the MCP go-sdk transports.

## Files

| File | Contents |
|:---|:---|
| `main.go` | Flags, `main`, `run` (remembers the installed binary for the restart note), `updateNow` (`-update`), `autoUpdate`, `removeOllama`, `sameFile`, `setMemoryLimit`, `httpHandler`, `serveHTTP`, `versionLine` and the build-time `Version` variable. |

Tests:

| File | Covers |
|:---|:---|
| `main_test.go` | `versionLine` output; `GET /health` returns the version and the PID as JSON; `onEOF` runs its hook when stdin ends. |
| `memlimit_test.go` | `setMemoryLimit` sets 1 GiB when `GOMEMLIMIT` is unset and leaves the runtime limit alone when it is set. |
| `zz_verify_test.go` | Verification tests: `serveHTTP` fails fast on an unusable address, serves `/health` and the MCP endpoint (not 404), and stops cleanly on context cancel; `run` returns a config error without touching the network; a mistyped `-log-level` flag is an error naming `log_level`, not a silent fall back to `info`. |

## Flags

| Flag | Default | Meaning |
|:---|:---|:---|
| `-config` | `~/.ragcode/config.yaml` (`config.DefaultPath()`) | Configuration file. Created from the built-in default when missing. |
| `-http` | empty | Serve Streamable HTTP on this address (for example `127.0.0.1:39000`) instead of stdio. |
| `-log-level` | empty | `debug`, `info`, `warn` or `error`; overrides `log_level` from the config. |
| `-version` | `false` | Print `rag-code-mcp <Version>` and exit. |
| `-uninstall` | `false` | Run the uninstaller (interactive: it asks before deleting each workspace's `.ragcode`) and exit. |
| `-update` | `false` | Install a newer release from `update_source` (GitHub when empty) over `~/.ragcode/bin/rag-code-mcp`, print the outcome and exit (a `user:password@` source is printed with the password as `xxxxx`). It skips the daily cache. See [update](../../internal/update/README.md). |

Go's `flag` package accepts both `-flag` and `--flag`; IDE configs use
`--config`. A positional argument is refused with exit code 2 (the flag parser
would otherwise stop at it and ignore every flag after it).

## Startup sequence

```mermaid
sequenceDiagram
    participant M as main
    participant C as config
    participant A as app
    participant E as engine
    M->>M: setMemoryLimit (1 GiB unless GOMEMLIMIT)
    M->>C: Load(-config)
    M->>M: apply -log-level
    M->>C: OpenLogFile(~/.ragcode/logs/ragcode.log)
    M->>C: NewLogger(level, file).With("pid", ...)
    M->>A: New(Options{Config, Version, Log})
    opt this is ~/.ragcode/bin/rag-code-mcp
        M->>M: update.Remember(installed binary)
        M->>M: go removeOllama (once per home)
        M->>M: go autoUpdate when auto_update (update.Latest, then update.Run)
    end
    M->>A: go Warm(ctx) when embed_warm_start
    alt stdio
        M->>E: go Resume(ctx)
        M->>A: Server.Run(ctx, stdin/stdout; EOF on stdin closes the engine)
    else -http
        M->>M: serveHTTP: ListenAndServe + go Resume(ctx)
    end
    Note over M: SIGINT / SIGTERM cancels ctx and closes the engine
    M->>A: Close (waits for the engine)
```

## Behaviour details

### stdout is reserved

With the stdio transport, stdout carries the MCP protocol. Nothing else writes
to it: logs go to `$RAGCODE_HOME/logs/ragcode.log` (default
`~/.ragcode/logs/ragcode.log`). If the log directory cannot be created the
logger falls back to stderr; if the file cannot be opened it prints
`logging to stderr: <err>` to stderr and continues.

### One shared log file

Every server process (one per IDE window, usually) appends to the same file.
Each line carries `pid=<n>`, and [`internal/app`](../../internal/app/README.md)
logs a `client connected` line naming the client per session. Size rotation
(`log_max_size_mb`, to `ragcode.log.1`) is done by
[`config.OpenLogFile`](../../internal/config/README.md#log-file-and-rotation).

### Memory limit

`setMemoryLimit` calls `debug.SetMemoryLimit(1 GiB)` unless the `GOMEMLIMIT`
environment variable is set (the Go runtime then applies that value itself).
Without it, parallel tree-sitter parsing during indexing could leave
1.3 to 5 GB of resident memory for minutes. This is a soft limit for the
garbage collector, not a hard cap. After the runs of a root the engine
returns the freed heap to the OS (`debug.FreeOSMemory`, see
[engine](../../engine/README.md), "Job queue").

### Catch-up indexing

After the server is built, `Engine.Resume` runs in a goroutine. It walks the
workspaces recorded in `~/.ragcode/roots.json` and, for those that were
indexed before and when `auto_index` is on, queues an incremental index. See
the [engine README](../../engine/README.md).

### Warm start

With `embed_warm_start` on, `run` starts `App.Warm` in a goroutine, before
the transport, so the model is loaded when the first search arrives. It never
delays a call: a search that comes while it loads waits for that load.

### Automatic update

With `auto_update` on (the default), `autoUpdate` runs in a goroutine after
the server starts, when the running binary is the installed one
(`os.SameFile` with `~/.ragcode/bin/rag-code-mcp`). With the default source
(the final releases; every release, pre-releases included, when this server
is itself a pre-release) it asks GitHub at most once a day (the `update.json`
cache shared with `rag_server_info`); a newer release is downloaded, checked against
`checksums.txt`, run once with `-version` and moved over the installed
binary. The log says `update: installed; restart the MCP clients to use it`
or `update: failed` (its `source` with the password of a `user:password@` URL as `xxxxx`). This process and the other running servers keep the old
binary until their client restarts them; each remembered the installed binary
at start, so once it is replaced their tool answers end with "RagCode was
updated on disk: restart this MCP server ...". Details in
[internal/update](../../internal/update/README.md).

### The container of the Ollama versions

Earlier v2 versions embedded through Ollama in a Docker container,
`ragcode-ollama`, created with `--restart always`. An automatic update
replaces only the binary and never runs the installer, so the new server
removes that container itself: when the running binary is the installed one,
`removeOllama` runs in a goroutine at start and calls
`uninstall.FindOllama` (`docker ps -a` for exactly that name, then
`docker container inspect`: it is RagCode's only with the image
`ollama/ollama` and a mount at `/root/.ollama`), with one minute at most. A
container that is not RagCode's is left and logged once as a warning. For
RagCode's it writes the empty file `~/.ragcode/cache/ollama-volume-pending`
when the container mounts the volume `ragcode-ollama` (a host directory is
never touched), then runs `docker rm -f` and `docker volume rm`. The empty
marker `~/.ragcode/cache/ollama-removed` is written only when nothing is left
to retry: the container is absent, is not RagCode's, or was removed with its
volume, and the server never asks again. Without `docker` on `PATH`, with a
daemon that is down, or after a removal that failed (logged as a warning),
there is no marker and the next start tries again; when only the volume is
left, the pending file is the proof that it was RagCode's and the retry
removes just the volume. A volume of that name with no container and no
pending file is left alone. A
build run from another path never touches Docker. A server of the old version
still running elsewhere loses its embedder when the container goes; its
client has to restart it.

### HTTP mode

`-http addr` serves:

| Route | Response |
|:---|:---|
| `GET /health` | `{"version": "<Version>", "pid": <pid>}` as JSON |
| `/` (any method) | The MCP Streamable HTTP endpoint, in **stateless** mode (no server-side session) |

`ReadHeaderTimeout` is 10 s. There is no authentication and no TLS: bind it to
a loopback address. A listen error (bad address, port taken) is returned at
once and the process exits with status 1.

### Shutdown

`SIGINT` and `SIGTERM` cancel the root context and close the engine at
once; so does the end of stdin (the client exited) with the stdio transport.
The SDK waits for in-flight tool calls before `Run` returns, and a call stuck
in a long watcher start walk would otherwise keep the process alive: a closed
engine refuses new watches, so the walk stops. The HTTP server gets 10 s
(`closeTimeout`) to drain, because a streaming client never closes its
connection by itself; then `app.Close` waits for the engine to stop (its
cancelled run returns; no clock, so a slow disk is not cut off) before the
store is closed. A cancelled context is a normal stop, not
an error: the process logs `rag-code-mcp stopped` and exits 0. Any other
serve error is logged and returned (exit status 1).

### Version

`Version` defaults to `dev`. Release builds set it with
`-ldflags "-X main.Version=v2.x.y"`. It is reported by `-version`,
`/health`, the MCP `initialize` result and `rag_server_info`.

## Usage

```bash
# What an IDE runs:
~/.ragcode/bin/rag-code-mcp --config ~/.ragcode/config.yaml

# HTTP for clients that prefer a URL:
rag-code-mcp -http 127.0.0.1:39000 -log-level debug
curl -s http://127.0.0.1:39000/health
```

## Testing

```bash
go test ./cmd/rag-code-mcp/
```

No build tags. The tests use an in-memory store and a fake embedder, set
`RAGCODE_HOME` to a temp directory and never start the embedding server.
`TestVerifyRemoveOllamaOnce` puts a fake `docker` script alone on `PATH` (the
real one is never run): a daemon that does not answer leaves no marker, the
container and volume are removed once, a home without the container is asked
once, and without `docker` nothing is concluded.

## See also

- [cmd](../README.md)
- [internal/app](../../internal/app/README.md): the server this binary runs
- [internal/config](../../internal/config/README.md): configuration and log file
- [internal/uninstall](../../internal/uninstall/README.md): `-uninstall`
- [tools](../../tools/README.md): the MCP tools the server exposes
