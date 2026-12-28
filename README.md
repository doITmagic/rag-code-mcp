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

RagCode lets your AI assistant look things up in your code, instead of reading file
after file to find them. You ask as you normally would: "where do we retry a failed
payment", "who calls this method", "what breaks if I change this interface". The
assistant gets the exact functions, files and lines.

It is free, runs on your own computer and installs with one command.

## Why use it

- **Your assistant reads less, so you pay less and wait less.** On hard questions about
  larger projects, a typical answer took this much less than without RagCode, with as many
  right answers ([how we measured](#how-much-it-saves)):

  | Assistant | Tokens read | Cost | Time |
  |---|---|---|---|
  | Claude Haiku 5.5 | 43% less | 34% less | 20% less |
  | Claude Opus 5.6 | 23% less | 22% less | 16% less |
  | Claude Sonnet 5.6 | 22% less | 20% less | 16% less |

- **It knows whose method is called.** Search a project for `save` and you get every
  `save` in it. RagCode tells the ones of `Order` from the others, and also finds the calls
  made through an interface or a base class.
- **It finds code you cannot name.** Describe what the code does, and it searches by
  meaning, by words and by exact text at the same time.
- **It knows your framework:** Laravel, Blade, Livewire, WordPress hooks, Vue, Go
  routers, Godot scenes ([what it reads](#supported-languages)).
- **Your code stays with you.** The index and the search model are on your computer.
  There is no account and no API key ([privacy](#privacy)).
- **It keeps up with your work.** When you save a file, only that file is read again.

It works with Claude Code, Cursor, VS Code with Copilot, Codex, Gemini CLI and
[nine other clients](#supported-clients), and with any other that speaks
[MCP](https://modelcontextprotocol.io).

It helps most in medium and large projects. In a small one, or to find a fixed piece of
text, your assistant does just as well without it.

## Requirements

| | |
|---|---|
| System | Linux or macOS (Intel, AMD or ARM processor), Windows on Intel or AMD |
| Memory | 8 GB |
| Processor | 4 cores, better 8 |
| Disk | about 500 MB, plus the index of your projects |
| Graphics card | not needed. An NVIDIA card, or a Mac, makes the first indexing much faster |

You do not need Docker, a database or anything else installed before. More about
[memory](#memory) and [how long the first index takes](#the-first-index).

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

Then:

1. Restart your editor or AI client.
2. Open your project and ask about its code. The first question starts the indexing,
   and you can keep working and asking meanwhile.

If you use Windows with WSL, read [WSL](#wsl). If you had version 1, read
[Upgrading from v1](#upgrading-from-v1).

## Supported languages

| Language | What RagCode knows about it |
|---|---|
| [PHP](parser/php/README.md) | classes, traits, enums, namespaces, and the frameworks below |
| [JavaScript, TypeScript](parser/javascript/README.md) | also JSX and TSX; `tsconfig` path aliases, imports between the packages of a monorepo |
| [Vue](parser/javascript/README.md#vue-files) | components with their template, `<script setup>`, the aliases of Nuxt |
| [Python](parser/python/README.md) | classes, decorators, inherited methods such as `save` of a Django model, re-exports through `__init__.py` |
| [Go](parser/golang/README.md) | which types implement an interface; the routes of Echo, Gin, Chi and net/http |
| [GDScript](parser/gdscript/README.md) | Godot scripts and scenes: nodes, signals and what they are connected to |
| [HTML and Go templates](parser/web/README.md) | template blocks, scripts, inline event handlers |
| [Documents](parser/docs/README.md) | Markdown, reStructuredText and text by section; JSON, YAML and TOML by key |

### Laravel

- **Routes**, with the prefixes, names and controllers of the groups around them. Ask where
  `/admin/users` is handled and you get the controller method.
- **Route names:** `route('users.index')` leads to the route, from PHP and from Blade.
- **Blade:** which view extends, includes or shows which, with sections and components.
- **Livewire 3 components**, linked to their classes.
- **Eloquent relations** such as `hasMany`, and the listeners an event service provider lists.

### WordPress

- **Actions and filters:** ask what runs on a hook, `init` or WooCommerce's
  `woocommerce_order_status_completed`, and you get the `add_action` and `add_filter` calls
  for it in your plugins and themes.
- **The PHP of plugins and themes**, with its classes, functions and who calls them. The classes of
  your own Oxygen Builder elements are read like any other PHP class.

What is kept in the WordPress database, such as pages and Oxygen templates, is not
read. Planned next: custom post types, shortcodes, blocks and REST routes, and more
for WooCommerce and Oxygen Builder.

Each language README also lists what its parser does not see.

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

Some questions to start with:

- Where do we send the order confirmation?
- Who calls `Order.save`, and what breaks if I change it?
- Which classes implement `PaymentGateway`?
- What does this package export?

Assistants do not always think of using RagCode. If yours keeps reading files one by
one, ask it to use RagCode, or put that in your project rules.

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

## Good to know

### What the installer does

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

### Memory

The model needs about 750 MB free to start, once for all open sessions that only
search. Without a graphics card, on two processor cores, RagCode and the model together
took up to 0.7 GB while indexing chi. An installation made by v2.0 takes up to 1.5 GB
for a very long function, until you lower [`embed_max_tokens`](internal/config/README.md).

### The first index

Measured with v2.2.0 on public projects:

| Project | Files | Graphics card | Processor only |
|---|---|---|---|
| [gin](https://github.com/gin-gonic/gin) v1.10.0 | 106 | 18 s | 5 min 9 s |
| [grpc-go](https://github.com/grpc/grpc-go) v1.83.2 | 1,137 | 3 min 18 s | |
| [moby](https://github.com/moby/moby) v27.5.0 | 2,109 | 3 min 30 s | |

The computer: Ubuntu 24.04, Intel i9-14900K, 62 GB of memory, NVIDIA RTX 4060 Ti
16 GB; one run each, 28 December 2026. Only gin was also measured without the graphics
card. Then RagCode uses only part of the processor, so that you can keep working. At that
speed a project like moby would need about an hour. You can search while it runs, in what
is already indexed. Later, only the files you change are read again.

## How much it saves

**Version 2.2**, December 2026. We asked Claude Code 36 hard questions about nine medium and
large open source projects in Go, PHP, Python and TypeScript, with RagCode and without
it. They are questions about relations: who calls this method, what does a change of this
interface touch. The answers were compared with a list checked by hand.

| | Tokens read | Cost at API prices | Time | Right without | Right with |
|---|---|---|---|---|---|
| Haiku 5.5, 35 questions, twice | 43% less (32% to 52%) | 34% less | 20% less | 93% | 93% |
| Opus 5.6, 36 questions | 23% less (15% to 31%) | 22% less | 16% less | 97% | 97% |
| Sonnet 5.6, 35 questions | 22% less (11% to 31%) | 20% less | 16% less | 97% | 100% |

The figures are for a typical question, with the range the real saving may lie in. A
question is left out where a run may have looked outside its project. The assistant used the
[`ragcode` command](#in-the-terminal). With the MCP tools alone it read 25% fewer tokens
with Haiku and about 5% with the other two, which is within chance; the cost was 12% to
21% lower.

**What it finds**, measured without an assistant:

| | Before | Now |
|---|---|---|
| Callers found, of 290 true ones in 13 projects | 87 (v2.0) | 226 (v2.1) |
| Right code among the first ten search results, 304 real queries | 54% (v2.1) | 63% (v2.2) |

**Where it does not help.** In December we also asked 65 short questions, with v2.0.1:
the answers were as good with RagCode as without (98%), cost 7% less and took 7% longer. On
small projects it saved nothing. We have not repeated these with v2.2. In ordinary work,
where not every question is a hard one, expect less than in the first table.

**Local models.** We asked Qwen 3.6 35B, on our own computer, 12 of the hard questions
once each. Without RagCode 5 answers were right, with the MCP tools 7, for half the
tokens. With the command it was 5, so for a small model the tools are the better way.

If you remember the "98% fewer tokens" of version 1: that compared RagCode with an assistant
that opens whole files to find a function. Assistants no longer work like that, so we measured again.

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

### Build from source

You need Go 1.26 or later, and no C compiler.

```bash
git clone https://github.com/doITmagic/rag-code-mcp.git
cd rag-code-mcp
CGO_ENABLED=0 go build -o dist/ ./cmd/...
dist/rag-code-install -y
```

## Contributing

Bug reports and pull requests are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) says
how to set up and test, and [SECURITY.md](SECURITY.md) how to report a
vulnerability. For questions, use the
[issues](https://github.com/doITmagic/rag-code-mcp/issues) or the
[discussions](https://github.com/doITmagic/rag-code-mcp/discussions). Planned for later:
[problem reports written with your AI agent](docs/plans/2026-11-07-agent-issue-reports/README.md).

RagCode is made by [DO IT MAGIC SOFTWARE](https://doitmagic.ro/) in Pitești,
Romania, and released under the [MIT license](./LICENSE).
