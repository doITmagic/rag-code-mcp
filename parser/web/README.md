[RagCode](../../README.md) › [parser](../README.md) › web

# HTML and Go Template Analyzer

This package indexes HTML pages and Go templates. A file gives one symbol for
the document, one for each notable element, and one for each `{{define}}` or
`{{block}}`. All have the kind `template`. Relations record the scripts and
stylesheets a page links, its `{{template}}` calls, and the functions its
inline event handlers call.

Stylesheets have no analyzer. A large one takes too much memory to parse, and
selectors are of no use to a code search.

## Where it sits

The package registers itself from `init()`, and
[`internal/app`](../../internal/app/README.md) imports it. It works on the
bytes it is given and never reads another file.

The language is `html`, for the extensions `.html`, `.htm`, `.gohtml`, `.tmpl`
and `.tpl`. `Module` is the file path relative to the root, without extension
(`web/shop/cart`).

## How a file is analyzed

```mermaid
graph TD
    A[parser.File] --> B[document symbol<br/>first 400 lines]
    A --> C[extra parts name#2, name#3 ...<br/>for longer files]
    A --> P[ParseTree html]
    P --> W[walk: elements with id<br/>or sectional tag]
    P --> I[script src / link stylesheet<br/>-> imports on the document]
    A --> G[goTemplates: regex over<br/>define / block / template / end]
    A --> H[handlers: regex over<br/>on* attributes]
    B & C & W & I & G & H --> F[parser.Finalize]
```

The HTML grammar does not know Go template actions, so regular expressions
find them in the raw source. The handlers run last, because each call is
attached to a symbol found by the other steps.

## Symbols extracted

| Symbol | Name | Signature |
|--------|------|-----------|
| Document | file stem | text of the first `<title>` |
| Document part, for each further 400 lines | `stem#2`, `stem#3`, ... | |
| Sectional element | tag, or `tag#id` when it has an id | start tag |
| Any other element with an `id` | the id | start tag |
| `{{define "x"}}`, `{{block "x" .}}` | `x` | the opening action |

The sectional tags are `header`, `nav`, `main`, `section`, `article`, `aside`,
`footer`, `form`, `dialog` and `template`.

A sectional element owns what is inside it. Another element does not, even
with an id. The owner is only the short name of the nearest sectional element:
`<header id="top"><nav><a id="home">` gives `<module>.header#top`,
`<module>.header#top.nav` and `<module>.nav.home`. Template definitions have
no owner.

`Doc` is the comment right before an element. For the document it is a comment
that opens the file. A template without an `{{end}}` runs
to the end of the file.

`Content` is capped at 400 lines, and a file gives at most 2000 symbols. The
document is split into parts so that text past the cap stays searchable.

### Example

File `/ws/web/shop/cart.html`:

```html
<head>
  <link rel="stylesheet" href="../../assets/css/shop.css">
  <script type="module" src="./cart.js"></script>
</head>
<body>
  <div id="toolbar"><button id="buy">Buy</button></div>
  <aside id="side"><nav id="menu"></nav></aside>
  <section>{{template "price" .}}{{template "missing" .}}</section>
</body>
{{define "price"}}<span id="p">{{.Price}}</span>{{end}}
```

| Qualified name | Owner |
|----------------|-------|
| `web/shop/cart.cart` (document) | |
| `web/shop/cart.toolbar` | |
| `web/shop/cart.buy` | |
| `web/shop/cart.aside#side` | |
| `web/shop/cart.aside#side.nav#menu` | `aside#side` |
| `web/shop/cart.section` | |
| `web/shop/cart.price` (define) | |
| `web/shop/cart.p` | |

The document has four relations:

| Kind | Target name | Target qualified name |
|------|-------------|-----------------------|
| `imports` | `../../assets/css/shop.css` | `assets/css/shop` |
| `imports` | `./cart.js` | `web/shop/cart` |
| `call` | `price` | `web/shop/cart.price` |
| `call` | `missing` | empty, not defined in this file |

## Relations extracted

| Source | Relation | Attached to | Target qualified name |
|--------|----------|-------------|-----------------------|
| `<script src>`, `<link rel="stylesheet" href>` | `imports` | document | module of the linked file |
| `{{template "x"}}` | `call` | innermost `define` or `block`, else the document | `<module>.x` when this file defines `x`, else empty |
| `f()` in an `on...` attribute | `call` | symbol with the fewest lines around the attribute | `window.f` |

Links are resolved from the file's directory, without `?query` and
`#fragment`. An absolute path, a URL or a path that leaves the root gives an
empty target.

The indexer links the third kind by name, to a JavaScript function `f` that is a
browser global: declared at the top level of a classic script, or assigned to
`window.f`. An import target names a file, so it links only when the path happens
to match the qualified name of a symbol. A call never links to a symbol of kind
`template`.
`rag_find_usages` still finds a `{{template}}` call by its qualified name, when
the template is defined in the same file.

In a handler, only plain calls count. `ns.f()`, a function named without a
call, and words inside a string literal do not. Handlers inside an HTML
comment are ignored. If several symbols span the same number of lines, the
first one found gets the call.

## Known limitations visible in the code

- Two `<section>` elements without an id, under one owner, get the same
  qualified name. Both are stored, but the tools treat them as one symbol.
- Inline `<script>` blocks are not parsed. Their functions are not symbols and
  their calls are not usages.
- A handler whose attribute value has no quotes (`onclick=save()`) is not read.
- The code inside a template literal in a handler (`${f()}`) is skipped with
  the rest of the string.
- A template defined in another file is recorded by name only.
- Template names in backquotes are not read. Hugo's `{{ partial }}` is not
  tracked.
- Template actions inside HTML comments count, since the scan does not look at
  the markup.

## Files

| File | Contents |
|------|----------|
| `web.go` | Limits, registration, link resolution and line helpers. |
| `html.go` | The analyzer: the element walk, the template scanner and the handler scanner. |

`web_test.go` covers the symbols and imports, and `handlers_test.go` the inline
handlers. `zz_verify_test.go` runs a second fixture and malformed input.

## Testing

```bash
go test ./parser/web/
```

No build tags or external services.

## See also

- [parser](../README.md): symbol model, qualified names, registry
- [javascript](../javascript/README.md): analyzes the scripts a page links
- [docs](../docs/README.md): the other analyzer for files that are not code
