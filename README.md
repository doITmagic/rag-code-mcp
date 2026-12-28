<div align="center">
  <img src="./docs/assets/ragcode-banner.png" alt="RagCode MCP" width="100%">
  <p>
    <a href="https://github.com/doITmagic/rag-code-mcp/releases/latest"><img src="https://img.shields.io/github/v/release/doITmagic/rag-code-mcp" alt="Latest release"></a>
    <a href="https://github.com/doITmagic/rag-code-mcp/actions/workflows/test.yml"><img src="https://github.com/doITmagic/rag-code-mcp/actions/workflows/test.yml/badge.svg?branch=main" alt="Tests"></a>
    <a href="https://goreportcard.com/report/github.com/doITmagic/rag-code-mcp"><img src="https://goreportcard.com/badge/github.com/doITmagic/rag-code-mcp" alt="Go Report Card"></a>
    <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue" alt="MIT license"></a>
  </p>
  <p>
    <a href="https://www.registrulmcp.ro/tools/rag-code-mcp"><img src="https://www.registrulmcp.ro/insigna/rag-code-mcp-mic.svg" alt="Verificat în Registrul MCP"></a>
  </p>
</div>

# RagCode MCP

RagCode helps an AI coding assistant find its way around your code. You ask as
you normally would: "where do we retry a failed payment", "who calls this
method", "which types implement this interface". RagCode gives the assistant the
exact symbol, file and lines, so it can go straight there instead of opening one
file after another.

- **Nothing else to install.** One command sets it up on Linux, macOS or
  Windows. You do not need Docker, a database server or an API key.
