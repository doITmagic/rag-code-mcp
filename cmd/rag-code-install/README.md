[RagCode](../../README.md) › [cmd](../README.md) › rag-code-install

# rag-code-install (the installer binary)

`rag-code-install` sets RagCode up on a machine, or removes it with
`-uninstall`. This package only parses flags. The work is done in
[`internal/install`](../../internal/install/README.md) and
[`internal/uninstall`](../../internal/uninstall/README.md), and the tests are
there too.

The installer copies the server from its own directory, so `rag-code-mcp`
(`rag-code-mcp.exe` on Windows) must sit next to it. The release archives and the
build command below both produce that layout.

## Where it sits

```mermaid
graph LR
    U[user] --> M[rag-code-install main]
    M -->|default| I[internal/install.Run]
    M -->|-uninstall| UN[internal/uninstall.Run]
    I --> ID[internal/idepaths]
    UN --> ID
```

## Flags

| Flag | Default | Meaning |
|:---|:---|:---|
| `-y` | `false` | Answer yes to every prompt: replace an installed server, or with `-uninstall` delete every `<workspace>/.ragcode`. |
| `-skip-download` | `false` | Do not download the embedding runtime (llama.cpp) and the model. The server fetches them on first use. |
| `-skip-ide` | `false` | Do not write the MCP configs of the AI clients. |
| `-uninstall` | `false` | Remove RagCode instead of installing it. |
| `-docker` | `false` | With `-uninstall`: also remove the `ragcode-ollama` and `ragcode-qdrant` containers and volumes of earlier versions. |

`-skip-download` and `-skip-ide` have no effect with `-uninstall`, and `-docker`
has none without it.

Any argument that is not a flag is refused with exit code 2 before anything is
done. Go's flag parser stops at the first such argument, so
`rag-code-install x -uninstall` would otherwise install. An unknown flag also
exits with code 2. When the install or the uninstall fails, the error goes to
stderr and the exit code is 1.

## Usage

```bash
CGO_ENABLED=0 go build -o dist/ ./cmd/...

dist/rag-code-install -y                      # download runtime and model, configure the clients
dist/rag-code-install -y -skip-download -skip-ide
dist/rag-code-install -uninstall -y -docker   # remove everything, and old containers
```

## Known limitations

Ctrl+C cancels the context but does not end the program. A running download
stops, and the remaining steps still run. At a prompt Ctrl+C has no visible
effect: the program keeps waiting, and Enter then accepts the default answer.

- To refuse the replacement of an installed server, answer `n`.
- With `-uninstall`, the answer `n` keeps only that workspace's `.ragcode`, and
  `~/.ragcode` is still deleted. Closing the input (Ctrl+D on an empty line)
  stops the run before that.

## See also

- [cmd/rag-code-mcp](../rag-code-mcp/README.md): the binary being installed
- [internal/idepaths](../../internal/idepaths/README.md): which client configs are touched
