[RagCode](../README.md) › parser

# Parser

This package defines what a symbol is and turns a source file into a list of
symbols. It holds the types every analyzer returns, the rules for names and
IDs, the registry that picks an analyzer by file extension, and the shared
tree-sitter helpers. The analyzers themselves live in sub-packages.

One rule shapes the rest: identity is decided at parse time, by the analyzer,
because only it sees the file's own imports. The tools compare the qualified
names stored with symbols and relations. They never work them out again.

## Where it sits

```mermaid
graph LR
    APP[internal/app<br/>blank-imports every analyzer] -.registers.-> REG
    WALK[index: walk.go<br/>ForFile filter] --> REG[parser registry]
    ENG[engine: watch.go<br/>ForFile filter] --> REG
    IDX[index: index.go<br/>parser.Analyze per file] --> REG
    REG --> A[language analyzer<br/>golang / python / javascript /<br/>php / gdscript / web / docs]
    A -->|all but golang and docs| TS[ts.go<br/>pooled tree-sitter parsers]
    A --> FIN[Finalize<br/>ID, QualifiedName, lines]
    FIN --> RES[index: resolve<br/>TargetID + Resolution]
    RES --> ST[store<br/>embeddings + metadata]
    TOOLS[tools<br/>search fallback,<br/>read_file_context] --> REG
```

| Caller | What it uses |
|--------|--------------|
| [`internal/app`](../internal/app/README.md) | Blank-imports the analyzer packages. Each registers itself from `init()`, so a binary supports only the languages it imports. |
| [`index`](../index/README.md) | Selects files with `ForFile`, parses them with `Analyze`, and resolves relations across the workspace. Calls `ReleaseParsers` before it embeds a batch and at the end of a run. |
| [`engine`](../engine/README.md) | The watcher ignores a changed file when `ForFile` returns nil. |
| [`store`](../store/README.md) | Stores `Symbol` values and looks them up by qualified-name suffix. |
| [`tools`](../tools/README.md) | Parses files live for `rag_read_file_context` and for a search made before the index is ready. Compares the names in queries. |