- **It runs on your computer.** The index and the small model that searches by
  meaning are both local ([what goes over the network](#privacy)).
- **It works with the assistant you have:** Claude Code, Cursor, VS Code with
  Copilot, Codex, Gemini CLI and [nine other clients](#supported-clients), through
  [MCP](https://modelcontextprotocol.io).
- **It reads** Go, PHP, Python, JavaScript, TypeScript, Vue, GDScript and HTML,
  and documents such as Markdown and YAML ([the full list](#supported-languages)).

To start, [install it](#install), restart your editor and ask about your code.

This is version 2, a rewrite. If you use version 1, read
[Upgrading from v1](#upgrading-from-v1).

## Install

Linux:

```bash
# x86-64
curl -fsSL https://github.com/doITmagic/rag-code-mcp/releases/latest/download/rag-code-mcp_linux_amd64.tar.gz | tar xz && ./rag-code-install -y

# arm64
curl -fsSL https://github.com/doITmagic/rag-code-mcp/releases/latest/download/rag-code-mcp_linux_arm64.tar.gz | tar xz && ./rag-code-install -y
```

macOS:

```bash
# Apple Silicon
curl -fsSL https://github.com/doITmagic/rag-code-mcp/releases/latest/download/rag-code-mcp_darwin_arm64.tar.gz | tar xz && ./rag-code-install -y

# Intel
curl -fsSL https://github.com/doITmagic/rag-code-mcp/releases/latest/download/rag-code-mcp_darwin_amd64.tar.gz | tar xz && ./rag-code-install -y
```

Windows, in PowerShell:

```powershell
Invoke-WebRequest -Uri "https://github.com/doITmagic/rag-code-mcp/releases/latest/download/rag-code-mcp_windows_amd64.zip" -OutFile "ragcode.zip"; Expand-Archive ragcode.zip -DestinationPath . -Force; .\rag-code-install.exe -y
```

Restart your editor or AI client afterwards, so it starts the new server.

The installer does the following:

1. It copies the server to `~/.ragcode/bin`, with the [`ragcode` command](#in-the-terminal)
   next to it, and writes `~/.ragcode/config.yaml`.
2. It downloads the llama.cpp server and the embedding model (about 310 MB)
   into `~/.ragcode` and checks them against fixed SHA-256 sums.
3. It adds a `ragcode` entry to the MCP configuration of every client it finds.
   Your other entries stay as they are.
4. It puts `~/.ragcode/bin` on your `PATH`. On Windows it only prints the
   PowerShell command that does this.

The flags are in [cmd/rag-code-install](cmd/rag-code-install/README.md), and
each step is described in [internal/install](internal/install/README.md).

### WSL

Install RagCode on the side where your AI client runs: inside WSL for a client
in WSL, on Windows for a Windows editor. From WSL, keep the project in the
Linux file system. A project under `/mnt/c` is slow to index, and RagCode does
not notice your edits there until the next server start or a
`rag_index_workspace` call.

### Upgrading from v1

Run the installer as above. It also removes v1: the binary, its editor
entries, and the Qdrant container and collections it made. Your projects are
indexed again, because v2 cannot read the v1 index.

Do not use `rag-code-mcp --update` from v1 or `brew upgrade` for this. They
replace the binary and leave the rest of v1 in place.

The tools have new names in v2, all starting with `rag_`. If your own rules or
prompts mention the v1 tools, change them.

### Updates

When the installed server starts, it looks for a new release (about once a day),
checks the download against its checksum and installs it. Your client uses it
after the next restart. To update now, run `~/.ragcode/bin/rag-code-mcp -update`.
With `auto_update: false` in `config.yaml` nothing is installed on its own, and
`rag_server_info` still tells you when there is a newer version. More in
[internal/update](internal/update/README.md).

Files that did not change keep the symbols the older version found, except the
JavaScript files of a monorepo, which are read once more. If a release note says
that a language is read better, ask your assistant to index the project from
scratch (`rag_index_workspace` with `mode: "recreate"` and `force: true`).

### Uninstall

```bash
./rag-code-install -uninstall
```

This removes the client entries, `~/.ragcode` with all the indexes, and what
RagCode wrote into your projects; it asks before it touches each project. If you
no longer have the archive, `~/.ragcode/bin/rag-code-mcp -uninstall` does the
same on Linux and macOS. On Windows download the archive again, because a
running program cannot delete its own file there. More in
[internal/uninstall](internal/uninstall/README.md).

### Build from source

You need Go 1.26 or later, and no C compiler.

```bash
git clone https://github.com/doITmagic/rag-code-mcp.git
cd rag-code-mcp
CGO_ENABLED=0 go build -o dist/ ./cmd/...
dist/rag-code-install -y
```

## Use

Open your project and ask your assistant about the code, as you normally would.
The first question about a project starts its indexing in the background, and a
file watcher keeps the index current after that.

You can search before the first index is ready. Until then RagCode finds code by
name and by text, and the answer says that indexing is still running.

RagCode asks before it indexes a directory that does not look like one
project, such as a folder with several repositories in it. It also stops at
20,000 files. If your project really is that large, raise `max_files` in
`config.yaml`.

Assistants do not always think of using it. If yours keeps reading files one by
one, ask it to use the `rag_` tools, or put that in your project rules.

### The tools

| Tool | What it answers |
|---|---|
| `rag_search` | Where is this name, or the code that does what I describe? |
| `rag_find_usages` | Who uses this symbol? For an interface, also: which types implement it? |
| `rag_call_hierarchy` | What calls this function and what does it call, up to four levels? |
| `rag_list_package_exports` | What does this package or module export? |
| `rag_read_file_context` | What is in this file: its outline, some lines, or one symbol with its relations? |
| `rag_index_workspace` | Index this project now, or from scratch. |
| `rag_server_info` | Which version is running, what is indexed, is there an update? |

Inputs, answers and limits are in [tools](tools/README.md).

### In the terminal

Assistants that work in a terminal read code with several `grep`, `sed` and `cat`
commands at once, while a tool answers one question per call. For them there is
the command `ragcode`, which takes several names in one call and answers in plain
text:

```bash
ragcode show Order.save PaymentService   # the code of each, and who uses it
ragcode show app/models.py               # the outline of a file; app/models.py:10-40 for lines
ragcode uses Order.save                  # every reference
ragcode callers Order.save               # the callers, up to four levels
ragcode find "retry a failed payment"    # by meaning, by words or by exact code
```

Run it inside a project that RagCode has indexed. The assistant learns about it
from the server when it connects, and from `.ragcode/RAGCODE.md`, so you do not
have to tell it. You can use it yourself too. It reads the index the server keeps
and never starts indexing.

The installer makes the command, and a server that updated itself makes it at its
next start. If `~/.ragcode/bin` is not on your `PATH`, as on Windows until you add
it, the assistant is given the whole path. Details are in
[cmd/rag-code-mcp](cmd/rag-code-mcp/README.md#terminal-commands).

### When it helps

It pays off most in large projects, for questions about relations: who calls a
method whose name many other types also use, which types implement an interface.
You can also ask for code whose name you do not know.

It does not help with a search for a fixed piece of text, where `grep` is just
as good, or with simple questions in a small project. The tool descriptions
also take a little of the assistant's context in every conversation.

### How much it saves

Less than it used to. The README of version 1 promised 98% fewer tokens and
answers 5 to 10 times faster. That compared one RagCode answer with an assistant
that opens five to ten whole files to find a function, which is how assistants
worked then. Today's models search with `grep`, open only the lines they need and
do several such steps at once, so most of that saving is gone.

We measured it in December 2026, with v2.0.1 and Claude Haiku 5.5, Sonnet 5.6
and Opus 5.6 in Claude Code. The same questions about 13 projects in Go, PHP,
Python and TypeScript were asked with and without RagCode, 996 runs in all, and
the answers compared with a list checked by hand:

| | Right without | Right with | Time | Cost at API prices |
|---|---|---|---|---|
| 65 short questions | 98% | 98% | 7% more | 7% less |
| 36 hard questions, medium and large projects | 95% | 97% | 2% less | 3% less |

On the short questions both differences are real: with RagCode the answers came
later and cost less. Haiku gained nothing there, it took 14% longer and cost 13%
more. The questions that describe code without naming it were answered just as
well without RagCode, and 3 seconds sooner.

On the hard questions the overall differences are small enough to be chance.
The clearest parts: Sonnet cost 15% less, finding the callers of a
method with a common name cost 16% less, and working out what a change of an
interface touches cost 18% more. On small projects RagCode saved nothing.

Later versions give shorter answers and find more callers. After v2.1.1 the 36 hard
questions were asked again, only of Haiku 5.5, twice with RagCode and twice without
(2026-12-26). A typical question took 26% fewer tokens, 19% less time and cost 22%
less. About as many answers were right: 67 of 71 with RagCode, 66 of 71 without. The
runs differ a lot from each other: the real saving in tokens may be anywhere from 8%
to 40%. The larger models were not asked again, nor were the short questions.

Version 2.2 adds the [`ragcode` command](#in-the-terminal). The hard questions were
asked once more (2026-12-26), with the assistant told about the command and without
RagCode:

| | Tokens read | Time | Cost at API prices | Right without | Right with |
|---|---|---|---|---|---|
| Haiku 5.5, 35 questions, twice | 43% less (32% to 52%) | 20% less | 34% less | 93% | 93% |
| Sonnet 5.6, 35 questions | 22% less (11% to 31%) | 16% less | 20% less | 97% | 100% |
| Opus 5.6, 36 questions | 23% less (15% to 31%) | 16% less | 22% less | 97% | 97% |

These are typical questions, with the range the real saving may lie in. Compared with
the MCP tools alone, the command read about 20% fewer tokens. These are hard questions
about relations in medium and large projects; in ordinary work, with fewer of them, expect
less.

A small model on your own computer gains more from the MCP tools than from the command.
We asked Qwen 3.6 35B 12 of the hard questions, once each: 5 right without RagCode, 7 with
the tools and half the tokens, 5 with the command.

It is worth having on a large code base, for questions about who calls what. On a small
project it saves nothing.

## Supported languages

| Language | Files | Beyond functions, types and calls |
|---|---|---|
| [Go](parser/golang/README.md) | `.go` | interface implementations; Echo, Gin, Chi and net/http routes |
| [PHP](parser/php/README.md) | `.php`, `.blade.php` | Laravel routes, Blade, Livewire, WordPress hooks |
| [Python](parser/python/README.md) | `.py`, `.pyi` | decorators, re-exports through `__init__.py` |
| [JavaScript, TypeScript, Vue](parser/javascript/README.md) | `.js`, `.mjs`, `.cjs`, `.jsx`, `.ts`, `.tsx`, `.vue` | Vue templates, `tsconfig` path aliases, imports between the packages of a monorepo |
| [GDScript](parser/gdscript/README.md) | `.gd`, `.tscn` | scene nodes, signal connections |
| [HTML and Go templates](parser/web/README.md) | `.html`, `.htm`, `.gohtml`, `.tmpl`, `.tpl` | template blocks, scripts, inline event handlers |
| [Documents](parser/docs/README.md) | `.md`, `.mdx`, `.markdown`, `.rst`, `.txt`, `.json`, `.yaml`, `.yml`, `.toml` | sections and keys |

Each language README also lists what its parser does not see. Planned next:
more of WordPress (custom post types, shortcodes, blocks, REST routes),
WooCommerce, Oxygen Builder, and
[problem reports written with your AI agent](docs/plans/2026-11-07-agent-issue-reports/README.md).

## Supported clients

The installer configures the ones it finds: Claude Code, Claude Desktop, Cursor,
Windsurf, VS Code (Copilot), Zed, Cline, Roo Code, Continue, Gemini CLI, OpenAI
Codex, Antigravity, GitHub Copilot CLI and OpenHands. Where each of them keeps
its configuration is in [internal/idepaths](internal/idepaths/README.md).

For any other MCP client, add this entry by hand, with your own home directory:

```json
{
  "mcpServers": {
    "ragcode": {
      "command": "/home/you/.ragcode/bin/rag-code-mcp",
      "args": ["--config", "/home/you/.ragcode/config.yaml"]
    }
  }
}
```

The server speaks MCP over stdio, or over HTTP with `-http 127.0.0.1:39000`
([details](cmd/rag-code-mcp/README.md)).

## Privacy

Your code, the index and the embedding model stay on your machine. RagCode
goes online for two things: to download the model and the llama.cpp server once
(with a system library they need, if yours lacks it), and to look for a new
release about once a day. What your AI client does with the
answers it gets is up to that client.

Files that hold credentials by their name (`.env`, `*.pem`, `id_rsa`,
`credentials.json` and the like) are never indexed or shown. RagCode does not
look for a password written inside an ordinary source file; that file is
indexed like any other. The full list is in [index](index/README.md).

## Requirements

| | |
|---|---|
| System | Linux and macOS on x86-64 or arm64, Windows on x86-64 |
| Memory | 8 GB. The model needs about 750 MB free to start, once for all open sessions that only search. Without a graphics card, on two processor cores, RagCode and the model together took up to 0.7 GB while indexing chi. An installation made by v2.0 takes up to 1.5 GB for a very long function, until you lower [`embed_max_tokens`](internal/config/README.md) |
| Processor | 4 cores, better 8 |
| Graphics card | optional. With an NVIDIA card, or on a Mac, indexing uses the GPU; with the video memory taken by other programs, it uses the CPU |

How long the first index takes, measured with v2.0.0 on public projects:

| Project | Files | Symbols | Graphics card | Processor only |
|---|---|---|---|---|
| [gin](https://github.com/gin-gonic/gin) v1.10.0 | 106 | 1,654 | 20 s | 6 min 15 s |
| [grpc-go](https://github.com/grpc/grpc-go) v1.83.2 | 974 | 15,159 | 3 min | |
| [moby](https://github.com/moby/moby) v27.5.0 | 2,106 | 18,769 | 3 min 26 s | |

The computer: Ubuntu 24.04, Intel i9-14900K, 62 GB of memory, NVIDIA RTX 4060 Ti
16 GB; December 2026. Only gin was also measured without the graphics card.
Then RagCode uses only part of the processor, so that you can keep working. At
that speed a project like moby would need more than an hour. You can search while
it runs, in what is already indexed. Later, only the files you change are read
again.

## Configuration

Settings are in `~/.ragcode/config.yaml`, with a comment on each one. All keys and
environment variables are described in
[internal/config](internal/config/README.md).

### Where data lives

| Path | Content |
|---|---|
| `~/.ragcode/config.yaml` | the settings |
| `~/.ragcode/bin/` | the server and the `ragcode` command |
| `~/.ragcode/index/` | one directory per project, with its SQLite index |
| `~/.ragcode/roots.json` | the projects RagCode knows |
| `~/.ragcode/llama/`, `~/.ragcode/models/` | the llama.cpp server and the embedding model |
| `~/.ragcode/logs/ragcode.log` | the log |
| `~/.ragcode/run/`, `~/.ragcode/cache/` | small working files: running model servers, locks, the last release check |
| `<project>/.ragcode/` | `RAGCODE.md`, instructions for the AI client, written when it calls `rag_index_workspace`. Git ignores this directory |

Set `RAGCODE_HOME` to keep all of it somewhere other than `~/.ragcode`.

The same call adds one line that points to `RAGCODE.md` to the rule files your
project already has, such as `CLAUDE.md` or `AGENTS.md`, but only to files git
does not track. `auto_create_ide_rules: false` turns this off. The details are in
[engine](engine/README.md).

## How it is built

```mermaid
graph LR
    C[MCP client] -->|rag_* call| T[tools]
    T --> E[engine]
    E -->|query text| EM[embed]
    EM -->|HTTP, child process| O[(llama-server)]
    E -->|search| S[store]
    E -->|queued runs| I[index]
    I -->|parse| P[parser]
    I -->|embed| EM
    I -->|write| S
    S --> V[vecdb]
    V --> D[("index.db, one per project")]
```

### Code map

Every package has a README that explains it to someone who wants to change it.

| Directory | What is in it |
|---|---|
| [cmd](cmd/README.md) | the two programs: [the server](cmd/rag-code-mcp/README.md) and [the installer](cmd/rag-code-install/README.md) |
| [tools](tools/README.md) | the seven MCP tools and their answers |
| [engine](engine/README.md) | the projects: which directories are accepted, the queue of index runs, the file watcher |
| [index](index/README.md) | one index run: which files are read, how relations are resolved, what is embedded again |
| [parser](parser/README.md) | what every language parser produces, and the parsers themselves |
| [embed](embed/README.md) | text to vectors, through a llama.cpp server it starts and stops |
| [store](store/README.md), [vecdb](vecdb/README.md) | the index on disk: symbols and vectors in SQLite |
| [internal](internal/README.md) | everything around that: [app](internal/app/README.md), [config](internal/config/README.md), [idepaths](internal/idepaths/README.md), [install](internal/install/README.md), [llama](internal/llama/README.md), [uninstall](internal/uninstall/README.md), [update](internal/update/README.md) |

## Contributing

Bug reports and pull requests are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) says
how to set up and test, and [SECURITY.md](SECURITY.md) how to report a
vulnerability. For questions, use the
[issues](https://github.com/doITmagic/rag-code-mcp/issues) or the
[discussions](https://github.com/doITmagic/rag-code-mcp/discussions).

RagCode is made by [DO IT MAGIC SOFTWARE](https://doitmagic.ro/) in Pitești,
Romania, and released under the [MIT license](./LICENSE).
