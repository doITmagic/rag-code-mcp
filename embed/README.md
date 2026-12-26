[RagCode](../README.md) › embed

# Embed Package

Package `embed` turns text into vectors. The index and the engine see only the
`Embedder` interface. Behind it, `Llama` runs llama.cpp's `llama-server` as a
child process and talks to it over HTTP on `127.0.0.1`. Tests use `Fake`, which
needs no model.

The server starts on the first call that needs it and stops after 30 idle
minutes, or after 2 when it has read long texts, as an index run does. A search uses the server of another RagCode process when one is
running, so that several sessions that only search load the model once. Most of the code in this package deals with that process: starting it
once for many callers, not blocking a search on a download, and leaving nothing
behind when RagCode is killed.

## Where it sits

```mermaid
graph LR
    App[internal/app] -->|NewLlama, Warm, Close| Embed[embed]
    Index[index] -->|Embed, Dimension, Model, DocText| Embed
    Engine[engine] -->|Embed, Dimension, Model, QueryText| Embed
    Tools[tools] -->|Status, errors| Embed
    Embed -.->|Runtime interface| Llama[internal/llama]
    Embed -->|start, POST /v1/embeddings| Server[(llama-server child process)]
```

- [internal/app](../internal/app/README.md) builds the embedder from the
  config, or takes the one a test passes in.
- [index](../index/README.md) embeds symbols. It stores `Model` with the index
  to notice a model change.
- [engine](../engine/README.md) embeds search queries. It marks its calls with
  `WithoutFetchWait`, so a search does not wait for a download.
- [tools](../tools/README.md) shows `Status` in `rag_server_info` and turns the
  errors into answers.
- [internal/llama](../internal/llama/README.md) finds and downloads
  `llama-server` and the model. `Llama` reaches it through the `Runtime`
  interface.

## Files

| File | Contents |
|------|----------|
| `embed.go` | `Embedder`, `WithoutFetchWait`, and the errors except `ErrLowMemory`. |
| `llama.go` | `Llama`: batches, cutting long inputs, the HTTP request, `Dimension`, `Status`, `Warm`. |
| `server.go` | The child process: download, start, wait for the model, idle stop, removal of orphans. |
| `share.go` | Searching with the server of another process. |
| `mem*.go` | `ErrLowMemory` and the free-memory reading of each platform. |
| `proc_*.go`, `alive_*.go` | Process attributes of the child, and `pidAlive`. The Windows `pidAlive` is in `proc_windows.go`. |
| `prefix.go` | `QueryText` and `DocText`. |
| `fake.go` | `Fake`. |

## Key types and functions

### Embedder

`Embed` returns one vector per text, in order. If any batch fails, the whole
call fails and no partial result is returned. An implementation must be safe for
concurrent use and must honour `ctx`.

Callers tell failures apart with `errors.Is`:

| Error | Meaning |
|-------|---------|
| `ErrUnavailable` | The server could not be started or reached, or gave a bad answer. `Llama` also returns it when `ctx` ends, together with the error of `ctx`. The next two errors are wrapped in it. |
| `ErrFetching` | The runtime or model is being downloaded, and the call was marked `WithoutFetchWait`. |
| `ErrModelChanged` | The model file is not the one the index was named after. |
| `ErrLowMemory` | Too little free memory to load the model. **It is not wrapped in `ErrUnavailable`**, so check for it separately. |

### Llama

Set the exported fields before the first call. A zero does not mean the same
thing in each of them:

| Field | Zero means |
|-------|------------|
| `Threads` | llama.cpp picks the number of threads |
| `MinFreeMB` | no memory check |
| `IdleStop` | 30 minutes; use `IdleNever` to keep the server until `Close` |
| `MaxTokens` | `DefaultTokens` (8192), the context window of the built-in model |

`Status` never starts, downloads or waits for anything. Its `state` is one of:

| State | Meaning |
|-------|---------|
| `running` | The model is loaded, by this process or by the one whose server the last search used. |
| `starting` | The files are being downloaded or the model is loading, even if the call that began it gave up. |
| `stopped` | The next call starts the server. |
| `not_installed` | The next call downloads the files first. |

