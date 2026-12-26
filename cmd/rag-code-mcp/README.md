[RagCode](../../README.md) › [cmd](../README.md) › rag-code-mcp

# rag-code-mcp (the MCP server binary)

This is the program an AI client starts to talk to RagCode. It loads the
configuration, opens the log file, builds the server with
[`internal/app`](../../internal/app/README.md) and serves MCP until it is
stopped.

The same program, under the name `ragcode`, answers the
[terminal commands](#terminal-commands) and exits.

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
| `memlimit_test.go` | The memory limit, `GOMEMLIMIT` and `GOGC`. |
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

Go accepts both `-flag` and `--flag`. The first argument that is no flag must be
one of the terminal commands. Anything else is refused with exit code 2, because
Go stops parsing there and would silently ignore every flag after it.

## Terminal commands

| Command | Answer |
|:---|:---|
| `show NAME...` | The code of functions, methods and types, and who uses each. |
| `show FILE...`, `show FILE:10-40...` | The outline of a file, or some of its lines. |
| `uses NAME...` | Every reference, as `rag_find_usages` finds them. |
| `callers NAME...` | The callers, up to four levels, as `rag_call_hierarchy` finds them. |
| `find "TEXT"...` | A search by meaning, words or exact code, as in `rag_search`. |

A name may be `send`, `User.send`, a qualified name, or `path/file.go:send`. A
command takes no options. `ragcode` alone, or with `-h`, prints the usage. What an
answer holds is described in [tools](../../tools/README.md#terminal-commands).

`command` in `main.go` looks for the project upwards from the current directory: the
first directory that is in `roots.json`. Outside an indexed project it says so and
exits with 2. It reads the index the servers keep and starts no index run and no file
watcher, so with no server running the index may be older than the files. The code it
shows always comes from the files. `find` needs the embedding model: it uses the one
of a running server, or loads it for this call.

`~/.ragcode/bin/ragcode` is a link to the server binary.
[`update.LinkCommand`](../../internal/update/README.md#key-types-and-functions) makes
it, at install and at every start of the installed server.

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
    opt this is ~/.ragcode/bin/rag-code-mcp
        M->>M: update.LinkCommand (the command ragcode)
    end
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

`setMemoryLimit` makes the garbage collector run when the heap has grown by half
instead of doubling, and sets the Go runtime's soft memory limit to 256 MiB,
twice what one parse may hold (`parser.ParseMemoryBudget`). The limit does not
cap the process: a large workspace can go over it. Set `GOGC` and `GOMEMLIMIT` to
choose other values. Neither applies to `llama-server`, which is a separate
process.

Near the limit the collector runs more often and parsing gets slower. Do not set
`GOMEMLIMIT` much lower on a slow computer: the parse of a large file can then
run into its [timeout](../../parser/README.md#tree-sitter-helpers-tsgo), and the
file counts as failed.

Resident memory of the server process, without `llama-server`, on two cores
(Linux, i9-14900K, 2026-12-25), with an embedder that takes 100 ms per text:

| Project | Files | Symbols | Peak, while parsing | While embedding |
|:---|---:|---:|---:|---:|
| bookstack | 2285 | 11,859 | 121 MB | 64 MB |
| paperless-ngx | 1098 | 11,653 | 124 MB | 60 MB |
| excalidraw | 962 | 35,493 | 203 MB | 77 MB |

The last column is the median; it grows with the number of symbols, because the
names of all of them are held until the run ends. With an embedder that answers
in 2 ms it is up to 100 MB: freed memory goes back only every 10 seconds. After
a run the process holds 45 to 55 MB. About 24 MB of every figure is the program
file itself. Go files need less, because they do not go through tree-sitter:
nomad, with 3290 files and 30,782 symbols, peaked at 159 MB.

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
