[RagCode](../../README.md) › [cmd](../README.md) › rag-code-mcp

# rag-code-mcp (the MCP server binary)

This is the program an AI client starts to talk to RagCode. It loads the
configuration, opens the log file, builds the server with
[`internal/app`](../../internal/app/README.md) and serves MCP until it is
stopped.

`main.go` holds only what belongs to the process: flags, signals, the memory
limit, the choice between stdio and HTTP, and shutdown. It also starts the
automatic update and the cleanup of the old Ollama container.

## Where it sits

```mermaid
graph TD
    IDE[AI client] -->|stdio or HTTP| MAIN[rag-code-mcp main]
    MAIN --> CFG[internal/config<br/>Load, NewLogger, OpenLogFile]
    MAIN --> APP[internal/app<br/>New, Warm, Close]
    MAIN -->|-update, autoUpdate| UPD[internal/update]
    MAIN -->|-uninstall, removeOllama| UN[internal/uninstall]
    APP --> ENG[engine]
    APP --> TOOLS[tools]
    MAIN -->|go Engine.Resume| ENG
```

The client gets the command and its `--config` argument from the MCP config
that [`internal/idepaths`](../../internal/idepaths/README.md) wrote.

## Files

Everything is in `main.go`.

| Test file | Notes |
|:---|:---|
| `main_test.go` | Version line, `/health`, end of stdin, warm start. |
| `memlimit_test.go` | The memory limit and `GOMEMLIMIT`. |
| `zz_verify_test.go` | HTTP serving, bad config and flags, and the removal of the Ollama container. The removal tests put a fake `docker` script on `PATH` and are skipped on Windows. |

## Flags

| Flag | Default | Meaning |
|:---|:---|:---|
| `-config` | `~/.ragcode/config.yaml` | Configuration file. It is created from the built-in default when missing. |
| `-http` | empty | Serve Streamable HTTP on this address, for example `127.0.0.1:39000`, instead of stdio. |
| `-log-level` | empty | `debug`, `info`, `warn` or `error`. Overrides the config file and the environment. |
| `-version` | `false` | Print `rag-code-mcp <Version>` and exit. |
| `-uninstall` | `false` | Remove RagCode and exit. It asks before it deletes the `.ragcode` directory of each workspace. See [uninstall](../../internal/uninstall/README.md). |
| `-update` | `false` | Install a newer release over `~/.ragcode/bin/rag-code-mcp`, print the outcome and exit. See [update](../../internal/update/README.md). |

`-update` works even with `auto_update` off, and asks the release source
directly instead of using the daily cache. If another process is installing an
update at that moment, it says so and exits with 1.

Go accepts both `-flag` and `--flag`. A positional argument is refused with
exit code 2, because Go stops parsing at the first one and would silently
ignore every flag after it.

## Startup sequence

```mermaid
sequenceDiagram
    participant M as main
    participant C as config
    participant A as app
    participant E as engine
    M->>M: setMemoryLimit
    M->>C: Load(-config)
    M->>M: apply -log-level
    M->>C: OpenLogFile, NewLogger
    M->>A: New(Options{Config, Version, Log})
    opt this is ~/.ragcode/bin/rag-code-mcp
        M->>M: update.Remember(installed binary)
        M->>M: go removeOllama
    end
    opt auto_update
        M->>M: go autoUpdate (returns unless this is the installed binary)
    end
    M->>A: go Warm(ctx)
    alt stdio
        M->>E: go Resume(ctx)
        M->>A: Server.Run(ctx, stdin/stdout)
    else -http
        M->>M: go ListenAndServe
        M->>E: go Resume(ctx)
    end
    Note over M: a signal, or end of stdin, closes the engine
    M->>A: Close (waits for the engine)
```

## Behaviour details

### stdout is reserved

With stdio, stdout carries the MCP protocol. Anything else printed there
breaks the client, so logs go to `$RAGCODE_HOME/logs/ragcode.log`, by default
`~/.ragcode/logs/ragcode.log`.

When the log file cannot be opened, the server prints
`logging to stderr: <err>` and logs to stderr. When the `logs` directory
cannot be created, it does the same without the message.

### One shared log file

