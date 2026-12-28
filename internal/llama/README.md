[RagCode](../../README.md) › [internal](../README.md) › llama

# llama

Package `llama` keeps the embedding runtime on disk: llama.cpp's `llama-server`
and the GGUF embedding model. It downloads both once from pinned URLs and checks
them against pinned SHA-256 sums. The [`embed`](../../embed/README.md) package
runs the server. This one starts it only for a quick `--version` check after
unpacking.

## Where it sits

```mermaid
graph LR
    APP[internal/app] -->|FromConfig, ModelLabel| LL[llama]
    INST[internal/install] -->|FromConfig, Ensure, ServerPaths| LL
    UN[internal/uninstall] -->|ServerPaths, ModelName| LL
    EMB[embed] -.->|embed.Runtime: Ensure, Installed,<br/>RuntimeName, Env, ModelLabel| LL
    LL -->|Config, HomeDir| CFG[internal/config]
    LL -->|LockFile| IDX[index]
    LL -->|HTTPS| NET[download servers]
```

[`install`](../install/README.md) downloads the files up front. If that was
skipped or failed, the first call to `embed` that needs the model downloads them.
`embed` does not import this package. It uses `Options` through its own
`embed.Runtime` interface, and [`app`](../app/README.md) connects the two.

## What is pinned

The URLs and checksums are at the top of `llama.go`.

llama.cpp is release `b12359`, for Linux, macOS and Windows, each on amd64
and arm64. On any other platform `Ensure` fails and tells the user to set
`llama_server`.

The model is `embeddinggemma-2-Q8_0.gguf`: Google's EmbeddingGemma 2 with
271M parameters and 8-bit weights, 309,855,456 bytes. It comes from a fixed
revision of `ggml-org/embeddinggemma-2-GGUF` on Hugging Face.

### Variants

Linux and Windows have a `cpu` and a `vulkan` build. macOS has one build, which
includes Metal, so there the variant makes no difference.

`auto`, the default, picks Vulkan only when it finds both an NVIDIA driver and a
Vulkan loader, and the CPU build otherwise. On Linux it looks for
`/proc/driver/nvidia/version` and for `libvulkan.so.1` in the usual library
directories. On Windows it looks for `nvapi64.dll` and `vulkan-1.dll` in
`System32`. Other GPUs can work too, but the user has to set
`embed_runtime: vulkan`.

With `auto`, `llama-server` may load only NVIDIA's Vulkan driver: `Env` sets
`VK_LOADER_DRIVERS_SELECT=nv*`, unless the user has set that variable. When the
NVIDIA card cannot be used, for example after a driver update until the computer
is restarted, the model then runs on the CPU. Otherwise it would run on the
graphics inside the processor. On an i9-14900K that took 7 to 47 s for texts that
the CPU did in 3.5 s. The runtime name in `rag_server_info` still says `vulkan`.
Vulkan loaders older than 1.3.234 do not know the variable and ignore it.

### System libraries

Some systems lack a library that `llama-server` needs. Ubuntu images such as the
one for WSL have no `libgomp.so.1`, and a new Windows has no Microsoft C++
runtime. After unpacking, the package therefore runs `llama-server --version`.
If that fails on Linux or Windows, it downloads the missing libraries, puts them
next to `llama-server`, where the loader looks first, and tries again. The
system itself is not changed. The libraries come from conda-forge and from
Microsoft's Visual Studio packages, and their checksums are pinned too.

If the server still does not start, the unpacked files are removed. The error
contains the server's output and, on Linux and Windows, what to install by hand.
The process remembers this failure for an hour, because the engine keeps
retrying and each try would download the archives again. After installing the
missing package, restart RagCode instead of waiting. Two failures are not
remembered, because the next try can succeed: a check that timed out after a
minute, which an antivirus or a busy disk can cause, and a failed download of the
libraries.

### Changing a pin

- A new `Tag` needs new checksums for every archive in `runtimes`. Check also
  that the messages `embed` uses to recognise an input that is too long have not
  changed. See [`embed`](../../embed/README.md#inputs-longer-than-the-context).
- A new built-in model needs a new `ModelName`. Under the old name the index
  would keep the old vectors and mix new ones in. Update `modelSHA` and
  `modelSize` too, and the context window in `embed.DefaultTokens` and
  `config.BuiltinModelTokens`.
- An update does not remove the files of the previous pin. They stay on the
  user's disk until RagCode is uninstalled. In a directory set by `RAGCODE_HOME`
  the uninstaller removes only the files it knows, so add the old model file to
  `owned` in [`uninstall`](../uninstall/README.md).

## Where files go

| Path | Contents |
|:---|:---|
| `~/.ragcode/llama/<tag>-<variant>/` | `llama-server`, its shared libraries and licence, and any system libraries that were missing. |
| `~/.ragcode/models/embeddinggemma-2-Q8_0.gguf` | The model. |
| `~/.ragcode/cache/llama.lock` | The lock held while downloading. |

`~/.ragcode` is `RAGCODE_HOME` when that is set.

The other tools in the release archive are not unpacked. Entries are written
flat into the directory, and a link may only name another unpacked file.

## Key types and functions

`FromConfig` builds an `Options` from the config keys `embed_runtime`,
`llama_server` and `embed_model`. The zero `Variant` means `auto`.

`Ensure` returns the paths of the server and the model, and downloads what is
missing. A `llama_server` or `embed_model` that is not a file is an error. There
is no fallback to the download, so a typo does not silently select another model.

`Installed` and `Ensure` only look for the files. The built-in model is checked
against its SHA-256 when it is downloaded and never again, so later damage to
the file goes unnoticed.

`ServerPaths` lists the downloaded server of each variant for the current `Tag`.
The installer and uninstaller use it to stop servers left running. It never
includes the user's own `llama_server`.

### Download

Only one process downloads at a time. The others wait for `llama.lock` and say
so through `Progress`.

A file is downloaded under a temporary name and renamed only when its checksum
matches. The runtime directory likewise appears only when it is complete. A
failed download leaves nothing behind and the next one starts from the
beginning. If a process was killed, the next `Ensure` that has to download
removes its temporary files. It does so only in the directories RagCode owns,
never next to a `llama_server` or `embed_model` of the user.

A download has no total time limit, so a slow connection can finish. It fails
with `ErrStalled` when less than 64 KiB arrive in 2 minutes. Waiting for the
response headers counts towards that, but time spent writing to disk does not.
Waiting for the lock has no limit either: its holder is downloading under the
same rule, and the lock of a dead process is released.

The context passed to `Ensure` ends both the wait and the download.

### Model name and the index

`ModelLabel` is the model name stored with each index. For the built-in model it
is `embeddinggemma-2-Q8_0`. For an `embed_model` it is the file name without
`.gguf`, then `@` and a 12-character fingerprint, such as
`my-embed@3fa9c01b77d2`.

The fingerprint is there because vectors of two models cannot be compared, even
when they have the same size. Another file under the same name must count as
another model, and the next index run after a restart then embeds everything
again. Moving the file to another directory does not change its name.

The fingerprint covers the file size and the first and last MiB, since reading
the whole file at every start would be slow. **It misses a change in the middle
of a file that keeps its size.** A file that cannot be read gets a name without
a fingerprint.

For an `embed_model`, `ModelLabel` reads the file on every call. That is how
`embed` notices a file [replaced while RagCode runs](../../embed/README.md#model-check).

## Testing

```bash
go test ./internal/llama/
```

The tests need no network or build tag. A local HTTP server stands in for the
download servers, and most tests replace `tryServer`, because the files they
unpack are not real programs.
