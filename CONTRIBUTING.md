# Contributing to RagCode MCP

Bug reports, ideas and pull requests are all useful. This page says how to
build and test the project and what we look at in a pull request.

## Setup

You need Go 1.26 or later. There is no C compiler, database or container to
install.

```bash
git clone https://github.com/YOUR_USERNAME/rag-code-mcp.git
cd rag-code-mcp
export RAGCODE_HOME=/tmp/ragcode-dev   # keeps your own ~/.ragcode out of it
go run ./cmd/rag-code-mcp
```

The server waits for an MCP client on standard input. The first search or index
run downloads the llama.cpp server and the embedding model, about 310 MB.

To find your way in the code, start with the
[code map](README.md#code-map). Every package has its own README.

## Tests

```bash
go build ./... && go vet ./... && go test -race -count=1 ./...
```

The tests download nothing: they use a fake embedder or a stand-in for the
llama.cpp server. CI runs them on Linux, Windows and macOS, together with `gofmt` and
`golangci-lint`. All of them have to pass before a pull request is merged into
`main`.

## Pull requests

1. Branch from `main`.
2. For a bug, add a test that fails without your fix.
3. If you change what a package does, update its README. If users will notice
   the change, update the root README too.
4. Write commit messages in the
   [Conventional Commits](https://www.conventionalcommits.org/) form, for
   example `fix(index): keep the callers of a renamed file`.
5. Open the pull request against `main`.

Please ask in an issue before you start on something large, or on a change that
forces everyone to index their projects again.

## Reporting a bug

Open an [issue](https://github.com/doITmagic/rag-code-mcp/issues/new) with:

- your operating system and AI client;
- the answer of `rag_server_info`, which has the RagCode version and the state of
  the embedding model (remove the project paths if they are private);
- what you asked, what you got and what you expected;
- for a wrong answer about code, a few lines that reproduce it, with invented
  names if the project is private.

The log is `~/.ragcode/logs/ragcode.log`.

It also helps to hear how the tools do in daily work. Ask your assistant which
`rag_*` answers were wrong or of no use, and tell us in an issue or a
[discussion](https://github.com/doITmagic/rag-code-mcp/discussions).

Security problems do not belong in a public issue. See [SECURITY.md](SECURITY.md).

## License

Your contributions are published under the project's [MIT license](LICENSE).
