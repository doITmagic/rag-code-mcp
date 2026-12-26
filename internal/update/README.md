[RagCode](../../README.md) › [internal](../README.md) › update

# update

Package `update` finds newer RagCode releases and installs them over the
installed binary. It serves the automatic update at server start,
`rag-code-mcp -update` and the release check in `rag_server_info`.

## Where it sits

| Caller | What it uses |
|:---|:---|
| [`cmd/rag-code-mcp`](../../cmd/rag-code-mcp/README.md) | `Source`, `Latest`, `Less` and `Run` for the updates; `Remember` at start |
| [`tools`](../../tools/README.md) | `Source`, `Cached`, `Latest` and `Less` for the `update` block of `rag_server_info`; `Replaced` and `RestartNote` in its answers |
| [`install`](../install/README.md) | `Replace`, to put the server binary in place |

The package takes `WriteAtomic` and `LockFile` from
[`index`](../../index/README.md), and `HomeDir` from [`config`](../config/README.md).

## Files

Everything is in [`update.go`](update.go).

## Key types and functions

`Source(current)` picks the GitHub endpoint for a server of that version. See
[Pre-releases](#pre-releases).

`Latest(ctx, client, url)` returns the newest release tag at `url`, or `""` when
it is unknown. The answer is cached for 24 hours. A failed check is cached for
one hour, so an unreachable GitHub is not asked at every start. A request the
caller cancelled is not cached, because it says nothing about the release.

`Cached(url)` reads that cache without a request and says whether the entry is
still fresh. It ignores a tag that came from another URL, because a pre-release
and a final release ask different ones.

`Less(a, b)` orders `vMAJOR.MINOR.PATCH` tags:

- The `v` is optional and `+build` metadata is ignored.
- A pre-release is older than its final release.
- Two pre-releases of one version are ordered by name, with digits compared as
  numbers: `beta3` < `rc2` < `rc10`.
- If either tag does not parse, the answer is false. A `dev` build is therefore
  never updated, not even with `-update`.

`Run(ctx, source, target, current)` calls `Install` while holding
`cache/update.lock`, so that several servers starting together do not race. Both
return the installed version, or `""` with a nil error when there is nothing
newer. `Run` returns `index.ErrLocked` when another process holds the lock.

`Remember(path)` records the binary this process started from. `Replaced()`
becomes true once another file is at that path, after an update or a reinstall.
`Remember` is not safe for concurrent use: call it once, before serving.

`Replace(src, dst)` renames `src` over `dst`. Windows cannot overwrite a running
`.exe` but can rename it, so there the old file first moves to `dst.old`. The
next replacement deletes it.

`LinkCommand(bin)` makes the command `ragcode` (`CommandPath(bin)`) next to the
server binary: a symlink, or a hard link on Windows, where a symlink needs special
rights. The hard link keeps leading to the old program after an update, so the
installed server calls it at every start. That also gives the command to those who
got this version through the automatic update, which never runs the installer. The
new link takes the place of whatever has that name.

## How Install works

1. **Find the release.** `source` is a directory or a URL. A directory must hold
   the archive for this platform, named as in `AssetName`, and `checksums.txt`.
   A URL must answer like GitHub's latest-release API or like its list of
   releases. From a list the newest tag is taken, whatever the order. If the tag
   is not newer than `current`, nothing is downloaded.
2. **Check it.** The SHA-256 of the archive must match its line in
   `checksums.txt`. A missing line is an error too.
3. **Extract the server** to a temporary file next to `target`. Files left there
   by an update that was killed are deleted first.
4. **Run it.** The new binary must answer `-version` within 10 seconds, which
   rejects a broken file or one built for another platform. If the version it
   reports is not newer than `current`, `Install` returns `""`. For a directory
   this is the only version check, since there is no tag to compare.
5. **Replace `target`.** On Linux and macOS a running server keeps the old file
   until it exits.

If any step before the last fails, `target` is not touched. Each HTTP request of
`Install` has a timeout of 5 minutes and reads at most 256 MiB. `Latest` uses
the client it is given, so the caller sets the timeout there.

Without a token GitHub answers 60 API requests an hour from one internet
address, which many computers may share. When a server answers 403 or 429
because of such a limit, the error says so and gives the time to try again, from
`Retry-After` or `X-RateLimit-Reset`. Any other status is reported as it is.

## Automatic update

With `auto_update` on, the server looks for a newer release in the background
after it starts. It does this only when the running process is the installed
binary. A development build, a Homebrew binary or a copy elsewhere is left
alone.

With the default source it asks `Latest` first, so GitHub usually gets one
request a day. Two cases ask more often: a failed check is repeated after an
hour, and a newer release is requested at every start until it is installed. A
source set with `update_source` skips the cache and is read at every start.

An update does not restart anything. The servers already running keep the old
version until their MCP client restarts them. In the meantime `Replaced` is true
in each of them, and `tools` adds `RestartNote` to the answers, so that the agent
asks the user to reconnect.

Restart all AI clients after an update from v2.0.1 or older. An old server that
stays open can take over the file watcher from a new one that closes, and it
drops the source files over 256 KiB, which it does not index. The next new server
puts them back, but has to embed them again.

The keys `auto_update` and `update_source` are described in
[config](../config/README.md). The first one controls only this automatic
update: `-update` and the check in `rag_server_info` work without it.

### Pre-releases

A final release takes only final releases. A pre-release follows the list of all
releases, so its testers report on current code: `v2.1.0-rc1` would move to
`v2.1.0-rc2`, then to `v2.1.0`, and from there only to final releases. The list
endpoint returns the last 20 releases.

## Files written

All paths are under `~/.ragcode`, or `$RAGCODE_HOME` when set.

| Path | What |
|:---|:---|
| `cache/update.json` | the last tag, the URL it came from and the time of the check |
| `cache/update.lock` | held while one process installs an update |
| `bin/rag-code-mcp[.exe]` | the installed server, replaced by a newer release |
| `bin/rag-code-mcp.exe.old` | the previous server, on Windows only |
| `bin/ragcode[.exe]` | the command, a link to the server |
| `bin/ragcode.exe.old` | the previous command, on Windows only |

## Testing

```bash
go test -race ./internal/update/
```

The install tests use a shell script as the release binary and skip on Windows.

To try a whole update by hand:

1. Set `RAGCODE_HOME` to an empty directory.
2. Build the server with `-ldflags "-X main.Version=v2.0.0"` into
   `$RAGCODE_HOME/bin`.
3. Put an archive with a newer version and its `checksums.txt` (made with
   `sha256sum`) in another directory.
4. Set `RAGCODE_UPDATE_SOURCE` to that directory and run the installed server
   with `-update`.

## See also

- [cmd/rag-code-mcp](../../cmd/rag-code-mcp/README.md): the `-update` flag and the start sequence
- [tools](../../tools/README.md): the `update` block of `rag_server_info`