Go files are parsed with `go/parser` of the standard library. For the other
languages the package depends on
[`gotreesitter`](https://github.com/odvcencio/gotreesitter), a tree-sitter
runtime in pure Go with bundled grammars, so the build needs no CGO.

## The Analyzer interface

```go
type Analyzer interface {
	Language() string
	Extensions() []string // lower-case, with leading dot, e.g. ".py"
	Analyze(f File) ([]Symbol, error)
}

type File struct {
	Path     string // absolute
	Root     string // workspace root (absolute), used to derive Module
	Source   []byte
	Language string // set by parser.Analyze from the chosen analyzer
	Shared   *sync.Map // read once for many files, see below; may be nil
}
```

An analyzer must be stateless and safe for concurrent use, because the
indexer parses files in parallel. Per-file state belongs in a value created
inside `Analyze`. A cache shared between files must have a key and be safe
for concurrent use. Three exist: Go module lines, Python `__init__.py` import
tables and JavaScript re-exports.

`File.Shared` is for what many files need and one run should read once: the
JavaScript analyzer keeps the packages of a monorepo there. The indexer makes one
per run, so the next run sees an edited project file. With `nil` nothing is
shared between calls.

An analyzer may also implement `ProjectKeyer`. `ProjectKey` gives a value that
changes when a project file changes what the analyzer takes from it, and the
indexer then parses the files below it again. Only `javascript` has one, for the
file that declares a monorepo.

Two helpers matter when an analyzer reads a project file other than the one
it was given:

- Call `InRoot(root, path)` before the read. It resolves symlinks and accepts
  only a regular file inside the root, so a `..` or a link cannot pull an
  outside file into the index.
- Call `Racy(mtime, readAt)` before caching by modification time. It is true
  when the file changed less than 2 seconds before the read. Some file systems
  keep timestamps that coarse, so a second change could go unseen.

## Registry

| Function | Contract |
|----------|----------|
| `Register(a)` | The last registration for a language or an extension wins. |
| `ForFile(path)` | Tries the longest extension first, so `view.blade.php` matches `.blade.php` before `.php`. Ignores case. Returns `nil` when nothing matches. |
| `ForLanguage(lang)` | Returns `nil` for an unknown language. |
| `Languages()` | Sorted names. |
| `Analyze(f)` | Sets `f.Language` and runs the analyzer. A file without one gives `nil, nil`, not an error. |

| Sub-package | `Language()` | Extensions |
|-------------|--------------|------------|
| [`golang`](golang/README.md) | `go` | `.go` |
| [`python`](python/README.md) | `python` | `.py`, `.pyi` |
| [`javascript`](javascript/README.md) | `javascript` | `.js`, `.mjs`, `.cjs`, `.jsx`, `.ts`, `.tsx`, `.vue` |
| [`php`](php/README.md) | `php` | `.php`, `.blade.php` |
| [`gdscript`](gdscript/README.md) | `gdscript` | `.gd`, `.tscn` |
| [`web`](web/README.md) | `html` | `.html`, `.htm`, `.gohtml`, `.tmpl`, `.tpl` |
| [`docs`](docs/README.md) | `docs` | `.md`, `.mdx`, `.markdown`, `.json`, `.yaml`, `.yml`, `.toml`, `.txt`, `.rst` |

TypeScript and Vue files report `javascript`, and Blade views report `php`.
Stylesheets have no analyzer and are not indexed.

## Symbol model

```go
type Symbol struct {
	ID            string            // SymbolID(FilePath, QualifiedName, StartLine)
	QualifiedName string            // Qualify(Module, Owner, Name)
	Name          string
	Kind          Kind
	Module        string            // the language's container of the file
	Owner         string            // enclosing class/struct/interface short name
	Signature     string
	Doc           string
	Content       string            // source text that gets embedded
	FilePath      string            // absolute, as given in File.Path
	StartLine     int               // 1-based
	EndLine       int
	Language      string
	Exported      bool
	Relations     []Relation
	Metadata      map[string]string // flat, small, optional
}
```

### Kinds

| Value | Used for |
|-------|----------|
| `function` | Functions without an owner, and the functions of a GDScript script |
| `method` | Functions of a class, struct, interface or JavaScript object |
| `class` | Class, struct, trait, enum |
| `interface` | Interfaces |
| `type` | Type aliases and other named types |
| `variable` | Variables, properties, GDScript signals |
| `constant` | Constants, enum cases, GDScript enums |
| `route` | Route registrations in Laravel and in Go (Echo, Gin, Chi, `net/http`) |
| `hook` | WordPress `add_action` and `add_filter` |
| `template` | Blade views and sections, Vue `<template>`, HTML documents and elements, Go template `define` and `block` |
| `scene` | Godot scene nodes |
| `chunk` | Pieces of documentation and data files |

### What `Module` means per language

| Language | `Module` |
|----------|----------|
| Go | Import path: the module line of the nearest `go.mod` plus the relative directory |
| Python | Dotted path relative to the root (`pkg.sub.mod`) |
| PHP | Namespace (`App\Http\Controllers`) |
| Blade | Dotted directory below the nearest `views` folder (`admin` for `views/admin/users.blade.php`) |
| JS / TS / Vue | Path relative to the root, without extension (`src/app/main`) |
| GDScript | Godot resource path, without extension (`res://actors/player`) |
| HTML, docs | Path relative to the root, without extension |

`RelModule(root, p)` computes the relative path. For an empty root, or a file
outside the root, it returns the file stem and `false`.

## Relations

```go
type Relation struct {
	Kind                RelationKind
	TargetName          string // short name as written
	TargetQualifiedName string // set by the analyzer, "" when it cannot tell
	TargetID            string // set by the indexer
	Resolution          string // set by the indexer
	Line                int    // 1-based; for a method call, the line of the method name
	Value               bool   // a candidate usage, not a call
}
```

| `RelationKind` | Typical source |
|----------------|----------------|
| `call` | Calls, Go template `{{template}}`, Godot signal connections |
| `implements` | `implements` clauses in PHP and TypeScript |
| `extends` | Base classes, Go embedded types |
| `uses_type` | `new X`, Go composite literals, PHP trait `use`, JSX components, scripts attached to scene nodes |
| `imports` | Blade `@extends` and `@include`, Laravel `view()` and `route()`, HTML scripts and stylesheets, Markdown links |

An analyzer sets `TargetQualifiedName` only from evidence in the file: its
imports, its own declarations, `self` or `this`, or a type the code declares
for a variable. When the receiver is unknown the field stays empty. A wrong
target is worse than none, because the tools would report it as certain. For some
languages `rag_find_usages` looks for the type in other files when it is asked
([receiver types](../tools/README.md#receiver-types)). Each language README lists
what counts as evidence there.

`Value` marks a name that may be a function passed as a value, such as
`s.handler` in `mux.HandleFunc(p, s.handler)`. Only the Go analyzer sets it.
The analyzer cannot see whether another file declares that name as a function
or as a field, so it emits a candidate. The indexer keeps the candidate only
when it links exactly to a function or method, and drops the rest.

The indexer fills `TargetID` and `Resolution`. It looks for the target among the
symbols of the whole workspace. [index](../index/README.md) describes the order
in which it tries the matches.

| `Resolution` | Meaning |
|--------------|---------|
| `exact` | The qualified name led to one symbol. In Python and GDScript a qualified suffix is enough, for `src/` layouts and short `class_name` references. |
| `unique` | A guess with one candidate: only the short name matched, or, in the other languages, a qualified suffix. The tools mark such usages `by_name`. |
| `ambiguous` | Several candidates. `TargetID` stays empty. |

An empty `Resolution` means no match, usually a library outside the workspace.

## Identity

### Qualified names

`Qualify(module, owner, name)` joins the parts that are not empty with dots:
`github.com/acme/app/svc.Server.Start`.

`Module` keeps the separators of its language, so never compare qualified
names as plain strings. `Normalize` maps `::`, `\`, `/` and `->` to `.`,
trims dots at both ends and turns a Go method expression `(*T).M` into `T.M`:

```go
parser.Normalize(`App\Models\User::find`) // "App.Models.User.find"
parser.Normalize("pkg/foo.Bar")           // "pkg.foo.Bar"
parser.Normalize("pkg/app.Load./users")   // "pkg.app.Load./users"
```

The last line is a route. A segment that starts with `/` is a route path, and
everything from there on stays as written. Otherwise the route `/` in
`func Load` would normalize to the function itself, and `/users` to any symbol
named `users`. The relative paths `./x` and `../x` are not routes.

`MatchQualified(qualifiedName, query)` is true when both normalize to the same
string, or when the query is a suffix that starts at a segment:

| Qualified name | Query | Match |
|----------------|-------|-------|
| `App\Models.User.find` | `User::find` | yes |
| `App\Models.User.find` | `find` | yes |
| `App\Models.User.find` | `ser.find` | no |
| `pkg.Load./users` | `/users` | yes |
| `pkg.Load./users` | `users` | no, the cut falls inside the route path |

### Symbol IDs

`SymbolID` hashes the file path, the qualified name and the start line with
SHA-256 and keeps the first 16 bytes, as 32 hex characters. The line keeps
overloads in one file apart. It also means that a symbol gets a new ID when
it moves to another line.

Several symbols can share both name and line, for example in minified code.
`Finalize` then hashes the second as `name#2`, the third as `name#3`, in the
order the analyzer emitted them.

### Finalize

Every analyzer returns its symbols through `Finalize(f, syms)`. It fills
`FilePath`, `Language` and `QualifiedName` when they are empty, corrects line
numbers below 1 and ends before the start, and computes the IDs.

## Tree-sitter helpers (`ts.go`)

`ParseTree(grammar, src)` returns the tree and the `*gotreesitter.Language`
that `Node.Type` needs. Parsers are pooled per grammar, so concurrent calls
never share one.

A tree takes from a hundred to a thousand times the size of its file, so memory
is given back early:

- An analyzer ends with `defer parser.ReleaseTree(tree)`, not `tree.Release()`.
  No node of the tree may be used after that. Strings from `Text` are copies and
  stay valid.
- A file over 32 KiB gets a parser of its own, and the buffers of its tree are
  dropped with it. The pools would otherwise keep them at the size of the
  largest file.
- `ReleaseParsers()` drops the pools and the decoded grammars, 2 to 5 MB each.
  The next parse decodes its grammar again, in about 12 ms (i9-14900K).

`ParseImported` does the same for a module that the analyzer of another file reads,
for example to follow a re-export. The indexer limits the source it parses at once,
but it does not know about these modules, so `ParseImported` parses one at a time.
`MaxSource`, 1 MiB, is the largest file the index takes and the largest module read
this way.

The parse has limits, because error recovery on broken input can be quadratic:

- After 3 seconds it fails with `parse stopped: timeout`, for a source over
  256 KiB after 12 seconds. The file counts as failed instead of being indexed as
  empty. The limit is not exact, because error recovery does not check it
  everywhere: 100 KB of `(` in a `.js` file stopped only after 10.5 s, and a broken
  `.js` file of 1 MB, 400 unclosed `(` before 37,000 functions, after 20 s
  (2026-12-24, Linux, i9-14900K).
- At 128 MiB (`ParseMemoryBudget`) the library parses again with an older engine,
  which turns valid code into `ERROR` nodes and reports no early stop. Code of up
  to 1 MiB and data of up to 256 KiB stay under the limit. A source with more than
  400 KB of nothing but nested literals loses its declarations. The library counts
  only part of what it allocates, so the heap can reach 0.4 GB. The server's memory
  limit is twice this
  ([`cmd/rag-code-mcp`](../cmd/rag-code-mcp/README.md#memory-limit)).
- A code file over 256 KiB with brackets nested more than 10,000 deep is refused
  before the parse, because recovery then runs on for minutes after the timeout.
  The limit is not lower because brackets in strings count: a valid test of
  149 KB with terminal escapes such as `\x1b[31m` reaches 2381.
- A code file with syntax errors and brackets nested more than 1000 deep fails
  with `not parsed: syntax errors and brackets nested N deep`. Recovery would
  return a tree without the file's declarations. The count includes brackets
  in strings and comments, so the check applies only to a file that already
  has errors. HTML is exempt. The Go analyzer applies the same limit through
  `CheckNesting`.

A raw NUL byte is parsed as a space, with offsets unchanged. The lexer would
otherwise end the file there, although NUL is valid in a JavaScript regex or
template literal.

Use `NamedChildren(n)`, not a loop over `NamedChildCount` and `NamedChild`,
which is quadratic in gotreesitter. It also handles a broken file that error
recovery wrapped in a single `ERROR` node. In that case it returns only the
children that start at column 0. An indented one may be a method of a class
the error swallowed, and it would come out with the wrong owner.

`Swallowed` detects a file whose declarations disappeared into an `ERROR`
node. The Python, PHP and GDScript analyzers call it when they found no
symbol, and JavaScript has its own version. The Go analyzer has the same rule
for its own parser. The file then fails with `syntax
errors left no declaration`. A broken file that still yields some symbols keeps
them, without an error.

`Walk`, `Field`, `Text` and `Lines` are small wrappers. `Walk` visits named
nodes only, and `Lines` is 1-based.

## Files

| File | Contents |
|------|----------|
| `parser.go` | The symbol model, names and IDs, the registry, `RelModule`, `InRoot`, `Racy`. |
| `ts.go` | The tree-sitter helpers and their limits. |

`release_test.go` covers what stays in memory after a large file.
`broken_test.go`, `literal_brackets_test.go` and `nesting_test.go` cover the
nesting limit and broken files, through the real analyzers. `memory_budget_test.go`
covers large sources. `normalize_test.go`,
`finalize_test.go` and `finalize_collision_test.go` cover names and IDs.

## Sub-packages

| Package | Covers | Approach |
|---------|--------|----------|
| [golang](golang/README.md) | Go, with HTTP routes | `go/parser` |
| [python](python/README.md) | Python and stubs | tree-sitter |
| [javascript](javascript/README.md) | JS, TS, JSX, TSX, Vue components | tree-sitter |
| [php](php/README.md) | PHP with Laravel routes and WordPress hooks, Blade | tree-sitter, line scanner for Blade |
| [gdscript](gdscript/README.md) | GDScript, Godot text scenes | tree-sitter, line scanner for `.tscn` |
| [web](web/README.md) | HTML, Go templates | tree-sitter, regular expressions for template actions |
| [docs](docs/README.md) | Markdown, reST, JSON, YAML, TOML, text | line scanners, `encoding/json`, `yaml.v3` |

## Adding a language

1. Create `parser/<lang>/` with a type that implements `Analyzer`, and call
   `parser.Register` from `init()`.
2. Fill `Name`, `Kind`, `Module`, `Owner`, the lines and `Content`. Set
   `TargetQualifiedName` only from evidence in the file.
3. Return `parser.Finalize(f, syms)`.
4. Blank-import the package in [`internal/app`](../internal/app/README.md).

Changing what an existing analyzer emits is different. Indexes on disk keep
the old symbols of every file that did not change, until `index.Format` is
bumped. A bump makes every user re-index from scratch. See
[index](../index/README.md) before you decide.

## Testing

```bash
go test ./parser/...
```

No build tags or external services are needed.

## See also

- [index](../index/README.md): walks the workspace and resolves relations
- [store](../store/README.md): persists symbols
- [tools](../tools/README.md): the MCP tools that query them
