[RagCode](../README.md) › tools

# tools: the MCP tools

`tools` registers the seven `rag_*` tools on the MCP server and turns each
call into engine and store queries. An AI client sees nothing of RagCode
except what this package answers.

All tools except `rag_server_info` take `workspace_root`, the absolute path of
the project. A successful call returns one JSON text block,
`{status, message, data, index}`. A call that cannot be carried out returns a
tool error: `IsError` is set and the content is plain text, not JSON, that tells
the model what to do next.

No tool waits for a dependency that is down or still downloading. It says so
and returns.

## Where it sits

```mermaid
graph LR
    C[MCP client] -->|tools/call| T[tools]
    T -->|Workspace, Ready, Search, Scroll, Status, Index, IndexFiles| E[engine]
    T -->|Filter, Hit, MaxScroll| S[store]
    T -->|Analyze, Normalize, MatchQualified| P[parser]
    T -->|Skip, Secret, GitIgnored, LoadState, ReadStatus| I[index]
    T -->|Cached, Latest, Less, Replaced| U[internal/update]
    T -->|Status, ErrLowMemory, ErrFetching| EM[embed]
    E --> EM
    E --> S
    S --> V[vecdb]
```

[internal/app](../internal/app/README.md) calls `tools.Register` once at
start-up, and [cmd/rag-code-mcp](../cmd/rag-code-mcp/README.md) calls `Command` for a
[terminal command](#terminal-commands). Everything that touches a workspace goes through
[engine](../engine/README.md), with these exceptions:

- [parser](../parser/README.md) parses a file on the spot in
  `rag_read_file_context` and in the search fallback.
- [index](../index/README.md) lends its skip rules, so that the text search and
  the fallback see the same files as the index. It also gives the saved state
  of a root.
- [embed](../embed/README.md) reports the embedder state for `rag_server_info`.

From [internal/config](../internal/config/README.md) the package reads
`exclude_patterns`, `auto_create_ide_rules` and `embed_max_tokens`.

## Files

| File | Contents |
|---|---|
| [`tools.go`](tools.go) | `Register`, the response types, workspace resolution, and the helpers every handler uses |
| [`search.go`](search.go) | `rag_search`, ranking, and the fallback for a workspace with no index |
| [`grep.go`](grep.go) | the text search that runs beside an index lookup |
| [`usages.go`](usages.go) | `rag_find_usages` and `rag_call_hierarchy`; symbol resolution, twins, usages through interfaces |
| [`compact.go`](compact.go) | the one-line rows of the search, the usages and the callers |
| [`textcheck.go`](textcheck.go) | the [text check](#text-check) of `rag_find_usages` |
| [`receivers.go`](receivers.go) | the [receiver types](#receiver-types) `usages.go` works out for calls the index left open: relations, classes, members |
| [`receivers_eval.go`](receivers_eval.go) | the type of an expression and of a local variable, for the same |
| [`receivers_go.go`](receivers_go.go) | reads the source of a Go caller for them with `go/parser`, the other languages use tree-sitter |
| [`exports.go`](exports.go) | `rag_list_package_exports` |
| [`readfile.go`](readfile.go) | `rag_read_file_context` |
| [`index.go`](index.go) | `rag_index_workspace` and `rag_server_info` |
| [`command.go`](command.go) | `Command`: the [terminal commands](#terminal-commands) |

Ten seconds after the last answer, `tools.go` gives back the memory the calls
left behind: parsers, grammars and the text of searched files. A server can stay
idle for days, and every open client window has its own.

`tools_test.go` holds the test harness, described under [Testing](#testing).
These test files have names that do not say enough:

| File | What it covers |
|---|---|
| [`agent_surface_test.go`](agent_surface_test.go) | what the agent reads: no repeated fields, order of hits, wording of messages |
| [`lookup_test.go`](lookup_test.go) | the lookup tools answer while the embedder is down, loading or downloading |
| [`zz_verify_test.go`](zz_verify_test.go) | edge cases of all tools: caps, cycles, cancelled requests, degenerate files |
| [`fifo_unix_test.go`](fifo_unix_test.go), [`index_unix_test.go`](index_unix_test.go) | Unix only: skip rules of the fallback, detection of an interrupted run |
| [`junction_windows_test.go`](junction_windows_test.go) | Windows only: a junction that leaves the root is refused |

## The response

`Response` and `IndexInfo` in `tools.go` define the JSON. `data` depends on the
tool and `index` describes the state of the workspace index. Empty fields are
left out. `<`, `>` and `&` are not escaped, because an agent pays for every
character.

### Status values

| `status` | Returned by | Meaning |
|---|---|---|
| `ok` | every tool except `rag_index_workspace` | The answer is in `data`. A lookup that finds nothing is also `ok`, and `message` says what to try next. |
| `not_indexed` | search, usages, hierarchy, exports | The workspace has no index yet. `rag_search` still returns fallback results. |
| `indexing` | the same tools, and `rag_index_workspace` | A run is queued or in progress and the index was not complete before it. |
| `low_memory` | `rag_search` | The embedding server is not running and there is too little free memory to start it. The message gives the free and the needed amount. |
| `dependency_down` | search, usages, hierarchy, exports | The embedder or the index store cannot be used. |
| `ambiguous` | usages, hierarchy | Several symbols match. `data.candidates` lists them. |

While an index is built, an answer from it that would be `ok` becomes
`indexing`. It keeps its `data`, and the message adds that the results may be
incomplete. When the run only reads changed files again, as at every start of the
server and after an edit, the answer stays `ok` and `index.state` is `updating`: the message
says that the index is complete, except for the number of files still to be read.
Such a run is mostly over in less than a second. A lookup therefore waits up to one second for
it, at most once in 30 seconds, and then has nothing to say about it. `rag_read_file_context` stays `ok`, since it does not read the
index.

Only `rag_search` can report `low_memory` or a problem with the embedder. For
the other three lookup tools `dependency_down` always means the index store.

Bad input is a tool error, not a status. That covers an empty query, an unknown
mode, kind or language, a missing root, and a path outside the root. A
cancelled request is a tool error too.

If the installed binary was replaced while this server was running, every JSON
answer ends its message with a request to restart the server
([internal/update](../internal/update/README.md#automatic-update)).

### The `index` block

Every JSON answer about a workspace carries `index`:

| `index.state` | When |
|---|---|
| `indexing` | a run is in progress, in this server or in another process |
| `queued` | a run is waiting |
| `updating` | a run is waiting or in progress, and the run before it had finished: only files changed since then can be missing or out of date |
| `not_indexed` | no run has ever recorded a phase |
| anything else | the last recorded phase, such as `done`, `failed` or `interrupted` |

The other fields appear only when they have something to say:

- `done` and `total` count the files of the run. They are left out once the
  state is `done`.
- `branch` is the git branch of the run, and `age` the time since the last
  finished run.
- `error` is the error of the last run. After a restart it comes from the saved
  status.
- `watch` says that edits are not picked up automatically and why: the watcher
  did not start, or the file system reports no changes. It then asks for
  `rag_index_workspace` after editing. It stays absent when `watch_enabled` or
  `auto_index` is off, although edits are not picked up then either.
- `warning` says that the last run did less than it was asked. Either git
  refused the repository, so `.gitignore` was not applied, or some files were
  locked by another process.

When the state is `failed` or `interrupted` and the tool has no message of its
own, the message reports the failed run and suggests `rag_index_workspace`.

### The `grep` lines

The index has no symbol for a struct field, a local variable or a file that is
not indexed yet. To cover those names, `rag_search` (with an identifier as the
query), `rag_find_usages` and `rag_call_hierarchy` start a plain text search
next to every index lookup.

The lines are used only when the index has no answer:

- in `rag_search`, when no symbol has the name;
- in `rag_find_usages`, when no symbol has the name or the symbol has no usages;
- in `rag_call_hierarchy`, when no symbol has the name.

`data` then gains `grep`, a list of lines `path:line text`,
and `grep_truncated`. The message says how many lines were found and that they
are not from the index. If the search read everything and found nothing, the
message lists the languages it covered, so the agent knows to grep other files.
If it was cut short before finding anything, `grep` is an empty list and the
message says that the name may still exist.

How the text is matched:

- The word is the last segment of the name: `Foo` for `pkg.Foo`. If that
  segment does not start with a letter, `_` or `$`, the whole name is used, so
  `model-v3.1` is not a search for `1`.
- It must match as a whole word, with the same case.
- Latin diacritics are ignored on both sides. `cafe` finds `café` and the
  reverse.

The search reads the files the index would read, chosen by the
[skip rules](../index/README.md#walk-and-skip-rules). In `rag_search` it stays under
`path_prefix`, but it ignores `language` and `kinds`. A `path_prefix` that the
index itself skips, such as a hidden directory, gives no lines. The search stops
after 20 lines, after 5000 files or when the request is cancelled. It has no
time limit, so a slow disk only makes it slower. Expect that on
`\\wsl.localhost` and `/mnt/c`, where opening each file is expensive.

## Workspace root resolution

```mermaid
flowchart TD
    A[workspace_root argument] -->|non-empty| V[engine.Workspace validates]
    A -->|empty, client declared roots| R[ask the client: roots/list]
    A -->|empty, no roots capability| S
    R -->|exactly one file:// root| V
    R -->|error, zero or several roots| S
    S{projects this session asked about}
    S -->|one| V
    S -->|none or several| E1[tool error: workspace_root is missing]
    R -->|not file://| E2[tool error: client root is not a file:// URI]
    R -->|file://host/..., not Windows| E4[tool error: client root is on another host]
    V -->|ok| W[Workspace: real path, collection]
    V -->|rejected| E3[tool error with the reason]
```

An empty `workspace_root` falls back to the client's own roots, but only when
the client lists exactly one. The client is not asked unless it declared the
`roots` capability: one that did not declare it may never reply, and the call
would hang.

Without a client root the call is about the project of the session's earlier
calls, when there is only one. The message of the answer then starts with the root
that was used and asks the model to check it. With several projects the error
lists them. `rag_index_workspace` never takes a root this way, and neither does the
HTTP mode, where every request is a session of its own.

The tool list says that `workspace_root` is required, because models leave out what
is optional. The server still takes a call without it (`rootMiddleware`).

A `file://` URI with a host other than `localhost` is a UNC path on Windows
(`file://wsl.localhost/Ubuntu/x` is `\\wsl.localhost\Ubuntu\x`). On other
systems it names another machine and is refused.

The engine then validates the root. It refuses system directories, the home
directory and other unsuitable places. It also refuses a new root that does not
look like the top of one project, and names candidates so the model can ask the
user. The rules are in [Workspaces and root
validation](../engine/README.md#workspaces-and-root-validation).

Resolving a root has a side effect. The first call registers it in `roots.json`
and may start its file watcher. This is true for every tool that takes a root,
including `rag_read_file_context`.

What a handler does next depends on what it needs:

- `rag_search` calls `open`, which also checks the embedder and the store. A
  model being downloaded gives `dependency_down` at once, with advice to retry
  in a few minutes. If the model only has to be loaded, the call waits for it.
- Usages, hierarchy and exports call `openLookup`. They embed nothing, so they
  answer while the embedder is missing, loading or down.
- `rag_read_file_context` and `rag_index_workspace` only resolve the root.

With `auto_index` on, a query that finds no index also queues the first run.
The next answers then report `indexing`.

For paths inside the workspace, `insideRoot` accepts absolute paths, paths
relative to the root, and Godot's `res://`. It follows symlinks and NTFS
junctions and refuses whatever ends up outside the root. On Windows the
comparison ignores case, and the result takes the root's spelling. Junctions are
resolved only because `go.mod` sets `godebug winsymlink=0`; do not remove that
line.

The index can still hold a file that is gone from disk, because the watcher was
off or has not caught up. `live` drops such hits and queues the files for removal
from the index.

## The tools

The input tables leave out `workspace_root`. JSON field names match the `json`
tags of the input and output structs.

### `rag_search`

Finds code by name or by meaning.

| Input | Type | Description |
|---|---|---|
| `query` | string, required | an identifier, a qualified name or a description |
| `limit` | int | default 10, at most 100 |
| `file_path` | string | the file being edited; results near it rank higher |
| `language` | string | one language, named as in `rag_server_info`; TypeScript and Vue are `javascript` |
| `path_prefix` | string | only files under this directory; a file is an error |
| `kinds` | []string | `function`, `method`, `class`, `interface`, `type`, `variable`, `constant`, `route`, `hook`, `template`, `scene`, `chunk` |
| `full` | bool | always include the content |

First comes the lookup by name. It runs when the query looks like an identifier:
no spaces, at least one letter, and only letters, digits and `_ . : / \ $ -`. A
symbol matches when its qualified name equals the query or ends with it, or when
its own name is the query. The last test is needed for JavaScript default
exports, which are qualified `<module>.default`. These hits get score 1 and
`match: "exact"`.

The members of a default-exported class are qualified `<module>.default.<member>`.
They and the class are also looked up under the class's own name: `Store.delete`
finds `app/base.default.delete`. All tools that take a symbol do this.

If a qualified name matches nothing, the caller probably guessed the owner
wrong. The last segment is then looked up alone, and its hits get
`match: "name"`. For `Base.Data` that finds every symbol called `Data`.

Then comes the search by meaning. The query is embedded and the `2 × limit`
nearest symbols are fetched. Those with a score of at least 0.55 are added as
`match: "semantic"`. When the name is unknown to the index but the text search
found lines, at most 3 hits are returned, because the lines are the real answer.

A description, any query that does not look like an identifier, is searched in
two ways: by meaning, as above, and by its words in the name, path, signature,
documentation and content of the symbols (BM25, see
[store](../store/README.md)). Each search gives at least 50 hits. `fuse` joins
the two lists by the place a hit has in each: the first of both lists gets score
1, a hit of one list at most 0.5. A hit only the words found has `match:
"text"`. On 304 queries that coding agents had written, with known answers, a
right symbol was among the first 10 for 63% of them, and for 54% by meaning
alone (2026-12-26).

A query written as code, with brackets, quotes, `->`, `::`, `=`, `;` or `.*`, first
gets the symbols whose content holds that text, with `match: "code"` and the
shortest first. Spaces do not count, so a chain of calls over several lines is
found. With `.*` the parts must stand on one line in their order. A class that
holds the text only through one of its methods is left out, and the message says
how many symbols hold it. Only whole words are looked up: `.*Shutdown.*sig` does
not find `signal`. A right symbol came first for 48% of the 62 such queries, and
for 35% without this step.

Ranking uses `file_path` when it is given. A hit in the same directory gets its
score multiplied by 1.15, and one in the same top-level directory by 1.05. A hit
in a test file is multiplied by 0.9, unless `file_path` is a test too. Scores
can therefore exceed 1. With or without `file_path`, hits by name always come
before the others, whatever their score, and so do `code` hits.

Last, the answer is trimmed. With more than 4 results the content is left out,
unless `full` is set. Two caps apply in every case, also with `full`: 200 lines
of at most 2,000 bytes per result, and 40,000 bytes of content per answer.
Clients refuse a larger answer as a whole. The message says how many results
lost their content.

When nothing has the name, the message says so, so that semantic neighbours are
not mistaken for it. It also separates a name excluded by the filters from one
that may sit in a file not indexed yet.

Without an index, the tool parses up to 200 files under the root or
`path_prefix` and scores their symbols by name. An exact name scores 1.0, a
qualified suffix 0.9 and a substring 0.7. Otherwise the score is 0.6 times the
share of query words found in the name; words under 3 bytes do not count. These
hits have `match: "fallback"`, and the status is `not_indexed` or `indexing`.
The same happens when the index was built with another embedding model, and while
a run fills an index that is still empty.

`data` is `{results: [...]}` with one line per result, the best first:

```
engine/watch.go:40-71 method Engine.watch: func (e *Engine) watch(w *Workspace) error [exact]
```

That is the file with the first and the last line, the kind, the name with its class and the
signature. When the answer carries the content, it stands under the line, and the
signature is left out if the content holds it. In brackets is the `match` when it is
`exact`, `name`, `code` or `fallback`; a result found by meaning or by words has none.
Until v2.1.1 a result was an object. On the searches of one model over nine projects the median
answer went from 6,087 to 2,774 characters (2026-12-26).

```json
{"name": "rag_search", "arguments": {
  "workspace_root": "/home/me/project",
  "query": "where are JWT tokens validated",
  "file_path": "internal/auth/handler.go",
  "kinds": ["function", "method"]
}}
```

### `rag_find_usages`

Lists the indexed references to a symbol, grouped by file, with the source line
of each.

| Input | Type | Description |
|---|---|---|
| `symbol` | string, required | a name, a qualified name (`User.find`, `App\Models\User::find`), or the `id` of a candidate from an `ambiguous` answer |
| `file_path` | string | the file that defines the symbol, when several share the name |
| `limit` | int | maximum number of referencing symbols, default 100 |

```json
{"name": "rag_find_usages", "arguments": {
  "workspace_root": "/home/me/project",
  "symbol": "Engine.Workspace"
}}
```

`data` has these fields:

| Field | Content |
|---|---|
| `symbol` | the symbol the query resolved to: name, qualified name, kind, path from the workspace root, lines |
| `files` | `[{file_path, usages}]`, test files last; `usages` holds one line per usage, see [below](#one-line-per-usage) |
| `unresolved` | `[{file_path, calls}]`: calls of that name that could not be tied to one symbol, so they are not in `files`. Up to 100, one line each; those in tests only within the first 20 |
| `text_only` | source lines that may use the symbol and are not known to the index, see [Text check](#text-check) |

The counts are in the message: how many usages there are, how many are confirmed or
matched by name only, how many calls are open, and whether something was cut.

#### One line per usage

A usage is `line caller: source line`, with its marks in square brackets at the end:

```json
{"file_path": "app/Console/Commands/Cron.php",
 "usages": ["171 Cron.autoBudgetCronJob: $autoBudget->fire(); [on AutoBudgetCronjob]"]}
```

Paths are relative to the workspace root, with `/` on Windows too. The caller is written with its class, without
its module, because the file already tells that. The marks are:

| Mark | Meaning |
|---|---|
| `extends`, `implements`, `uses_type`, `imports`, `overrides` | the kind of the usage; no mark means a call |
| `by name` | linked by the name only, a guess to check |
| `via X` | a call through the interface or base class X |
| `on X` | a call on X, a class that overrides the method |
| `a X` | the receiver is an X: a subclass that inherits the method, or a base class whose object may be of the asked class |
| `likely` | in `unresolved` only: the receiver is named like the class |

Until v2.1.1 every usage was an object with up to ten fields. The lines take about
half the space: over the questions one model asked about nine projects, the
mean answer went from 5,576 to 3,149 characters (2026-12-26).

#### Which symbol is meant

`resolveSymbol` serves this tool and `rag_call_hierarchy`. It looks up at most
50 symbols by qualified name and, for a plain name, 50 more by name. Then it
narrows them down in this order:

1. `file_path` is a hard filter. If the name exists only in other files, the
   answer says so and never returns a symbol from elsewhere.
2. A class wins over a Godot scene node with the same qualified name.
3. Code wins over documentation. A README heading `### CleanupTask` does not hide
   the type.
4. Twins are merged into one symbol.
5. A method wins over a property with the same qualified name in the same file,
   because reads of a property are not tracked.
6. A symbol whose qualified name equals the query wins over those that only end
   with it, if there is exactly one.
7. A symbol whose qualified name ends with the query wins over the members of
   default-exported classes, if there is exactly one. The message then names the
   default-exported one, which `file_path` selects.

If several remain, the status is `ambiguous`. Each entry of `data.candidates` has
`id`, `qualified_name`, `name?`, `kind`, `file_path` and `start_line`. The caller can pass
an `id` as `symbol`. That is the only way to choose between symbols that share a
qualified name and a file, such as the routes of one path.

A name `Class.method` that no symbol has may be a method the class inherits, in
Python, JavaScript and PHP. If a class of the project above it declares the method,
the answer is about that one, and the message says so. If the method can only come
from a library, as `Order.save` of a Django model does, the calls are found by the
type of the receiver (see [Receiver types](#receiver-types)), and the message says
that the class does not declare it. In saleor, 7 of the 10 known callers of
`TransactionItem.save` are found this way and 2 more are marked likely; before,
the answer was that no such symbol exists (2026-12-26).

Twins are symbols that share a qualified name and a file: overload
signatures with their implementation, a getter and its setter, a merged
declaration. `mergeTwins` keeps the widest one, which is normally the
implementation, and gives it the relations of all. The index picks call targets
by the same rule. Doc chunks and routes are never twins, nor are a function and
something of another kind. All tools that read the index merge twins.

#### What counts as a usage

A symbol is a usage when one of its relations points to the target's id or names
its qualified name. A qualified name counts only from the target's own language
or from `html` and `docs` files, because a Python `utils.parse` and a JavaScript
`utils.parse` are different things.

`by name` marks a guess. The index found one symbol with that name but had
no import, qualified name or known type to confirm it. `x.Close()` on an unknown
`x` is the typical case. Another is `User::save()` when `User` has no such method
and one other class does. Check these before relying on them.

Calls of a method that were linked this way are checked first as in [Receiver
types](#receiver-types). A call on the method's own type counts as confirmed,
and one on another type is left out, with their number in the message: `ids.push(x)`
on a list is not the `push` of the project's only class that has one. It stays
`by name` when the type is unknown, or comes from a library and may be an interface
that the class implements. In Go a pointer to a library type is no interface, so
that call is left out.

Some symbols get special treatment:

- Reads of constants and variables are not tracked, and the message says so
  when there are no usages. If the constant is an object whose members are
  called, the message names up to 10 of them, so the object is not taken for
  dead code.
- Go functions used as values, such as `mux.HandleFunc(p, s.handler)`, are
  usages of kind `call` when the index linked them exactly.
- Named Laravel routes list the code that calls `route('users.index')` or an
  equivalent, with kind `imports`.
- The name of a Vue component belongs to the `template` symbol, but
  importers point to the file's `default` symbol, so the tool answers for that
  one. Tags in `.vue` files with no import, as with Nuxt auto-imports, are
  added and marked `by name`.
- An `onclick="f()"` whose name several JavaScript browser globals share is
  counted as open for each and listed in `unresolved`.

#### Receiver types

A parser sees one file, so the index leaves `x.Close()` open when `x` gets its
type elsewhere and several types have a `Close`. For Go, Python, JavaScript,
TypeScript and PHP the tool works that type out when it is asked, from the text of
the caller and the declarations in the index. It stores nothing.

The type can come from:

- a declared type of a parameter, a variable, a field or a constructor parameter,
  also through several fields: `this.app.cursor.set()`
- PHP comments: `@param`, `@var`, `@return`, `@property`
- a constructor or a literal: `new T()`, `T(...)` in Python, `T{}`, `new(T)`
- the declared result of the called function, by position in Go, or what all its
  `return` statements agree on
- the element of a typed list, map, channel or `iter.Seq` in a loop or a
  comprehension
- `self`, `this`, `super()`, `parent`, `with ... as x`
- a few framework calls: `app(T::class)` and `T::query()->first()` in Laravel,
  `T.objects.get()` in Django

Each call then has one of three outcomes:

- The type is the owner of the symbol, or one that inherits the method: the call is
  a usage without a mark, and the message counts it as confirmed. A call
  through an interface also has `via` and is counted there instead, because the
  object may be another implementation.
- The type is another one: the call is left out and not counted.
- The type is not known, or is only a base class: the call is listed in
  `unresolved`. Check these. Calls on a variable or field named like the class come
  first with the mark `likely`: `order.save()` for `Order.save`, unless another class
  called `Order` has a `save` too. Then come files that name the owner, then files
  that name its package, tests last. Of 842 calls with such a name and a known type
  in 8 projects, 93% were on that class (2026-12-26).

Types are compared by module and name, so two classes called `Order` stay apart. The
type stays unknown in these cases:

- A union, or a variable or field that gets values of different types anywhere in
  its scope, also from a nested function (`nonlocal`, `use (&$x)`). A PHP
  `/** @var T $x */` counts for the statement right below it, and for the whole
  function when nothing there assigns `$x`.
- A name that two imports bind to different classes, such as both branches of
  `try: ... except ImportError: ...`.
- After a test for another type: `isinstance`, `type(x) is T`, `match`, `instanceof`,
  `x.constructor === T`, `is_a`, a TypeScript `x is T` function, also inside
  `filter()`.
- A base class of the owner, a Python `Protocol` or a TypeScript interface.
- In Go, a field or a method that the files for different systems (`_linux.go`,
  `_windows.go`, build tags) declare with different types, and a struct field that
  hides a method of the same name from an embedded type.
- A library interface that the owner may satisfy, such as `io.Closer`. A Go
  interface with one method counts only in the package of the owner, because
  many types satisfy it by chance.

Limits:

- It is not a type checker. A package that the index does not resolve, such as one
  found only through a `{a,b}` pattern of a JavaScript workspace, counts as a
  library, and a type from it is another type unless it has the owner's name.
- A generic class is read without its type arguments, except for the lists and
  maps of the language and its frameworks.
- At most 3000 open relations of a name are looked at, chosen from the first 12000
  with those in tests last, and 24 declarations are followed for one call. A name as
  common as `save` in saleor, with about 6300 calls, takes 1.4 to 2.4 seconds on two
  cores.
- The callers are parsed again for every question. 31 questions about 13 projects
  took 0.1 seconds in the middle and 1.5 at most, on two cores of an i9-14900K
  (2026-12-25). The slowest one reads a file of 362 KB. `rag_call_hierarchy` does it
  for every node it expands: 0.2 seconds in the middle and 1.1 at most, at depth 4.
  On the slow cores of the same processor the slowest took 2.5 seconds. The memory
  of the server grew to 190 MB meanwhile. A question with no open relations costs
  nothing more.
- A Go interface from a library that is not in the list of common ones (`loose` in
  `receivers.go`) counts as another type, even when the owner satisfies it.

#### Usages through an interface

A call on a variable typed with an interface points to the interface's method,
not to an implementation. For PHP and Go methods the tool adds those calls.
The mark `via X` names the interface. The object at run time may be a
different implementation. A query for the interface's own method lists the same
calls without `via`. A call that the index linked by name alone (`by name`) is
listed only for the implementation, because such a call never links to a Go
interface's method.

*PHP* follows the declared `implements` and `extends`, including parent classes
and interfaces that extend others. A trait method or an inherited method also
counts for every class that has it unchanged.

*Go* has no `implements` clause, so the method sets are compared at query time.
A type satisfies an interface when it has every method of the interface and of
the workspace interfaces embedded in it, declared or promoted from an embedded
type. `goShape` compares signatures without parameter names and package
qualifiers. Methods of generic types and interfaces are compared by name only,
and an unexported method counts only in its own package. A type also counts when
it has a method only on its pointer.

The same comparison lets `rag_find_usages` on a Go interface list the types that
implement it, as usages of kind `implements`. The message says they were
worked out rather than declared, and names the embedded interfaces it could not
check.

The comparison is not the Go type checker, and it can be wrong in these cases:

- Methods of an embedded interface from outside the workspace, such as
  `io.Closer`, are not required. The one method of `error` is.
- `a.Task` and `b.Task` count as the same type.
- If an interface `Store` embeds `Finder`, a call to `Find` on a `Store` is
  listed for every type that satisfies `Finder`, even one that is not a `Store`.
- A method that two embedded types provide at the same depth counts, although Go
  calls it ambiguous.
- Only the first 1000 methods of a name are read, and a method is checked against
  at most 50 interfaces.

#### Usages through a base class

`this.render()` in a base class is linked to the base's own `render`, but at run
time it calls the `render` of a subclass. For JavaScript, TypeScript, PHP and
Python methods the tool adds the callers of every method of the same name that
the asked one overrides, in any class above its own. `via` holds the qualified
name of that class.

Left out, because they never reach the asked method:

- `super.render()` and `parent::render()`
- a call on another subclass, which inherits or overrides the method by itself
- a call that names the class, `Base.save(self)` in Python, `Base::save()` or
  `self::save()` in PHP, `Base.make()` in JavaScript
- private methods and constructors

A call linked by name alone is left out too. A call on a parameter, variable or
property typed with a class above the asked one counts, with `via`: `f.find()` for
`f: Finder` may run `PgFinder.find`. So does a hook, a method that neither the base class
nor any class above it declares, as in `this.beforeSend?.()`: the call can only run a
subclass's method. When a class above comes from a library, which may declare the
method, the call stays in `unresolved`. A class between the two that overrides the calling method is
not noticed, so its base's call is still listed. GDScript is not covered.

#### Methods that override the asked one

A method of a base class or an interface changes together with the methods that
override or implement it. For Go interfaces, JavaScript, TypeScript, PHP and Python
the answer therefore also lists:

- those methods, as usages of kind `overrides`, at most 50
- the calls on their classes, with the class in `on`. Such a call runs the override
  and not the asked method, so the message counts it apart.

In Go only the methods of types that satisfy the interface count. For an interface
with a single method they must be in its own package, because many types satisfy it
by chance. `rag_call_hierarchy` does not follow overrides downwards.

#### Text check

An agent that gets a list of usages often searches the name again, to see whether the
list is complete. For a function or a method the tool does this itself. It
searches the name as a whole word in the source files of the symbol's language and says
in the message where the lines went:

```
text check: "fire" is on 9 lines of the php files: 5 in this list, 3 declarations,
imports, comments or other text, 1 not known to the index, in data.text_only
```

The other groups are the calls in `data.unresolved` and the usages of other symbols of
that name, with up to 6 of those symbols: `3 of other symbols of that name
(DrawShapeTrail.endPath, LaserTrails.endPath)`. When no line is left over, the message ends with `a grep finds nothing more`.

`text_only` holds the first 10 lines that are left, code before tests and calls before
other lines. Typical ones are calls in a callback at the top level of a module, a mock such as
`@patch("shop.tasks.run")` and a method passed as a value. They may belong to another
symbol of that name.

Each line names the function, member or constant it is in, also one that is no symbol of
the index: `src/collab.ts:984 Collab.queue: this.portal.cast(` for a call inside
`queue = throttle(() => {...})`. A line at the top level of a file has no name, nor has one
in a file over 256 KiB.

A line counts as other text when the name stands only in a comment, a docstring, prose
in a string or an assignment, or, for a method, has no object in front. This is decided
from the text and not by a parser, so it can be wrong for unusual code. A name built at run
time is found by neither search.

There is no check when the list is empty (the message then gives the [text
search](#the-grep-lines) instead), when it was cut by `limit`, or when the name is on more than
2000 lines.

#### Limits

`limit` counts distinct referencing symbols. It is filled with implementing types
first, then direct callers, Vue tags, callers through an interface, overriding
methods with the calls on their classes, and type-checked callers. Callers in
deleted files do not count. Within a group the store returns symbols by id, a
hash, so a cut answer is an arbitrary sample and not the most relevant callers.

`limit` has no fixed maximum, but each lookup of callers returns at most 999
symbols, because one store scroll holds 1000. When raising `limit` cannot help,
the message says to grep instead. Source lines are cut at 200 bytes.

### `rag_call_hierarchy`

Shows what calls a function and what it calls, directly or through others.
`rag_find_usages` lists only the direct callers, with their lines, and its message
names this tool for the rest.

| Input | Type | Description |
|---|---|---|
| `symbol` | string, required | as in `rag_find_usages` |
| `direction` | string | `incoming` (callers, default), `outgoing` (callees) or `both` |
| `depth` | int | levels to expand, default 2, at most 4 |
| `file_path` | string | as in `rag_find_usages` |

The symbol is resolved [as above](#which-symbol-is-meant), with the same `ok`
and `ambiguous` answers.

Incoming uses the reference lookup of `rag_find_usages` at every level, with
`via`, `by name`, the receiver types and the Vue rules. A depth above 4 is cut, and the
message says so when there are symbols it did not follow. At a smaller depth it gives the
number of symbols on the last level, whose callers were not looked up. When calls of the root's name stay
open, the message gives their number. It takes every kind of reference, so a
subclass or an importer can appear next to real callers. The implementers of a Go
interface are not included. Each node lists at most 50 callers.

Outgoing follows only `call` relations that the index resolved, without the
name-only ones whose receiver has another type. A call to a
qualified name that several symbols share, such as build-tagged variants, lists
all of them.

The answer is filled level by level and stops at 100 nodes per direction,
counting the root. The direct callers always come first. Below them the code of
every level is followed before anything in a test file (`isTestFile` in
`tools.go`), so a function with many tests does not push the rest of the chain
out. A symbol that was already expanded is listed again but not followed, which is
how cycles end.

`data` is `{symbol, direction, depth, incoming?, outgoing?, open_ends?}`. `incoming` is a list
of groups, `{callers_of, file_path, callers}`, and `outgoing` is one of
`{callees_of, file_path, callees}`; `file_path` is the file of the symbol the group
belongs to. The first group belongs to the asked symbol. A symbol called from code
and from tests can have two groups. The list is flat because a client may cut a
long answer, and in a nested tree one busy branch would hide the others.

Each caller or callee is one line, `path:line Class.name`, with the marks `by name`
and `via X` of [`rag_find_usages`](#one-line-per-usage), and its kind when it is no
function or method. The line is where the symbol starts. Paths are relative to the
workspace root, and every tool accepts them. `incoming_truncated` or
`outgoing_truncated` is `true` when a limit was reached, and the message says which
one.

`open_ends` names the symbols where a chain of callers stops although it may go on: no
caller is confirmed, but there are calls of that name on an object of a class above or
on a variable named like the class. Up to 20 symbols, each with its first 3 such calls:

```json
["packages/history/src/history.ts:140 History.undo: 1 likely calls; packages/excalidraw/actions/actionHistory.tsx:79 createUndoAction: history.undo( [likely]"]
```

```json
{"name": "rag_call_hierarchy", "arguments": {
  "workspace_root": "/home/me/project",
  "symbol": "index.Run",
  "direction": "both",
  "depth": 3
}}
```

### `rag_list_package_exports`

Lists the exported symbols of a package or module, grouped by kind.

| Input | Type | Description |
|---|---|---|
| `package` | string, required | a module path, a short package name, or a directory or source file of the workspace |
| `kinds` | []string | as in `rag_search` |

`moduleSymbols` tries these readings of `package` and stops at the first that
finds symbols:

1. The full module path (`github.com/x/y/pkg`, `App\Models`, `app.models`).
2. A short name without `/`, `\` or `.`. The candidates are the symbols, indexed
   directories and indexed files with that name. Modules that end in the name
   match, and so do the files directly in a directory of that name. Directory
   names are compared ignoring case. The workspace root does not count as such a
   directory. At most 50 candidates are read, then the modules they belong to.
3. A directory of the workspace. Only files directly in it count, because in
   JavaScript, Vue and GDScript every file is a module of its own.
4. A source file, also without its extension: `src/index` for `src/index.ts`.

A Go interface is one row, with the signatures of its methods in `methods`. As
rows of their own they would use up the limit of a large package. They become
`method` rows when `kinds` asks for methods without interfaces.

`data` is `{package, modules, exports, truncated}`. `exports` maps a kind to
`[{name, qualified_name, signature?, file_path, start_line, methods?}]`. At most
300 symbols are listed, twins counting once. Which ones are kept depends on the
symbol id, a hash, and not on the name. `truncated` is also `true` when a store
scroll was full. Use `kinds` to narrow a large package.

When nothing is listed, the message gives the reason, since each calls for a
different next step:

- no module or directory matches;
- all symbols are unexported, or none is of the kinds asked for;
- the file or directory exports nothing itself, as with a barrel file that only
  re-exports;
- the files are left out of the index by `.gitignore`, `exclude_patterns` or the
  skip rules;
- the directory cannot be read.

```json
{"name": "rag_list_package_exports", "arguments": {
  "workspace_root": "/home/me/project",
  "package": "store",
  "kinds": ["function", "type"]
}}
```

### `rag_read_file_context`

Reads a file of the workspace and parses it on the spot. It needs neither the
index nor the embedder.

| Input | Type | Description |
|---|---|---|
| `file_path` | string, required | absolute, relative to the root or `res://` |
| `symbol` | string | return only this symbol, by name or qualified name |
| `start_line` | int | first line, counted from 1 |
| `end_line` | int | last line, default `start_line + 119` |

| Arguments | `data`, besides `file_path` and `total_lines` |
|---|---|
| a line range | `start_line`, `end_line`, `lines` |
| `symbol` | `symbols`: every match in the file, with content, doc, relations, metadata and `name` as in `rag_search` |
| neither | `outline`, `more_symbols` when the outline is too large, plus the first 120 lines as in a range |

`symbol` takes precedence over the line numbers. A relation is written as
`<kind> <target>`, for example `call store.Open`, and each appears once.
`language` is added in the last two modes when the parser found symbols. Lines
are cut at 2000 bytes and signatures at 200 bytes.

Clients refuse an answer that is too large, so the content of the symbols stops at
40,000 bytes together, and its last line says from which `start_line` to go on.
The outline keeps to the same size. In a file with some 200 symbols or more only the
first ones are whole in `outline`. The others are in `more_symbols` as `<start_line>
<name>`, without the package or module that all of them share. Each name works as the
`symbol` input. With more than about 1000 symbols the names do not fit either, and the
message says from which line on they are left out.

These are tool errors:

- a path outside the root, or something that is not a regular file;
- a file that looks like a secret (keys, tokens, credentials);
- a file over 8 MiB, unless a line range is given. The file is then streamed;
- a range that is negative, reversed or past the end of the file;
- a `symbol` that is not in the file, or a file that is not parsed.

A file the index skips, for example because it is minified, over 1 MiB or a
document over 256 KiB, is not parsed here either, because parsing a large bundle
takes too much time and memory. Without `symbol` the answer has the first 120 lines and a message with
the reason. A file of a type RagCode has no parser for returns the same, with an
empty `outline`. A binary file, one with a NUL byte in its first
8 KiB, never returns lines.

```json
{"name": "rag_read_file_context", "arguments": {
  "workspace_root": "/home/me/project",
  "file_path": "engine/workspace.go",
  "symbol": "Workspace.Ready"
}}
```

### `rag_index_workspace`

Queues an index run and returns `indexing` at once.

| Input | Type | Description |
|---|---|---|
| `mode` | string | `incremental` (default) indexes only what changed, `recreate` drops the index and embeds everything again; a complete index is kept without `force` |
| `force` | bool | with `recreate`: drop a complete index too; only when the user asked for a rebuild from scratch |
| `confirm` | bool | accept a root the engine is unsure about; only after the user chose exactly this directory |

In the [engine's queue](../engine/README.md#job-queue) an `incremental` request is
a full run.

`recreate` on a complete index runs as `incremental`, and the message says so: a model
called it unasked and lost an index that takes hours to build on a large project
(2026-12-26). An index is complete when its last run got through, also while an update
of it is running. With `force` it is dropped anyway. An index whose first run is still
going, failed or was interrupted is dropped without `force`.

The tool does not wait for the embedder, which on first use has to download its
runtime and model. If the embedder cannot start, the queued run fails, and the
error shows up in the `index` block of later answers.

With `auto_create_ide_rules` on, the tool first writes the
[IDE rules files](../engine/README.md#ide-rules-files). A failure there is
mentioned in the message and does not stop the run.

`data` is `{root, collection, mode, full_reindex?}`. `full_reindex` explains why
an incremental run will still go over every file: the index has another `Format`,
or `embed_max_tokens` changed. `rag_server_info` shows the progress.

```json
{"name": "rag_index_workspace", "arguments": {
  "workspace_root": "/home/me/project",
  "mode": "incremental"
}}
```

### `rag_server_info`

Describes the server. It has no input and no `index` block, and it never waits.

| Key in `data` | Content |
|---|---|
| `version`, `pid`, `uptime` | this server process |
| `embedder` | `{model, runtime, state, error?, idle_stop?}` |
| `update` | `{current, latest, available}` |
| `languages` | the languages with a registered parser |
| `roots` | `[{root, state, last_run_files, total?, ended_at?, warning?}]` for every root in `roots.json` |

The values of `embedder.state` and the meaning of `error` are in
[embed](../embed/README.md#llama). `idle_stop` is how long the loaded model stays
in memory after the last call, or `never`. After an index run that read long
texts it is [2 minutes at most](../embed/README.md#idle-stop), whatever the
answer shows.

`roots` normally shows the saved status of each root. A root that this server is
indexing or has queued shows live numbers instead. `missing` means that the
directory no longer exists. `interrupted` means that a run started, never ended
and is no longer running.

`update.latest` comes from the cached release check. If the cache is old, this
answer still uses it and a background request refreshes it for the next one. So
the first answer after a day can show the previous tag. `latest` is `unknown`
when no check has finished yet or the last one failed. The rules are in
[internal/update](../internal/update/README.md#key-types-and-functions).

```json
{"name": "rag_server_info", "arguments": {}}
```

## Terminal commands

`Command` answers `ragcode show`, `uses`, `callers` and `find`
([usage](../cmd/rag-code-mcp/README.md#terminal-commands)) in plain text. It takes
several names, because an agent in a terminal asks several things at once. `uses`,
`callers` and `find` call the handlers of `rag_find_usages`, `rag_call_hierarchy` and
`rag_search`, and `plain` turns their JSON into lines.

`show` works on each argument in this order:

- A file of the project gives its outline, or the lines asked for. Secret files are
  refused.
- A name gives up to 3 symbols with their code and up to 12 users each. Symbols in
  test files come last, and the rest of that name are only listed.
- A method the class inherits from another class of the project gives that method. One
  that can only come from a library has no code to show, so the answer is that of
  `uses`, which says so.
- Any other name gives the answer of `uses`, with the lines where the text appears.

The code is read from the file as it is now. The file is parsed again, because lines
may have moved since the index run. A function is cut at 250 lines, and a class over
120 lines is shown as its first lines and a list of its members.

An answer ends at about 28,000 characters, since a terminal tool keeps about 30,000.
The names that did not fit are listed at the end.

## Known limitations

- The members of a TypeScript interface are not symbols: `ragcode show Trail.endPath`
  finds only the lines with that text.
- `rag_list_package_exports` does not accept the workspace root as a directory.
  Files directly in the root are reached through their module path or one by one.
- In a module with 1000 symbols or more, a Go interface row can lack some of its
  `methods`, because one read of the store returns at most 1000 symbols. The answer
  then has `truncated: true`.
- A nested directory is found by its short name only through indexed files. One
  that is unreadable, or whose files hold no symbols, gives "no match". Its path
  gives the precise reason.
- A Vue component whose `.vue` file has no script does not get its tags listed as
  usages, because that file has no `default` symbol.
- The hint about a failed or interrupted run is left out when a tool has its own
  message, which `rag_find_usages` and `rag_list_package_exports` always do.
  `index.state` still shows it.
- `rag_server_info` shows a root that the engine now refuses with its saved state
  or `not_indexed`, without the reason. A `missing` root always has
  `last_run_files: 0`.
- `rag_read_file_context` reads any file of the workspace except secrets. That
  includes RagCode's own data when `RAGCODE_HOME` is a visible directory inside
  the root.

## Adding a tool

1. Define an input struct with `json` and `jsonschema` tags. Include
   `WorkspaceRoot`. The `jsonschema` text is what the model reads.
2. Write the handler as a method of `tools` and add it in `register`.
3. Check the input first. Return `fail(...)` with one sentence the model can act
   on.
4. Get the workspace. Use `open` if the tool embeds a query, `openLookup` if it
   only reads the index, and `resolveRoot` if it needs neither.
5. Map store errors with `storeErr` after `open` and with `lookupErr` after
   `openLookup`. The second never blames the embedder.
6. Pass every hit through `live` and every path from the client through
   `insideRoot`.
7. Answer with `reply`. Use `answer` with `partial` set to false if the result
   does not depend on the index.

## Testing

```bash
CGO_ENABLED=0 go test ./tools/
```

The tests need no model and no network. `newEnv` in `tools_test.go` connects an
MCP client and server in memory, over a real engine with `store.NewMemory()` and
`embed.Fake`. Most tests index `.fk` files, a tiny language with its own fake
analyzer; the Go, Python, PHP, JavaScript and Vue tests use the real ones. In
`receivers_test.go` a comment at the end of each call line says what the answer
has to make of it. `TestMain`
points `RAGCODE_HOME` at a temporary directory, so no test writes to your
`~/.ragcode`.

## See also

- [engine](../engine/README.md): workspaces, readiness, the index queue
- [store](../store/README.md): `Filter` and `Hit`
- [parser](../parser/README.md): the symbol and relation contract
- [index](../index/README.md): walk, skip rules and index status
- [internal/app](../internal/app/README.md): where `Register` is called
