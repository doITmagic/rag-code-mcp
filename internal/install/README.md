[RagCode](../../README.md) › [internal](../README.md) › install

# install

Package `install` sets RagCode up on the current machine. It does the work of
[`rag-code-install`](../../cmd/rag-code-install/README.md), which only parses
flags and calls `Run`.

After an install with the default flags the server binary is in
`~/.ragcode/bin` and `config.yaml` in `~/.ragcode`. The embedding runtime and
the model are on disk, and every supported AI client found on the machine starts
that server. `~/.ragcode` stands for `$RAGCODE_HOME` when that variable is set.

## Where it sits

```mermaid
graph LR
    CMD[cmd/rag-code-install] -->|Run| IN[install]
    IN -->|HomeDir, DefaultPath, Load| CFG[internal/config]
    IN -->|Targets, Write, Remove| IDE[internal/idepaths]
    IN -->|Ask, Mark, Binary, StopProcess, FindOllama,<br/>DropOllamaContainer, RemoveOllamaVolume| UN[internal/uninstall]
    IN -->|FromConfig, ServerPaths, Ensure| LL[internal/llama]
    IN -->|Replace, LinkCommand| UPD[internal/update]
    IN -->|removal of v1| DOCKER[docker CLI]
    UN --> DOCKER
```

Docker is used only to remove what older versions left behind. An install works
without it.

## Files

| File | Contents |
|:---|:---|
| `install.go` | `Options`, `Run` and one helper per step |
| `v1.go` | `removeV1`: finds and deletes a RagCode v1 install |

## Key types and functions

