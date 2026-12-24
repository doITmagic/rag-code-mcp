[RagCode](../README.md) › internal

# Internal Packages

These packages put RagCode on a machine, configure it and assemble the server.
The indexing and search code is in the top-level packages (`parser`, `index`,
`engine`, `embed`, `store`, `vecdb`, `tools`).

Go does not let code outside the `github.com/doITmagic/rag-code-mcp/v2` module
import anything from `internal/`.

## Sub-packages

| Package | What it does | Imported by |
|:---|:---|:---|
| [`app`](./app/README.md) | Builds the MCP server from the configuration: embedder, store, engine, parsers and tools. | `cmd/rag-code-mcp` |
| [`config`](./config/README.md) | Loads and validates `~/.ragcode/config.yaml`. Provides the logger and the rotating log file. | `cmd/rag-code-mcp`, `engine`, `index`, `tools` and every package here except `idepaths` |
| [`idepaths`](./idepaths/README.md) | Knows the MCP config file of 14 AI clients, and adds or removes the `ragcode` entry. | `install`, `uninstall` |
| [`install`](./install/README.md) | Installs RagCode and removes what v1 left behind. | `cmd/rag-code-install` |
| [`llama`](./llama/README.md) | Downloads and checks the pinned `llama-server` and embedding model. | `app`, `install`, `uninstall` |
| [`uninstall`](./uninstall/README.md) | Removes RagCode. Also finds and removes the old `ragcode-ollama` container. | both commands, `install` |
| [`update`](./update/README.md) | Checks for a newer release and installs it over the server binary. | `cmd/rag-code-mcp`, `install`, `tools` |

## Dependency graph

An arrow means "imports". The imports between top-level packages are left out.

```mermaid
graph TD
    MCP[cmd/rag-code-mcp] --> APP[app]
    MCP --> CFG[config]
    MCP --> UN[uninstall]
    MCP --> UPD[update]
    INST[cmd/rag-code-install] --> IN[install]
    INST --> UN
    APP --> CFG
    APP --> LL[llama]
    APP --> TOP["embed, store, parser/*"]
    APP --> ENG[engine]
    APP --> TOOLS[tools]
    IN --> CFG
    IN --> IDE[idepaths]
    IN --> LL
    IN --> UN
    IN --> UPD
    UN --> CFG
    UN --> IDE
    UN --> LL
    UN --> ENG
    LL --> CFG
    LL --> IDX[index]
    UPD --> CFG
    UPD --> IDX
    TOOLS --> CFG
    TOOLS --> UPD
    ENG --> CFG
    IDX --> CFG
```

Some of these arrows are not obvious:

- `config` imports nothing from the module, so any package can import it
  without a cycle. Keep it that way.
- `embed` does not import `llama`. It declares a `Runtime` interface, and
  `app` passes it the one from `llama`.
- `llama` and `update` import `index` only for its file lock and its atomic
  write.
- `uninstall` imports `engine` for the list of known workspaces and for the
  exact line `engine.WriteIDERules` added to their rule files, so that it
  removes that line and nothing else.

## Files on disk owned by these packages

| Path | Written by |
|:---|:---|
| `~/.ragcode/config.yaml` | `config.Load`, when the file is missing |
| `~/.ragcode/logs/ragcode.log`, `ragcode.log.1` | `config.OpenLogFile` |
| `~/.ragcode/bin/rag-code-mcp` (`.exe` on Windows) | `install`, then `update` |
| `~/.ragcode/llama/`, `~/.ragcode/models/`, `~/.ragcode/cache/llama.lock` | `llama` |
| `~/.ragcode/cache/update.json`, `update.lock` | `update` |
| `~/.ragcode/cache/ollama-volume-pending`, `ollama-removed` | `cmd/rag-code-mcp`; `install` writes only the first |
| MCP configs of the AI clients | `idepaths`, called by `install` |
| the PATH line in `~/.bashrc` or `~/.zshrc` | `install`, not on Windows |

`~/.ragcode` moves to `$RAGCODE_HOME` when that variable is set. The
[root README](../README.md#where-data-lives) lists every file there, including
those of the other packages. [`uninstall`](./uninstall/README.md) removes them.
From the client configs and the shell files it takes out only RagCode's own
entry.

## Testing

```bash
go test ./internal/...
```

The tests do not touch your installation: they use temporary directories, a
fake `docker` script and stubbed downloads. Tests that need a shell script are
skipped on Windows.

## See also

- [cmd](../cmd/README.md): the binaries built on these packages
- [engine](../engine/README.md) and [tools](../tools/README.md): what `app` puts together
