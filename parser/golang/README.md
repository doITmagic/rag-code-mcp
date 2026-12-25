[RagCode](../../README.md) › [parser](../README.md) › golang

# Go Analyzer

The `golang` package turns one Go source file into `parser.Symbol` values. Each
top-level declaration becomes a symbol that carries its calls, type uses and
embeddings. A file that imports an HTTP router also gives one `route` symbol per
registration call (see [Routes](#routes)).

The analyzer reads the syntax tree of a single file through `go/parser` of the
standard library. It does not use `go/types`, so it works on code that does not
compile, but it has no type information beyond what the file itself declares. When the file does not show the
type of an operand, the relation keeps its short name and an empty
`TargetQualifiedName`. The [index](../../index/README.md#6-resolve) then decides
whether that name can be linked.

## Where it sits

- `init()` registers the analyzer for `.go` files under the language name `go`.
  The binary imports the package from [`internal/app`](../../internal/app/README.md).
- [`index`](../../index/README.md) calls it through `parser.Analyze`, and so does
  [`tools`](../../tools/README.md) when it parses a file live.
- Besides the source it is given, it reads only `go.mod` files, to compute the
  import path of the package.

## How a file is analyzed

```mermaid
graph TD
    A[parser.File] --> B[go/parser<br/>a broken file in pieces]
    B --> C[Pass 1: imports, declared types,<br/>struct fields, consts, vars]
    M[modulePath: nearest go.mod<br/>at or above the dir, not above Root] --> D
    C --> D[Pass 2: one symbol per<br/>top-level declaration, with relations]
    D --> R[routes, when the file<br/>imports a router]
    R --> F[parser.Finalize]
```

Analyzing a file allocates about 15 to 60 times its size, 2 MB for a test file
of 60 KB. No parser and no buffer is kept for the next file.

Lines and offsets are those of the file. `//line` directives are ignored, and a
byte order mark, CRLF line ends, bytes that are not UTF-8 and NUL bytes do not
move them.

**Files with syntax errors.** `go/parser` gives up on a file whose package clause is
broken, and an unclosed bracket takes the declarations after it along. The
analyzer therefore cuts such a file before each `import`, `const`, `type`, `var`
and `func` at the start of a line, and parses each piece alone. `gofmt` puts all
top-level declarations there and nothing else, and `go/scanner` tells such a word
from one in a raw string or a comment. In a piece with an error, only the first
declaration counts: the rest is its body, read as something else.

The analyzer then reads that declaration again by its lines. Each statement of a
function, each entry of a `const`, `var`, `type` or `import` group, each struct field
and each interface method starts a line that is indented one deeper than the
declaration, and is parsed alone. So a half-typed line costs the calls of the
statement it is in, or the entry it is in, and the others keep their symbols and
relations. The declaration ends at the closing bracket that is indented as its first
line, or at the end of its piece when there is none.

Three breaks are repaired in the copy that is parsed: the lines git writes around a
merge conflict are left out and both sides are read, `x.` above a line that starts
with a keyword loses its dot, and a backquote that has no partner is dropped.

An error is returned in two cases. The file then counts as failed instead of being
indexed as empty:

- It has a declaration keyword and gave no symbol (`syntax errors left no
  declaration`).
- It has syntax errors and brackets nested more than 1000 deep.

Pass 1 collects the names that pass 2 resolves against. An import without an
alias gets the name goimports would assume. That is the last path element, or the
one before a `/vN` suffix, without a `go-` prefix and cut at the first character
an identifier cannot hold. So `gopkg.in/yaml.v3` is `yaml` and
`github.com/mattn/go-isatty` is `isatty`. Dot and blank imports are not recorded.

**Module** is the Go import path: the `module` line of the nearest `go.mod` plus
the relative directory. The search starts in the file's directory and stops at
the workspace root. Without a `go.mod`, the module is the directory relative to
the root, which is empty for a file directly in the root. Two cases need care:

- A `go.mod` counts only if it is a regular file whose real path is inside the
  root. One that is a symlink out of the workspace is skipped, and the search
  goes on to the parent directory.
- A `_test.go` file with `package flux_test` gets the module plus `_test`, so its
  names never collide with those of `package flux`.

The module line is cached per root and path and read again when the file's mtime
changes. A `go.mod` read within 2 s of its mtime is not cached (`parser.Racy`),
because a second write could leave the same timestamp. When the module line
changes, the [index](../../index/README.md#3-scan) parses the files below it again.

## Symbols extracted

| Declaration | Kind | Owner |
|-------------|------|-------|
| `func F()` | `function` | |
| `func (r *T) M()` | `method` | `T`, without pointer and type parameters |
| `type T struct{...}` | `class` | |
| `type I interface{...}` | `interface` | |
| `M(x int) error` inside `type I interface` | `method` | `I` |
| any other `type`, e.g. `type A = B`, `type N []string` | `type` | |
| `var x, y = ...` | `variable`, one per name | |
| `const ...` | `constant`, one per name | |

- **Interfaces.** The interface symbol lists its own method names, comma
  separated, in `Metadata["methods"]`. Each method symbol has
  `Metadata["interface"]="true"`, which stops the index from linking a call to it
  by name alone. The type uses in the method signatures stay on the interface
  symbol. An inline interface, such as a struct field `c interface{ Close() error }`,
  gives no method symbols.
- **Blank names.** `_` is a symbol only when its spec has relations.
  `var _ = Describe(...)` in a Ginkgo test and `var _ I = (*T)(nil)` would lose
  their calls and type uses otherwise.
- **Groups.** In a `type (...)`, `var (...)` or `const (...)` block, the content of
  each symbol is its own spec. A declaration without parentheses uses the whole
  declaration, keyword included. Every name in a `var` or `const` spec shares the
  relations of that spec.
- **Doc** is the comment that ends on the line right above the symbol's content,
  without its markers and without `//go:` directives. The only spec of a block
  takes the comment above the block when it has none.
- **Exported** needs an upper-case name, an upper-case owner for methods, and a
  file that is not a `_test.go` file.

### Example

With `module github.com/acme/app` in `go.mod`, the file `internal/svc/svc.go`:

```go
package svc

import str "strings"

// Server doc.
type Server struct {
	Base
	Name string
}

func (s *Server) Start() {
	s.Stop()
	str.ToUpper("a")
}
```

gives these symbols, shown here without the module
`github.com/acme/app/internal/svc`:

| Symbol | Kind | Relations |
|--------|------|-----------|
| `Server` | `class` | `extends` `github.com/acme/app/internal/svc.Base` |
| `Server.Start` | `method` | `call` `github.com/acme/app/internal/svc.Server.Stop`, `call` `strings.ToUpper` |

`Base` may be declared in another file. An unqualified type name belongs to the
same package unless it is predeclared or a type parameter.

## Relations extracted

`""` means that the relation has only a short name.

| Source construct | Relation | Target |
|------------------|----------|--------|
| `f(x)`, also with type arguments (`f[int]`) | `call` | `<module>.f` |
| the conversion `T(x)`, also with type arguments, `T` declared in this file | `uses_type` | `<module>.T` |
| `pkg.F(x)`, also with type arguments | `call` | `<import path>.F` |
| `recv.M()` in a method | `call` | `<module>.<Owner>.M` |
| `T.M(...)`, `(*T).M(...)`, `T` declared in this file | `call` | `<module>.T.M` |
| `T{}.M()`, `pkg.T{}.M()` | `call` | `<module of T>.T.M` |
| `s.M()`, `s` a local or parameter with one declared type | `call` | `<module of T>.T.M` |
| `recv.f.M()`, `s.f.M()`, `f` a field of a struct declared in this file | `call` | `<type of f>.M` |
| `x.M()` on anything else | `call` | `""` |
| `T` or `pkg.T` in a type position | `uses_type` | `<module>.T`, `<import path>.T` |
| Embedded struct field or interface | `extends` | same as for a type |
| A function or method named as a value | `call`, `Value: true` | what a call on it would get |

Calls to built-ins, to locals and parameters, and to the receiver itself are
skipped. The declared name of a type and the receiver type of a method are not
uses.

**Locals.** A local or parameter has a declared type when the file writes it
down: `s *T`, `var s T`, `s := T{...}` or `s := &T{...}`, `c echo.Context`,
`r Repo` for an interface. It has none in these cases:

- It is declared from a function call, `new(T)` included, or together with others
  from a list of values (`a, b := T{}, U{}`).
- It is assigned anything but a literal of the same type later on.
- Its type is a slice, map or func.
- It is declared only inside closures and the same name is also used outside
  them. Out there it is a package-level name, so after
  `f := func(s *Server) {...}` a call `s.Get()` keeps an empty target.

A local that shadows an import or the receiver takes precedence over it. A call
on an external type, such as `c.JSON()` on an `echo.Context`, gets its full
external name. The index then leaves it unresolved instead of linking it to some
`JSON` in the workspace.

**Fields.** `s.repo.Find()` with a field `repo Repo` targets
`<module>.Repo.Find`, and [`rag_find_usages`](../../tools/README.md#rag_find_usages)
finds the implementations from there. This covers named fields of non-generic
structs. Embedded fields and fields of slice, map or func type keep `""`.

**Values.** A function or method counts as named when it is a call argument, the
right side of `=`, `:=` or `var`, a value in a composite literal, or a `return`
value. The analyzer cannot tell a function from a variable that another file
declares, so it emits a candidate marked `Value`. It leaves out operands of
unknown type and names this file shows to be something else: built-ins, locals,
types, top-level vars and consts, and struct fields. The index keeps only the
candidates that link exactly to a function or method.

## Routes

A file that imports one of these routers gets a `route` symbol for each
registration call in its functions and methods. `_test.go` files give none,
because a test's router setup is not the application's.

| Framework | Import | Path is the first argument | Path is the second argument |
|-----------|--------|----------------------------|-----------------------------|
| Echo | `github.com/labstack/echo` | `GET`, `POST`, `PUT`, `DELETE`, `PATCH`, `OPTIONS`, `HEAD`, `CONNECT`, `TRACE`, `Any`, `Static`, `File` | `Match`, `Add` |
| Gin | `github.com/gin-gonic/gin` | `GET`, `POST`, `PUT`, `DELETE`, `PATCH`, `OPTIONS`, `HEAD`, `Any`, `Static`, `StaticFile`, `StaticFS` | `Match`, `Handle` |
| Chi | `github.com/go-chi/chi` | `Get`, `Post`, `Put`, `Delete`, `Patch`, `Options`, `Head`, `Connect`, `Trace`, `Handle`, `HandleFunc`, `Mount` | `Method`, `MethodFunc` |
| net/http | `net/http` | `Handle`, `HandleFunc` | |

Any `/vN` suffix of the import path is accepted.

**Receiver.** The method name proves nothing: `cache.Get("/docs/1", out)` and
`c.File("/var/www/index.html")` on an `echo.Context` look like registrations too.
The file must show that the receiver is a router. These count:

- a local set from the framework's constructor (`echo.New()`, `gin.New()`,
  `gin.Default()`, `chi.NewRouter()`, `chi.NewMux()`, `http.NewServeMux()`)
- a top-level var set from such a constructor
- a parameter of the function, a top-level var or a struct field of a router type
  (`*echo.Echo`, `*echo.Group`, `*gin.Engine`, `*gin.RouterGroup`, `gin.IRouter`,
  `gin.IRoutes`, `chi.Router`, `*chi.Mux`, `*http.ServeMux`)
- a group or sub-router made from one of the above, also when it is assigned to a
  field (`s.api = e.Group("/api")`), up to the end of that function
- the `http` package itself and `http.DefaultServeMux`

A receiver keeps the framework it came from, and only that framework's methods
and path rules apply to it. A top-level var or a struct field has the framework
of its type or constructor. Fields are matched by name, so when two structs of
the file give one field name routers of different frameworks, every imported
framework is tried, `net/http` last.

A parameter or local that is none of the above hides a top-level router var, or
the `http` import, of the same name in the whole function.

**Path.** The path must be a string literal, a string const declared at the top
of the same file, or `path.Join` of those. The same holds for group prefixes and
`Mount` paths. It is empty or starts with `/`, with two exceptions:

- Gin and Echo accept any string, since both add a missing leading slash. When
  the framework of the receiver is not known and the file also imports Chi, such
  a path gives no route, because Chi panics on it.
- A `net/http` path may be a Go 1.22 pattern and is split as `ServeMux` does it.
  `"GET /items/{id}"` has the name `/items/{id}` and the method `GET`. A host in
  front of the first `/` stays in the name, as in `"example.com/"`.

An argument must follow the path and must not be a string literal, so
`Header().Add("k", "v")` is no route. The static file methods are exempt, since
theirs is a directory or a file. In Gin the handler may be missing, as in
`g.OPTIONS("/*any")`, which the middleware of the group serves.

**Prefixes.** The name of a route is its full path, with the group prefixes the
file shows. An empty path is `/`. Each framework joins in its own way:

| Framework | Group | Join | Example |
|-----------|-------|------|---------|
| Echo | `Group(prefix)` | concatenates, then adds a missing leading `/` | `Group("/api")` + `GET("ping")` is `/apiping` |
| Gin | `Group(prefix)`; `Use(mw)` keeps the prefix | cleans the path from `/`, keeps a trailing `/` | `Group("api")` + `GET("ping")` is `/api/ping` |
| Chi | `Route(prefix, func(r chi.Router) {...})`; `Group(func...)` and `With(mw)` keep the prefix | drops the trailing `/` of the prefix, then concatenates | `Route("/articles")` + `Get("/")` is `/articles/` |

A few rules decide which prefix a variable has:

- A group variable follows Go scoping. An inner `api := r.Group("/internal")`
  ends with its block.
- A group passed to a function of the same file gives that function's parameter
  its prefix, if every call in the file passes the same one. If they disagree,
  the path stays as written. Chains of such calls are followed 16 calls deep. A
  function that calls itself with a longer prefix gets none.
- A Chi sub-router built with `chi.NewRouter()` or `chi.NewMux()` and mounted in
  the same function body or closure gets the path of the `Mount`. Nested mounts
  add up, in whatever order the routers are created. `Mount` refers to the last
  router assigned to that name before it. A sub-router mounted at two paths keeps
  its paths as written.

**The symbol.** `Owner` is the name of the enclosing function or method, so
`admin.GET("/users", h)` in `func Load` of `example.com/app/routes` is
`example.com/app/routes.Load./admin/users`. A `GET` and a `POST` of one path in
one function share that name and stay two symbols. The metadata has `framework`
(`echo`, `gin`, `chi` or `net/http`) and `method`, which is the name of the called
method or the method in a `net/http` pattern. `Exported` is always true.

**The handler.** The route gets the `Value` relation of its handler argument, so
`rag_find_usages` of a handler lists its routes. In Gin the handler is the last
argument, in the others the one after the path. An inline closure, a wrapped
handler such as `http.HandlerFunc(h)`, a method value on an operand of unknown
type and the static file methods give a route without a relation.

## Known limitations visible in the code

General:

- A broken declaration is put together by its indentation. In code that is not
  formatted with `gofmt`, declarations that do not start a line, and the entries and
  statements after the error, may be lost. A declaration keyword typed at the start of
  a line inside a function ends the function there.
- An unclosed `/*` hides the rest of the file. An unclosed raw string does so when a
  raw string with Go declarations in it stands above it.
- An error in the first line of an interface, a struct or a group, such as a missing
  `{`, can cost what it holds.
- An error inside a nested block can cost the calls after it in the same outer
  statement.
- Syntax newer than the Go version RagCode was built with is a syntax error. It
  costs only the declaration that uses it.
- Methods whose receiver type cannot be read give no symbol.
- An imported package whose real name differs from the goimports guess is not
  recognized, and calls to it have an empty target. Only the parsed file is read,
  never the `package` clause of the import.
- A name from a dot import is taken for a name of this package.

Relations:

- Calls on return values, on package-level vars and on fields of a struct
  declared in another file have an empty target (`a := f(); a.Do()`).
- The index binds a call on an operand of unknown type by name, and only to a
  concrete method, never to an interface's. An explicit query for a name that an
  interface shares with its implementation asks which one is meant.
- A call of a struct field that hides a method of an embedded type
  (`type Mock struct { Do func(); *Base }`, `m.Do()`) is linked to that method.
- A conversion to a type declared in another file or package, `T(x)` or
  `pkg.T(x)`, is recorded as a `call`.
- `m[k](x)` is written like the generic call `F[T](x)` and is recorded as a `call`
  of `m`. For the same reason the type argument of `F[T](x)`, with one argument in
  each pair of brackets, is not recorded as a type use.
- A local shadows a package function, an import or the receiver across the whole
  declaration, not only after the line that declares it (`shortcut:` in `locals`).
- A method expression `T.M` or `pkg.T.M` on a type declared in another file has an
  empty target when called and is not recorded as a value.
- A function value is not recorded when it is sent on a channel or put in
  parentheses. One stored in a variable is a usage where it is named, not where
  the variable is called.
- The index drops a value use whose target it does not know yet. If the file with
  the handler is added after the file that registers it, the usage appears only
  when the registering file changes or the index is recreated.

Routes:

- A router that the file does not show to be one gives no route. Examples are the
  result of a project's own constructor (`r := newRouter()`), a field of a type
  declared in another file, a router reached through an embedded field, and the
  parameter of a closure other than Chi's `Route` and `Group`.
- Routes registered through a project's own helper, from a table of structs or in
  a loop with computed paths are not found.
- A path computed at run time gives no route. That includes `"/v" + n`, a `var`, a
  const from another file and a `path.Join` with any such part.
- A router passed to a method, or to a function in another file, loses its
  prefix. With `router.Mount("/api", apiRouter)` in `main.go` and
  `h.RegisterRoutes(apiRouter)` elsewhere, the route in `RegisterRoutes` is
  `/health` and not `/api/health`. Joining them would need the receiver's type
  from another file.
- A chain such as `r.Group("/a").Group("/b")` is followed for 64 calls.
- Struct fields are matched by name only. If one struct in the file has a router
  field `api`, every `x.api` counts as a router.

## Files

| File | Contents |
|------|----------|
| `golang.go` | The analyzer: parsing, imports, symbols, relations and the cached `go.mod` lookup. |
| `routes.go` | The router table (`frameworks`), receivers, prefixes and paths. To support another router, start with an entry in that table. |

### Tests

`golang_test.go` covers symbols, relations, modules and broken files, and `routes_test.go`
covers routes. `zz_verify_test.go` holds edge cases of resolution, garbage input
and very large or deeply nested files.

## Testing

```bash
go test ./parser/golang/
```

No build tags or external services.

## See also

- [parser](../README.md): the symbol model, qualified names and the registry
- [index](../../index/README.md): turns `TargetQualifiedName` into symbol IDs
- Other analyzers: [python](../python/README.md),
  [javascript](../javascript/README.md), [php](../php/README.md)