`Run(ctx, Options)` performs the whole install. `Options` mirrors the
[flags of the installer](../../cmd/rag-code-install/README.md#flags), plus `In`
and `Out`, which default to stdin and stdout. The two unexported fields exist
for the tests: `srcDir` is where the server binary is copied from, and `ensure`
replaces the download.

`Run` returns an error in these cases only:

- the installer cannot find its own executable, or `rag-code-mcp` is not next
  to it;
- the user declines to replace an existing install, or presses Ctrl+C at that
  question;
- copying the binary fails;
- `config.yaml` cannot be written, read or validated.

Every later problem is printed as a warning and the install goes on. A failed
download, for example, is tried again by the server on first use. This also
holds for a context cancelled after the question: the download stops, the
remaining steps still run and `Run` can return nil.

## The steps in detail

```mermaid
flowchart TD
    A[start] --> B{rag-code-mcp next to installer?}
    B -- no --> X[error]
    B -- yes --> C{already installed and not -y?}
    C -- answer no --> Y[error: cancelled]
    C -- yes / -y --> E[StopProcess, copy binary,<br/>link the command ragcode]
    E --> F[config.Load: keep or write config.yaml]
    F --> D[removeV1 if ~/.local/share/ragcode exists]
    D --> H[remove ragcode-ollama container and volume;<br/>stop left-over llama-server]
    H --> G{-skip-download}
    G -- no --> I[download runtime and model]
    G -- yes --> J
    I --> J[IDE configs unless -skip-ide]
    J --> K[PATH]
    K --> L[summary]
```

### Binary

When a server is already installed, the user is asked `Replace it? [Y/n]`. An
empty answer means yes, and so does a closed stdin. Ctrl+C (a cancelled context)
ends the run with nothing changed.

Servers running from the installed path are stopped before the copy. The new
file is written next to the old one and renamed over it, because writing into a
binary that is still running fails with "text file busy". Windows needs an
extra move, which [`update.Replace`](../update/README.md) handles.

Then [`update.LinkCommand`](../update/README.md#key-types-and-functions) makes the
command `ragcode` next to it. If that fails, the installer warns and goes on.

### Config

`config.Load` writes the default `config.yaml` when there is none and leaves an
existing file alone. The values it returns, environment overrides included,
decide which runtime and model the later steps use. See
[config](../config/README.md).

An invalid config stops the run after the binary has been replaced, but before
anything of v1 is removed.

### Earlier Ollama install

The v2 pre-releases ran Ollama in a container named `ragcode-ollama`, created
with `--restart always`. RagCode runs the embedding model itself now, so that
container would hold its memory for nothing. `removeOllama` deletes it together
with its volume. A `ragcode-ollama` container left by v1 is removed here too,
not in `removeV1`. If Docker is missing or does not answer, the step does
nothing.

[uninstall](../uninstall/README.md#removeollamactx-outcome-error) explains how a
container is recognised as RagCode's. Any other container with that name is
left alone, with a warning.

The server does the same cleanup at its first start. When the container mounts the
named volume, both write the file `cache/ollama-volume-pending` before they remove
the container, and delete it when the volume is gone. **Keep that order on both sides.** The reason is in
[cmd/rag-code-mcp](../../cmd/rag-code-mcp/README.md#the-container-of-the-ollama-versions).
If the installer dies in between, a later install or server start finds the file
and removes the volume.

If Docker refuses a removal, the installer prints Docker's answer and the two
commands to run by hand. The server skips its own cleanup once it has written
the marker `cache/ollama-removed`. When there is a pending file, the installer
therefore deletes that marker too, and the server looks again at its next start.

A volume with neither a container nor a pending file is kept, and so is a host
directory that was mounted instead of a volume.

### Embedding runtime

The installer first stops every `llama-server` that runs from RagCode's own
download path. Such a process can outlive a RagCode that was killed, and it
would hold the files and the memory. A server set with `llama_server` in the
config belongs to the user and is not stopped.

After that it downloads the runtime and the model, unless both are present or
`-skip-download` was given. The download is described in
[llama](../llama/README.md).

### IDE configs

`Write` runs for every entry of [`idepaths.Targets()`](../idepaths/README.md).
Clients that are not installed are skipped without a message. A config file that
cannot be edited gives a warning.

### PATH

On Linux and macOS two lines, `# RagCode MCP` and the `export PATH=...`, are
appended to `~/.zshrc` when `$SHELL` is zsh and to `~/.bashrc` otherwise.
Nothing is added when the file already mentions the bin directory. The
uninstaller looks for exactly these two lines, so change them in both packages
together.

On Windows nothing is changed. The installer prints a PowerShell command
(`windowsPathHint`) that the user can paste in cmd or PowerShell. The obvious
alternatives damage the user's `Path`:

- `setx PATH "%PATH%;..."` in cmd copies the machine `PATH` into the user's and
  cuts it at 1024 characters. In PowerShell it stores a literal `%PATH%`.
- `[Environment]::SetEnvironmentVariable` writes the expanded value, so entries
  such as `%USERPROFILE%\...` stop following their variable.

The printed command appends to the raw registry value and writes it back as
`REG_EXPAND_SZ`, so those entries stay expandable. It then sets and clears a
throwaway variable, which makes new windows see the change. It contains no `$`,
because an outer PowerShell would expand it.

### Summary

The last lines show the binary, the config, the embedder and the index
directory, followed by an `mcpServers` entry to paste into a client the
installer does not know.

## Removing RagCode v1 (`v1.go`)

Nothing of v1 can be reused: its indexes are not compatible, and projects are
indexed again on first use. `removeV1` runs when `~/.local/share/ragcode`
exists. It runs only after the v2 binary is in place and its config loads, so an
install that stops earlier leaves v1 working.

1. Remove the container `ragcode-qdrant`.
2. Remove the `ragcode` entry from the client configs v1 wrote. The list is in
   `removeV1IDE`. Several of these paths differ from the ones in `idepaths`.
3. Stop a running v1 server and delete `~/.local/share/ragcode`. A server left
   running would answer from deleted files, without its database.
4. Remove v1's `export PATH` line from `~/.bashrc`, `~/.zshrc` and `~/.profile`.
   Only the exact line with the absolute path matches.
5. Delete v1's Qdrant collections: the directories in
   `~/.local/share/qdrant/collections` whose name starts with `ragcode`.

None of these steps can stop the install. Most failures print a warning, but a
container that could not be removed is not reported.

`~/.local/share/qdrant` is a generic path that the user's own Qdrant may share.
The whole directory is deleted only when no other collection is left and it
holds nothing except `collections`, `aliases`, `raft_state.json` and `.deleted`.
If the collections cannot be listed, the directory is kept with a warning.

v1's Qdrant wrote its files as root, so a plain delete may fail. The installer
then runs `rm -rf` in a throwaway `qdrant/qdrant` container. If that fails too,
it prints the `sudo rm -rf` command.

v1 is kept, with a warning, when `RAGCODE_HOME` is the v1 directory or lies
inside it, because the cleanup would delete the binary just installed. The check
compares file identity, so symlinks, relative paths and a different letter case
are recognised. A path that cannot be resolved counts as inside.

## Known limitations

- The command `ragcode` reads `~/.ragcode` too, unless `RAGCODE_HOME` is set in the
  terminal where it runs.
- The client entries carry `--config` but not `RAGCODE_HOME`. After an install
  into a custom directory, that variable must also be set where the client starts
  the server. Without it the server keeps its index and logs in `~/.ragcode`.
- Only bash and zsh are handled for `PATH`. A user of another shell, such as
  fish, gets the line in `~/.bashrc`.

## Testing

```bash
go test ./internal/install/
```

The tests use a temporary `HOME`, a fake `docker` script on `PATH` and a stub
instead of the download, so nothing is fetched. The ones that need shell scripts
skip on Windows. `prompt_test.go` covers Ctrl+C and a closed stdin at the
question, `zz_verify_test.go` a cancelled context and a reinstall under zsh.

## See also

- [cmd/rag-code-install](../../cmd/rag-code-install/README.md): the flags
- [uninstall](../uninstall/README.md): the reverse of this package