`error` in the status says why the last start or download failed. If the server
dies on its own, the state is `stopped`.

`Close` stops the server and ends calls that wait for a download or a model
load. Later calls that need the server fail with `ErrUnavailable`.

### Fake

`Fake` derives a unit vector from a hash of the text, so equal texts get equal
vectors. Similar texts do not get similar vectors, so do not test ranking by
meaning with it. `Fail` makes the next N calls to `Embed` fail. An open `Fetch`
channel stands for a download in progress.

## The llama-server client

```mermaid
flowchart TD
    A[Embed texts] --> B[take the next batch]
    B --> Q{short search, no server of its own,<br/>one of another process free?}
    Q -->|yes| P[POST to that server, at most 2 s]
    P -->|one vector per input| I
    P -->|anything else| S
    Q -->|no| S{server running?}
    S -->|no| T[check memory, get the files, check the model name,<br/>sweep orphans, start, wait for /health]
    S -->|yes| D[POST /v1/embeddings]
    T --> D
    D -->|connection error, first time| E[wait 1 s]
    E --> S
    D -->|input too large| K[embed the texts one by one,<br/>cutting each refused text]
    K --> S
    D -->|other error or bad reply| F[ErrUnavailable]
    D -->|one vector per input| I{more texts?}
    I -->|yes| B
    I -->|no| J[return all vectors in order]
```

### The child process

#### Start

The server gets a free loopback port and one slot. Its API key is random and is
passed in the environment variable `LLAMA_API_KEY`, because other
users could read it on the command line. Another process can take the port
before the server binds it. That call then fails, and the next one picks a new
port.

#### Model load

The call polls `GET /health` until the model is ready. A caller
that gives up leaves the load running, and the next call waits for the same
server. A load that takes more than 15 minutes (`loadCeiling`) is stopped, and
the call after that starts a new server. When a load fails, the error carries
the last lines the server printed.

A Vulkan server that ends while loading, mostly because other programs hold the
video memory, is started again on the CPU (`--device none`) within the same call.
The vectors are nearly the same (cosine 0.9999 over 14 texts), so they fit the
same index. `Status` then says so next to the runtime name, and the next server
tries the GPU again. If a load on the GPU hangs until
`loadCeiling`, the error suggests `embed_runtime: cpu`.

#### Download

