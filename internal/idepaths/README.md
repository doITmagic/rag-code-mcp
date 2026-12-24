[RagCode](../../README.md) › [internal](../README.md) › idepaths

# idepaths

Package `idepaths` knows where each supported AI client keeps its MCP server
configuration. A client here is an editor, an editor extension or a CLI. It adds
the `ragcode` entry there and removes it. The [installer](../install/README.md)
and the [uninstaller](../uninstall/README.md) use the same table, so a client
added here is handled by both.

The entry tells the client to start the installed server:

```json
{
  "mcpServers": {
    "ragcode": {
      "command": "/home/me/.ragcode/bin/rag-code-mcp",
      "args": ["--config", "/home/me/.ragcode/config.yaml"]
    }
  }
}
```

## Where it sits

```mermaid
graph LR
    IN[internal/install] -->|Targets, Write| IDE[idepaths]
    IN -->|"Target{Path,Keys}.Remove (v1 files)"| IDE
    UN[internal/uninstall] -->|Targets, Remove| IDE
    IDE -->|JSON merge, atomic rename| FILES[(client config files)]
    IDE -->|codex mcp add/remove| CODEX[codex CLI]
```

Both callers also build a `Target` of their own to clean files that older
versions wrote. Such a target has no `Dir`, so only `Remove` works on it: `Write`
would return `ErrNotInstalled`.

## Files

Everything is in `idepaths.go`: the table, the JSON editor and the special cases
for Zed and Codex.

## The targets

`Targets()` returns the same 14 entries on every system, installed or not. Only
the paths change. In the table `~` is the user's home, and `<cfg>` is `~/.config`
on Linux and `~/Library/Application Support` on macOS.

| Key | Name | Config file (Linux / macOS) | Servers key |
|:---|:---|:---|:---|
| `cursor` | Cursor | `~/.cursor/mcp.json` | `mcpServers` |
| `windsurf` | Windsurf | `~/.codeium/windsurf/mcp_config.json` | `mcpServers` |
| `claude-code` | Claude Code | `~/.claude.json` | `mcpServers` |
| `claude-desktop` | Claude Desktop | `<cfg>/Claude/claude_desktop_config.json` | `mcpServers` |
| `vscode` | VS Code | `<cfg>/Code/User/mcp.json` | `servers` |
| `zed` | Zed | `~/.config/zed/settings.json` (also on macOS) | `context_servers` |
| `cline` | Cline | `<cfg>/Code/User/globalStorage/saoudrizwan.claude-dev/settings/cline_mcp_settings.json` | `mcpServers` |
| `roo` | Roo Code | `<cfg>/Code/User/globalStorage/rooveterinaryinc.roo-cline/settings/cline_mcp_settings.json` | `mcpServers` |
| `continue` | Continue | `~/.continue/mcpServers/ragcode.json` | `mcpServers` |
| `gemini` | Gemini CLI | `~/.gemini/settings.json` | `mcpServers` |
| `codex` | OpenAI Codex | `$CODEX_HOME/config.toml` (default `~/.codex`) | edited by the `codex` CLI |
| `antigravity` | Antigravity | `~/.gemini/config/mcp_config.json` | `mcpServers` |
| `copilot` | GitHub Copilot CLI | `~/.copilot/mcp-config.json` | `mcpServers` |
| `openhands` | OpenHands | `~/.openhands/mcp.json` | `mcpServers` |

A client counts as installed when the directory of its config file exists. Two
targets look elsewhere: Claude Code needs `~/.claude/`, and Continue needs
`~/.continue/`.

On Windows, when `APPDATA` is set, three locations move under it:
`%APPDATA%\Claude`, `%APPDATA%\Zed` and `%APPDATA%\Code\User`. Cline and Roo Code
live inside VS Code's directory and move with it. The others stay in the user
profile. That includes Cursor, which reads `%USERPROFILE%\.cursor\mcp.json` on
Windows too.

## Key types and functions

### `(Target) Write(binary, configPath string) error`

Returns `ErrNotInstalled` and creates nothing when the client is not installed.
The installer skips that error without a message.

Otherwise it sets the `ragcode` entry and keeps every other key in the file. In
an existing `ragcode` entry, `command` and `args` are replaced, and `url` and
`type` are dropped. Settings the client added, such as `"disabled": true`,
survive a reinstall.

An `env` block written by v1 is recognised by its `QDRANT_URL` key. The variables
v1 wrote (`QDRANT_URL`, `OLLAMA_BASE_URL`, `OLLAMA_MODEL` and `OLLAMA_EMBED`) are
removed from it, since v2 reads none of them. Anything the user added to the
block stays.

### `(Target) Remove() error`

Deletes the `ragcode` entry. If the file, the servers key or the entry is
missing, it returns nil and leaves the file as it is.

## Behaviour details

**Files that cannot be parsed are never overwritten.** `Write` and `Remove`
return an error that names the file when it is not a JSON object, has content
after the object, or has a servers key that is not an object. JSON with comments
counts as invalid. A missing or blank file is treated as empty.

A changed file is replaced through a temporary file and a rename, so a full disk
or a crash cannot truncate the user's config. If the path is a symlink, as
dotfile managers create, the file it points to is replaced and the link stays.
The permission bits are kept.

The original layout is not kept: the file comes back with sorted keys and
two-space indentation, and without a byte order mark. Numbers stay exactly as
written. A file whose content does not change is not rewritten.

Three clients differ from the rest:

- Zed expects another entry shape, with `"source": "custom"`. Its writer
  replaces the whole `ragcode` entry, including settings added to it.
- Continue has a file of its own for the entry. `Remove` deletes the entry but
  not the file.
- Codex keeps its config in TOML, so its own CLI edits it, with `codex mcp add`
  and `codex mcp remove`. Each call has a 30-second timeout.

The `codex` binary is searched on `PATH`, then in the OpenAI ChatGPT extension
of VS Code, VS Code Insiders, Cursor and Antigravity. The extension names its
platform folders `x86_64` and `aarch64`, not `amd64` and `arm64` as Go does. If
there is no CLI, the error is `idepaths: codex CLI not found`.

## Testing

```bash
go test ./internal/idepaths/
```

The tests point the home directory at a temporary one and use a fake `codex`
script. The path tests run only on the system they describe: Linux, Windows, or
macOS for Zed. The Codex test skips on Windows. `zz_verify_test.go` covers
damaged config files, symlinks and the consistency of the table.

## See also

- [install](../install/README.md) and [uninstall](../uninstall/README.md): the callers
- [cmd/rag-code-mcp](../../cmd/rag-code-mcp/README.md): the command the entries start
