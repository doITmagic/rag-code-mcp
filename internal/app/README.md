[RagCode](../../README.md) › [internal](../README.md) › app

# app

Package `app` builds the RagCode MCP server from a configuration. It creates
the embedder, the store and the [`engine`](../../engine/README.md), and
registers the [`tools`](../../tools/README.md) on an `*mcp.Server`.

The real binary and the tests assemble the server through the same code.
[`cmd/rag-code-mcp`](../../cmd/rag-code-mcp/README.md) serves `App.Server`
over stdio or HTTP. Tests connect to it in memory, with an in-memory store and
a fake embedder.

## Where it sits

```mermaid
graph TD
    MAIN[cmd/rag-code-mcp] -->|New, Warm, Close| APP[app]
    TESTS[tests] -->|New with Store/Embedder| APP
    APP --> CFG[internal/config]
    APP -->|FromConfig| LLAMA[internal/llama]
    APP -->|NewLlama| EMBED[embed]
    APP -->|NewSQLite| STORE[store]
    APP -->|engine.New| ENG[engine]
    APP -->|tools.Register| TOOLS[tools]
    APP -.->|blank imports| P[parser/docs, gdscript, golang,<br/>javascript, php, python, web]
```

## Files

Everything is in `app.go`.

| Test file | Notes |
|:---|:---|
| `app_test.go` | The server over in-memory transports and stateless HTTP, the default store and embedder, warm start, log lines. |
| `incremental_test.go` | Edits, moves and deletes files at random, and checks that the incrementally updated index equals one built from scratch. By default it uses some sources of this module. `RAGCODE_DIFF_REPO` names another git repository, which is copied and never changed, and `RAGCODE_DIFF_SEED` another random seed. |
| `zz_verify_test.go` | `Close` with an expired context, `Resume` with a cancelled one. |

## Key types and functions

### `Options`

| Field | When nil or empty |
|:---|:---|
| `Config` | Not filled in. Pass the result of `config.Load` or `config.Default`. |
| `Version` | Reported as it is, in `initialize` and `rag_server_info`. |
| `Log` | Logs are discarded. |
| `Store` | One SQLite index per workspace, under `$RAGCODE_HOME/index`. |
| `Embedder` | A `llama-server` run by this process, or by another one for searches, set up from the `embed_*` keys, `llama_server` and `min_free_memory_mb`. |

`embed_idle_stop: 0` means "never stop", but the zero value of
`embed.Llama.IdleStop` means "the default". `New` therefore turns 0 into
`embed.IdleNever`.

### `App`

`Server` is what you serve. `Engine` is exported because the caller has to
start `Engine.Resume` itself. `New` does not.

### `New(o Options) (*App, error)`

`New` loads no model, downloads nothing and opens no index. All of that waits
until a tool needs it. With the default embedder it still does two small
things on disk:

- It removes `llama-server` processes left behind by a killed RagCode, using
  the records in `~/.ragcode/run`.
- It reads the first and last MiB of a custom `embed_model`, to name the model
  after its content.

The server's MCP instructions are `engine.CommandRules()`: how to use the command
`ragcode`, or nothing where it is not installed.

It also calls `slog.SetDefault` with the given logger, because the tools log
through the default one. Two apps in one process therefore share the logger of
the last one built.

### `(*App) Warm(ctx)`

Loads the embedding model if `embed_warm_start` is on, and returns once it is
loaded or the attempt is given up. Run it in a goroutine. A failure is logged
as an info line, `embedder: warm-up skipped`, because nothing is wrong yet:
the first call that needs the model tries again.

### `(*App) Close(ctx)`

Closes the engine, then the embedder with its `llama-server`, then the store.
`ctx` limits only the wait for the engine. When it expires, `Close` logs
`app: engine did not stop in time` and closes the rest anyway, under a run
that may still be writing. The server passes a context without a deadline for
that reason. A store error is logged and not returned.

## Usage

```go
cfg, err := config.Load(config.DefaultPath())
if err != nil {
    return err
}
a, err := app.New(app.Options{Config: cfg, Version: "v2.0.0", Log: log})
if err != nil {
    return err
}
defer a.Close(context.Background())
go a.Engine.Resume(ctx)
return a.Server.Run(ctx, &mcp.StdioTransport{})
```

In a test:

```go
a, _ := app.New(app.Options{Config: config.Default(), Store: store.NewMemory(), Embedder: &embed.Fake{}})
ct, st := mcp.NewInMemoryTransports()
a.Server.Connect(ctx, st, nil)
cs, _ := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).Connect(ctx, ct, nil)
```

## Behaviour details

### Parser registration

Each language parser registers itself in `init`, and `app.go` imports them for
that effect alone. **A new package under `parser/` does nothing until you add
it to that import list.**

### Client logging (`logClient`)

Several clients usually share one log file. This middleware writes one line
per client and process:
`client connected client=<name> client_version=<v> protocol=<p>`. The name
comes from the `initialize` request or, with protocol 2026-07-28, from the
metadata of each request.

Clients already seen are remembered by name, version and protocol, not by
session. Stateless HTTP creates a session for every request, so a list of
sessions would grow without bound.

### SDK log filter (`sdkLog`)

The MCP go-sdk logs `server run cancelled` as an error each time a signal
stops the server. `sdkLog` lowers that one record to INFO, so that a normal
shutdown does not look like a failure in the log.

## Testing

```bash
go test ./internal/app/
```

`TestIncrementalEqualsFull` needs `git` and is skipped outside a git checkout.

A test that uses the default store or embedder must set `RAGCODE_HOME` to a
temporary directory. Set `cfg.WatchEnabled = false` when the test does not
need the watcher.

## See also

- [cmd/rag-code-mcp](../../cmd/rag-code-mcp/README.md): serves `App.Server`
- [config](../config/README.md): the `Config` passed in
- [embed](../../embed/README.md): the embedder and its `llama-server`