A download runs under the embedder's own context. A caller that
gives up does not cancel it, and later calls wait for the same one. Only `Close`
cancels it. A stalled download ends by itself, as described in
[internal/llama](../internal/llama/README.md#download).

A call marked `WithoutFetchWait` starts the download if none runs and returns
`ErrFetching` at once. It still waits for a model that is loading, which takes
seconds. If a download fails while no call waits for it, the next marked call
returns that failure once, and the call after it tries again. Without this, an
offline machine would answer "downloading" forever.

#### Model check

Before each start, the current name of the model file is
compared with the name the embedder was created with. If they differ, the call
fails with `ErrModelChanged` and no server starts, because vectors of two models
must not mix in one index. Restarting RagCode or putting the old file back
solves it. A file that could not be read when RagCode started is also refused
once it appears, until a restart.

`Dimension` makes the same check when it returns the cached size and no server
runs, since the index asks for the size before it drops a collection.
[internal/llama](../internal/llama/README.md#model-name-and-the-index) explains
how the name is made.

#### Idle stop

One timer is reset when the last active call ends. It is also set
when a caller abandons a model load. Searches of [other processes](#one-server-for-several-processes)
count as use. To stop the server, `Llama` sends an interrupt and kills it after
3 seconds. On Windows it kills it directly.

The server keeps the memory of the longest text it has read until it ends.
Measured on a CPU with 2 threads: 430 MB after loading the model, 500 MB after a
text of 2 KiB, 640 MB after 6 KiB, 820 MB after 12 KiB. So a server that has
read a text over 4 KiB (`longText`) stops after 2 idle minutes (`longIdle`), or
after `IdleStop` when that is shorter. Index runs read such texts, searches do
not. With `IdleNever` the server stays up in both cases.

llama-server can also unload the model by itself (`--sleep-idle-seconds`), and
`/health` requests do not count as activity. The flag is therefore set to
`IdleStop` plus a minute, and at least 10 minutes, so our own stop comes first.
It also frees the memory of a server whose owner was killed. `IdleNever` turns
it off.

#### Orphans

On Linux the kernel kills the server when RagCode dies. That signal
is tied to the thread that started the child, so the goroutine in `start` stays
locked to its thread until the child exits.

Other systems do not do this, so each running server also has a record,
`~/.ragcode/run/llama-<owner pid>.json`, readable only by the user.
`NewLlama` and every server start call `sweep`, which goes through the records:

- If the owner still runs, the record is left alone.
- If the owner is gone and the port answers `/props` with the recorded key, the
  server is killed. The key check protects a process that has reused the pid.
- If the server is still loading its model, the record stays for the next sweep.
- In any other case only the record is removed.

The record is named after the owner, and `sweep` does not spare the records of
its own process. Use one `Llama` per process and run directory: creating a
second one kills the server of the first.

#### One server for several processes

Every open client session has its own RagCode process, and a loaded model takes
0.4 to 0.9 GB of memory, or more than 1 GB of video memory. So a call marked
`WithoutFetchWait`, in a process without a loaded server, first looks in
`~/.ragcode/run` for the server of another process. An index run never does: it
always uses the server of its own process, because its batches would hold up the
searches of everyone else.

A server is used only when all of this holds:

- Its record names the same model, runtime, `MaxTokens` and `Threads`. Records
  of releases that did not write these fields match nobody.
- Its owner and the server still run.
- `/props` accepts the recorded key and names the model file of the record. This
  check decides, since a pid or a port may belong to another program by now, even
  to a `llama-server` that has no key and accepts any. Requests
  go only to `127.0.0.1` and redirects are not followed.
- Its owner is not indexing.

The model file of this process is checked as [before a start](#model-check). Free
memory is not checked, since nothing is loaded.

The search falls back to its own server when no such server exists, when the
model is still loading, or when the answer fails or is wrong. The whole attempt
takes at most 2 seconds (`borrowWait`). After a fallback the process has its own
server and uses that one. A request over 1 KiB (`borrowBytes`) goes to the own
server directly, because a slow CPU may need longer than that for it.

The modification time of the record carries two things, so that nobody rewrites
a file others are reading:

- A search that uses the server sets it to now. The owner reads it before its
  idle stop.
- An index batch sets it 10 minutes ahead, and to 3 seconds ahead when it ends.
  A time in the future means that the owner is indexing.

When the owner exits, its server goes with it, and the next search of another
process loads the model again. Two processes that start searching within the
seconds of one load each start a server.

### Batching

A request holds at most 16 texts and 8 KiB of text. A longer text goes alone.
The server embeds inputs one after another, so a bigger request would gain
nothing and would delay a search query queued behind it.

A slow CPU reads about 1 KiB a second, and a search would wait 8 seconds behind
8 KiB. Each request of an index run therefore measures the speed, and the next
one holds what the server reads in about a second (`batchTime`), between 1 KiB
and 8 KiB. The first request holds 1 KiB. A single long text is never split, so
a search can still wait for one.

### Inputs longer than the context

`Embed` does not estimate tokens. It sends the whole text, and the server
refuses one that is too long, naming its token count and its limit. The texts of
that batch are then embedded one by one. Each refused text is cut in proportion
to those numbers, to slightly under the limit, and sent again. A refusal without
numbers cuts the text in half. A cut never splits a UTF-8 character.

The refusals are recognised by their wording. **Check both when you change the
pinned llama.cpp release**, or long symbols will fail instead of being cut:

- `input (N tokens) is too large to process ... (current batch size: M)`: the
  input is over `MaxTokens`.
- `input (N tokens) is larger than the max context size (M tokens)`: the model
  was trained for a shorter context than `MaxTokens`. This happens only with a
  model of your own.

### Retry and timeouts

An embedding request has no timeout of its own, because a long input can take a
minute on a CPU. The caller's context ends it.

A connection error is retried once after a second, which also restarts a server
that died. A failed start, an HTTP error and a malformed reply are not retried.

### Dimension

`Dimension` embeds a short probe text once and caches the vector size, so its
first call can start the server or a download. A failed probe is not cached.

### Low memory

With too little free memory, loading the model only swaps or gets killed, and
every retry starts it again. A call that has to start the server therefore first
checks that `MinFreeMB` is available, and otherwise returns `ErrLowMemory`
before starting or downloading anything. A server that already runs is not
checked.

`Warm` loads the model ahead of the first call, unless another process has a
server this one can use. Nobody is waiting for it, so it
asks for twice `MinFreeMB` and leaves no error in `Status`. It never downloads:
if a file is missing, it does nothing.

On macOS and the BSDs the package cannot read free memory, so the check never
fires there.

## Query and document prefixes

Embedding models expect queries and documents in a particular form. The family
is recognised by the start of the model name, ignoring case, any path before it
and any `:` tag after it.

| Family | `QueryText(model, q)` | `DocText(model, d)` |
|--------|-----------------------|---------------------|
| `embeddinggemma` | `task: code retrieval \| query: <q>` | `title: none \| text: <d>` |
| `qwen3-embedding` | `Instruct: Given a description of what a piece of code does, retrieve the code that implements it\nQuery: <q>` | `<d>` |
| anything else | `<q>` | `<d>` |

With `embed_model`, the name comes from the file name. If you rename an
EmbeddingGemma file to `my-model.gguf`, it loses its prefixes.

If you change `DocText` for a model in use, existing indexes must be rebuilt.
Their vectors were made with the old text, and the model name does not show the
difference.

## Configuration

[internal/config](../internal/config/README.md) documents the keys, their
defaults and limits. [internal/app](../internal/app/README.md) applies these:

| Key | Sets | llama-server flags |
|-----|------|--------------------|
| `embed_threads` | `Threads` | `-t`, `-tb` |
| `embed_max_tokens` | `MaxTokens` | `-c`, `-b`, `-ub` |
| `embed_idle_stop` | `IdleStop`; `0` in the config becomes `IdleNever` | `--sleep-idle-seconds` |
| `min_free_memory_mb` | `MinFreeMB` | none |
| `embed_warm_start` | whether `Warm` runs at process start | none |

`embed_runtime`, `embed_model` and `llama_server` choose the files and belong to
[internal/llama](../internal/llama/README.md).

### Speed on one machine

Recorded on 2026-11-19 on one laptop (i9-12900H, RTX 3050 Ti), with 6 threads
for the CPU build. One input of each length:

| Input | CPU | Vulkan |
|-------|-----|--------|
| 2000 bytes (about 660 tokens) | 3.1 s | 0.1 s |
| 12000 bytes (about 3700 tokens) | 22.9 s | 0.7 s |
| 24000 bytes (about 8000 tokens) | 61 s | 2.3 s |

Loading the model took 2.5 s on the CPU and 4.5 to 10 s with Vulkan. With
Vulkan, some input lengths also caused a pause of 50 to 65 s the first time they
were seen. The GPU driver caches that work afterwards.

Memory grows with the longest input seen, not with the configured context. On
the CPU the server peaked at 0.9 GB after the 12000-byte input and at 1.5 GB
after the 24000-byte one. With Vulkan it was 0.6 GB and 0.85 GB, plus video
memory. `embed_max_tokens` limits both time and memory, which is why a new install
reads [at most 2048 tokens](../internal/config/README.md#embed_max_tokens) of a text.

Code and Markdown came to about 3 bytes a token, so 8192 tokens are roughly
24 KB of source.

## Testing

```bash
go test ./embed/
```

The tests need no model, network or build tag. In `llama_test.go` the test
binary starts itself again as a stand-in for `llama-server` (see `TestMain`). The
stand-in repeats the two refusal messages from its own copy, so these tests do
not notice when a new llama.cpp release changes the wording.
