[RagCode](../README.md) › cmd

# Commands

RagCode ships two programs, and each directory here builds one of them. Both
are thin. They parse flags, set up signals and call the packages in
[`internal/`](../internal/README.md), where the logic can be tested without
starting a process.

## Sub-packages

| Directory | What the binary does |
|:---|:---|
| [`rag-code-mcp`](./rag-code-mcp/README.md) | The MCP server, over stdio or over HTTP with `-http`. It can also update RagCode (`-update`) and remove it (`-uninstall`). As `ragcode` it answers commands in the terminal. |
| [`rag-code-install`](./rag-code-install/README.md) | The installer. It copies the server into `~/.ragcode/bin`, writes the config, downloads the embedding runtime and model, and registers the server in the AI clients. With `-uninstall` it removes RagCode. |

## How they relate

```mermaid
graph LR
    I[rag-code-install] -->|install.Run| INS[internal/install]
    I -->|-uninstall| UN[internal/uninstall]
    S[rag-code-mcp] -->|app.New| APP[internal/app]
    S -->|config.Load, logger| CFG[internal/config]
    S -->|automatic update, -update| UPD[internal/update]
    S -->|-uninstall, old container| UN
    INS -->|copies the binary of| S
```

The installer does not contain the server. It expects `rag-code-mcp` in its
own directory and copies it from there, so build both together:

```bash
CGO_ENABLED=0 go build -o dist/ ./cmd/...
dist/rag-code-install -y
```

The tree has no C code, SQLite included, which is why `CGO_ENABLED=0` works.

A build reports its version as `dev`, and a `dev` build never updates itself.
To give it a version:

```bash
go build -ldflags "-X main.Version=v2.0.0" -o dist/ ./cmd/rag-code-mcp
```

## Testing

```bash
go test ./cmd/...
```

Only `rag-code-mcp` has tests here. What the installer does is tested in
[`internal/install`](../internal/install/README.md) and
[`internal/uninstall`](../internal/uninstall/README.md).

## See also

- [RagCode overview](../README.md)
- [internal packages](../internal/README.md)