There is usually one server process per open client window, and all of them
append to the same file. Every line carries `pid=<n>`. A `client connected`
line, written by [`internal/app`](../../internal/app/README.md), says which
client a process belongs to. Rotation is described in
[config](../../internal/config/README.md#log-file-and-rotation).

### Memory limit

`setMemoryLimit` sets the Go runtime's soft memory limit to 1 GiB. Without it,
parallel parsing left 1.3 to 5 GB resident for minutes during indexing. The
limit makes the garbage collector work harder but does not cap the process.
Set `GOMEMLIMIT` to choose another value. It does not apply to
`llama-server`, which is a separate process.

### Catch-up indexing

`Engine.Resume` runs in the background once the server is built. With
`auto_index` on, it queues a run for each known workspace that was indexed
before, to pick up edits made while no server was running. See
[engine](../../engine/README.md#catch-up-on-start-resume).

### Warm start

With `embed_warm_start` on, `App.Warm` loads the embedding model in the
background, so the first search finds it loaded. A search that arrives during
the load waits for that same load. Nothing is loaded when another RagCode
process already has a model this one can
[search with](../../embed/README.md#one-server-for-several-processes).

### Automatic update

With `auto_update` on, which is the default, `autoUpdate` runs in the
background at start. It does nothing unless the running binary is the
installed one, so a development build or a copy elsewhere never replaces it.

The outcome goes to the log as
`update: installed; restart the MCP clients to use it` or `update: failed`.
How often GitHub is asked, how a download is checked and what happens to the
servers already running is described in
[internal/update](../../internal/update/README.md#automatic-update).

### The container of the Ollama versions

The v2 pre-releases embedded through Ollama, in a Docker container named
`ragcode-ollama` created with `--restart always`. An automatic update replaces
only the binary and never runs the installer. The server therefore removes
that container itself, or it would hold its memory forever.

`removeOllama` runs in the background at start, only in the installed binary,
and gives Docker one minute. `uninstall.FindOllama` decides whether the
container [is RagCode's](../../internal/uninstall/README.md#removeollamactx-outcome-error).
Any other container of that name is left alone, with a warning in the log.

Two empty files in `~/.ragcode/cache` record the progress:

| File | Meaning |
|:---|:---|
| `ollama-volume-pending` | The volume `ragcode-ollama` was mounted by RagCode's container and still has to go. It is written before the container is removed. |
| `ollama-removed` | Nothing is left to do, and Docker is not asked again. |

The order matters. Once the container is gone, only the pending file proves
that the volume was RagCode's. If the server dies in between, the next start
finds the file and removes the volume. A volume without that proof is kept.
The [installer](../../internal/install/README.md#earlier-ollama-install) does
the same cleanup and must keep the same order.

When Docker is missing, does not answer or refuses a removal, no
`ollama-removed` is written and the next start tries again.

An old server that is still running loses its embedder when the container
goes. Its client has to restart it.

### HTTP mode

| Route | Response |
|:---|:---|
| `GET /health` | `{"version": "<Version>", "pid": <pid>}` |
| `POST /` | The MCP Streamable HTTP endpoint. Any other path reaches it too. |

The endpoint is stateless: it keeps no session between requests. It offers no
server-to-client stream either, so a `GET` gets 405.

**There is no authentication and no TLS. Bind it to a loopback address.**

Request headers must arrive within 10 s. A listen error, such as a port
already in use, ends the process with exit status 1.

### Shutdown

`SIGINT` and `SIGTERM` stop the server. With stdio, so does the end of stdin,
which means that the client has exited.

The engine is closed first. The SDK waits for tool calls in progress, and a
call that is still setting up file watches on a large tree could hold the
process for a long time. A closed engine refuses new watches, so such a call
ends.

`app.Close` then waits for the engine without a time limit. A run that is
being cancelled must finish writing its state, however slow the disk is. The
store is closed last.

A normal stop logs `rag-code-mcp stopped` and exits with 0. In HTTP mode,
requests in progress get 10 s to finish (`closeTimeout`). If one is still open
after that, the server logs a warning, closes the connection and exits with 0.

### Version

`Version` is `dev` unless the build sets it with
`-ldflags "-X main.Version=v2.x.y"`. It appears in `-version`, `/health`, the
MCP `initialize` result and `rag_server_info`.

## Usage

```bash
# What a client runs:
~/.ragcode/bin/rag-code-mcp --config ~/.ragcode/config.yaml

# HTTP, for clients that take a URL:
rag-code-mcp -http 127.0.0.1:39000 -log-level debug
curl -s http://127.0.0.1:39000/health
```

## Testing

```bash
go test ./cmd/rag-code-mcp/
```

The tests set `RAGCODE_HOME` to a temporary directory. They never load a model
and never call the real `docker`.

## See also

- [internal/app](../../internal/app/README.md): the server this binary runs
- [internal/config](../../internal/config/README.md): configuration and log file
- [tools](../../tools/README.md): the MCP tools the server exposes
