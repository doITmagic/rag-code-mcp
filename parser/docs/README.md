[RagCode](../../README.md) › [parser](../README.md) › docs

# Documentation and Data Analyzer

This package makes prose and configuration searchable next to code. It cuts
Markdown and reStructuredText into sections, JSON, YAML and TOML into keys,
and plain text into windows of lines. Every symbol it returns has the kind
`chunk`.

It does not use tree-sitter. The Markdown grammar is too slow on long flat files
such as changelogs, so Markdown, reST and TOML have line scanners.
JSON goes through `encoding/json` and YAML through `gopkg.in/yaml.v3`.

## Where it sits

The package registers itself from `init()`, and
[`internal/app`](../../internal/app/README.md) imports it. It works on the
bytes it is given and never reads another file.

| Extension | Cut by | Falls back to line windows when |
|-----------|--------|---------------------------------|
| `.md`, `.mdx`, `.markdown` | headings | there is no heading |
| `.rst` | underlined titles | there is no title |
| `.json` | keys | a key or value does not decode, there are comments, or the top level is not an object with keys |
| `.yaml`, `.yml` | keys | the first document is invalid, or no document is a mapping |
| `.toml` | tables and keys | there is no table or key |
| `.txt` | 200-line windows | |

## Common shape of a chunk

| Field | Value |
|-------|-------|
| `Module` | Path relative to the root, without extension (`docs/guide`) |
| `Name` | Heading, title, key, or file stem |
| `Owner` | Parent heading (Markdown), parent key (JSON, YAML) or table (TOML). Only its name, not a path. |
| `Signature` | First line of the chunk, at most 200 bytes |
| `Exported` | Always true |
| `Metadata` | `doc=readme` when the file name starts with `README.`, in any case |

A file gives at most 500 symbols. The rest are dropped without a warning.

## Markdown

Each `#` to `######` heading becomes one chunk. It runs to the next heading of
the same or a higher level, so it includes its subsections. Its owner is the
nearest heading above it with a lower level. An empty heading takes the name
of the file.

Lines inside fenced blocks, or indented by more than three spaces, are not
headings. A closing `#` is removed only after a space: `Guide #` becomes
`Guide`, and `C#` stays `C#`. Text before the first heading becomes a chunk
named after the file.

A section over 400 lines is split into `Name (1/3)`, `Name (2/3)` and so on.
Every part keeps the heading as its signature.

Each local link adds an `imports` relation to the section that contains it,
not to the parent sections. The target is the module of the linked file
(`specs/spec`) when that file is inside the root and has one of the extensions
above. For any other local link the target is empty. Images, anchors (`#x`),
absolute paths (`/x`) and anything with a `:` are skipped.

The target names a file, not a chunk, so the indexer normally stores the relation
without linking it. It links only when the path happens to match the qualified
name of a symbol. A link to `api/server.md` can then point at a function `server`
in a module `api`.

### Example

File `/ws/README.md`:

```markdown
Intro before any heading.

# Project

See [spec](specs/spec.md#rules).

## Install

Steps.
```

| Qualified name | Owner | Lines |
|----------------|-------|-------|
| `README.README` | | 1 |
| `README.Project` | | 3-9 |
| `README.Project.Install` | `Project` | 7-9 |

`README.Project` has an `imports` relation to `specs/spec.md#rules` with the
target `specs/spec`.

## reStructuredText

A title is a line of text followed by an underline: one of
`= - ~ ^ " ' * + # : . _` repeated, at least 3 long and at least as long as
the title. An equal line above the title belongs to the section. Each section
runs to the next title, whatever its level, and long ones are split as in
Markdown.

Text before the first title becomes a chunk named after the file. Sections have
no owner, because in reST the level depends on the order in which the underline
characters first appear, and the scanner does not track it. Links are not read.

## JSON

The top-level members become chunks. When a member is an object, its own
members become chunks too, owned by the parent key. Deeper levels stay in the
content, and arrays are never expanded.

The lines of a chunk run from the key to the end of the value, but `Content`
is only the `"key": value` source. In a minified file every key is on the same
line, and each chunk would otherwise repeat the whole file.

For all three data formats, `Content` stops at 100 lines or 16 KiB. The line
range stays the real one.

## YAML

The keys of every document become chunks, two levels deep as in JSON. The
library reports only where a key starts, so a chunk runs to the line before the
next key or the next `---`. If a later document is invalid, the ones before it
are still used.

## TOML

`[table]` and `[[table]]` headers become chunks that run to the next header.
Keys become chunks owned by the current table, whose name is kept as written
(`tool.poetry`). A key runs to the line before the next key or header, so
multi-line values stay with it.

For `/ws/config.toml` this gives `config.server` and `config.server.port`:

```toml
[server]
port = 8080
```

## Plain text

Text is cut into windows of 200 lines, and blank windows are skipped. A single
window takes the name of the file. Several are named `stem (1/3)`,
`stem (2/3)` and so on.

## Known limitations visible in the code

- Markdown headings underlined with `===` or `---` are not recognized.
- Front matter is read as text, so a `# comment` in it becomes a heading.
- Markdown links inside fenced blocks count as links. Reference links
  (`[text][ref]`) do not.
- JSON cut off after a complete member still gives its keys, and text after the
  top-level object is ignored.
- The TOML scanner reads line by line. A line `k = v` inside a multi-line
  string is taken for a key. A row `[1, 2]` of a nested array without a
  trailing comma is taken for a table, which then owns the keys after it.
- A one-line YAML mapping gives every key up to 16 KiB of that line.
- reST titles underlined with backticks are not recognized. Lengths are
  compared in bytes, so a title with accented letters needs an underline
  longer than the text.

## Files

| File | Contents |
|------|----------|
| `docs.go` | Registration, limits, dispatch by extension, chunks, Markdown, reST and plain text. |
| `data.go` | JSON, YAML and TOML. |

`docs_test.go` covers each format. `zz_verify_test.go` holds the edge cases,
with checks on parse time and content size.

## Testing

```bash
go test ./parser/docs/
```

No build tags or external services.

## See also

- [parser](../README.md): symbol model, qualified names, registry
- [web](../web/README.md): HTML and Go templates
- [index](../../index/README.md): walks the workspace and indexes these chunks
