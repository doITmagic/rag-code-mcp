[RagCode](../../README.md) › [parser](../README.md) › javascript

# JavaScript / TypeScript / Vue Analyzer

The `javascript` package turns JavaScript, TypeScript, JSX/TSX and Vue
single-file components into `parser.Symbol` values. All of them report the
language `javascript`.

A symbol's module is the path of its file, relative to the workspace root and
without the extension. The target of a call is resolved through the file's own
imports and top-level names. When those do not settle it, the target stays
empty and the package never guesses.

## Where it sits

The analyzer registers itself from `init()`, and the binary imports it for that
effect in [`internal/app`](../../internal/app/README.md).
[`index`](../../index/README.md) and [`tools`](../../tools/README.md) call it
through `parser.Analyze`.

Besides the file it analyzes, the package looks at other files of the workspace:

- It stats paths, to tell a directory import (`./components`) from a file import.
- It reads the nearest `tsconfig.json` or `jsconfig.json` and looks for the
  nearest `package.json`, to resolve [aliases](#aliases). This happens once per
  script, at its first specifier that is not a relative or `/` path. The result
  is not cached between files.
- It reads the `package.json` files of a [monorepo](#packages-of-a-monorepo). This
  happens once per index run, through `parser.File.Shared`.
- It parses the modules a file imports from, to follow [re-exports](#re-exports).
  These parses are cached for the whole process.

The config and module files are read only when `parser.InRoot` accepts them.
Neither `..` nor a symlink can pull in a file from outside the workspace.

| Extension | Grammar |
|-----------|---------|
| `.js`, `.mjs`, `.cjs`, `.jsx` | `javascript` |
| `.ts` | `typescript` |
| `.tsx` | `tsx` |
| `.vue` | per `<script>` block: `typescript` for `lang="ts"`, `lang='ts'` or `lang="tsx"`, else `javascript` |

## How a file is analyzed

```mermaid
graph TD
    A[parser.File] --> V{.vue?}
    V -->|yes| B[vueBlocks: every script body<br/>+ outermost template]
    B --> T[template symbol named<br/>after the component]
    B --> S
    V -->|no| S[scanScript]
    S --> P[parse: ParseTree, once more<br/>for valid code it refuses]
    P --> U{syntax errors and more than<br/>256 brackets still open at the end?}
    U -->|yes| X[error: no symbols]
    U -->|no| C[Pass 1 scan: imports, require,<br/>top-level names, export lists]
    C --> D[Pass 2 emit: symbols<br/>+ relations]
    D --> F[parser.Finalize]
    T --> F
```

Pass 1 collects the imports, the top-level names and the exports. Pass 2 emits
the symbols. Two passes are needed because a call may name something declared
further down.

### Valid code the grammars refuse

When the grammar refuses a file, `parse` looks for the valid forms below and
parses once more with them rewritten. A file is refused when its tree has errors
or a bare `expression` at the top level, which is all the `javascript` grammar
leaves of `@(x()) class A {}`. The rewrite keeps the length, so lines and offsets
stay, and names and `Content` still come from the real source. The second tree
is used only when it is not refused.

| In the source | Read as | Why |
|---------------|---------|-----|
| `@(task(function* () {...}).drop()) save;` | `@_(task(...).drop()) save;` | The `javascript` grammar refuses every `@(...)` on a class member, the other two refuse a call chain inside it. |
| `@(x()) class A {}` at column 0, in a file read with the `javascript` grammar | `@(x());class A {}` | That grammar loses a class on the line of its `@(...)`. The class then starts after the decorator, as when it stands on the next line. |
| `t<.5?.5:1` | `t<.5?_5:1` | The lexer reads `?.` as optional chaining. A name, unlike `? 5`, can go on as in `?.5.toFixed(1)`. |

### Broken files

Two cases are errors here, so that the index counts the file as failed instead
of recording it as empty. They come on top of the timeout and the nesting limit
of [`ParseTree`](../README.md#tree-sitter-helpers-tsgo).

- The parse has syntax errors and more than 256 brackets are still open at the
  end of the file. Error recovery on such input returns a tree without the
  file's declarations.
- The parse has syntax errors, no symbol came out, and an `ERROR` node contains
  a class or function. An example is a class whose second method has unclosed
  brackets.

The bracket check runs after the parse, and only when the parse reported
errors. On its own it would refuse valid files, because it reads the apostrophe
in JSX text (`<p>Don't</p>`) as the start of a string. A file that parses
without errors is accepted however deep it nests.

### Classic browser scripts

A file is a classic script when it has no `import`, no `export`, no `require('y')`
and no CommonJS export at the top level. The `require` may start a longer
expression, as in `require('fs').promises`. Such scripts
usually wrap their code in a function, so the analyzer also looks inside the
wrappers of top-level expression statements:

- an IIFE: `(function () {...})()`, `!function ($) {...}(jQuery)`;
- a function passed to a call: `$(function () {...})`,
  `document.addEventListener('DOMContentLoaded', () => {...})`.

Wrappers are followed three levels deep. The functions, classes, methods and
types inside become symbols, qualified as if they were at the top level.
Variables and constants inside do not. Names of one or two letters are skipped
because they come from minified code.

In a module the wrappers are test suites and hooks, so they are not followed.
The same goes for the callbacks of `describe`, `it`, `test`, `suite`, `context`,
`before*` and `after*` in a test file that has no imports.

### Vue files

Each `<script>` body is parsed on its own, padded with leading newlines so that
line numbers match the `.vue` file. The blocks form one module: a name declared
or imported in `<script>` resolves in `<script setup>` and the other way round.
A block's own names win. A `.vue` script is never a classic script, even without imports.

A component gives two symbols of its own:

- `template`, named after the file in PascalCase (`todo-item.vue` gives
  `TodoItem`). It covers the outermost `<template>` and carries the relations
  found in it.
- a `function` named `default`, which is what `import X from './X.vue'` refers
  to. It covers the `<script setup>` block, or the first `<script>` when there
  is no setup block.

For `<script setup>`, `default` also owns the calls of the top-level expression
statements (`watch(...)`, `defineProps<T>()`) and of the top-level destructuring
declarations (`const { a } = useX()`). If the file already has a `default`
symbol, those relations are added to it.

## Import table

| Source, in `src/app/main.js` | Local name | Maps to |
|--------|-----------|---------|
| `import React from 'react'` | `React` | `react.default` |
| `import { useState as us } from 'react'` | `us` | `react.useState` |
| `import * as ns from './util'` | `ns` | `src/app/util` |
| `import helper from '../lib/helper'` | `helper` | `src/lib/helper.default` |
| `const fs = require('fs')` | `fs` | `fs` |
| `const { a, b: c } = require('./cjs')` | `a`, `c` | `src/app/cjs.a`, `src/app/cjs.b` |

A relative specifier is joined to the file's directory and loses its extension
(`.js .mjs .cjs .jsx .ts .tsx .vue .json`). If it names a directory, and no
source file of that name sits beside the directory, `/index` is appended.

A specifier that starts with `/` is relative to a web root the parser cannot
know. The analyzer tries each ancestor of the importing file, nearest first:
`webui/components/chat/store.js` importing `/js/api.js` gets `webui/js/api` when
`webui/js/api.js` exists.

Names of packages outside the workspace (`react`), and `/`, aliased or
[monorepo](#packages-of-a-monorepo) specifiers whose file was not found, are kept
as written. They are never read from the workspace. If
the workspace root has a file with the package's name, the package's module
becomes `node_modules/<specifier>`, so that the two do not share qualified
names.

### Aliases

An aliased specifier (`@/lib/utils`) resolves only when the file it names
exists. Two sources are tried in this order.

1. The `compilerOptions.paths` of the nearest `tsconfig.json` or
   `jsconfig.json`. Comments and trailing commas are allowed. Relative `extends`
   are followed, at most four in a chain, until a config defines `paths`.
   Targets are relative to that config's own `baseUrl`, or to its directory.
   The longest matching prefix wins, and as in TypeScript no other pattern is
   tried after it.
2. If no pattern matched, the bundler conventions below. They are relative to
   the directory of the nearest `package.json`, or to the workspace root when
   there is none. They are built in because Nuxt writes its mapping into
   `.nuxt/`, which is not in the repository.

| Prefix | Tried, in order |
|--------|-----------------|
| `~/`, `@/` | `app/`, `src/`, the project directory |
| `~~/`, `@@/` | the project directory |
| `#shared/` | `shared/` |

### Packages of a monorepo

A bare specifier that no alias explains may name a package of the workspace
(`packages.go`). `import { distance } from '@acme/common'` then maps to the source
of `packages/common`, and is followed through its re-exports.

The packages are those of the nearest directory, from the importing file up to the
root, that has a `pnpm-workspace.yaml` with `packages` or a `package.json` with
`workspaces`. A file that lists no globs, only settings such as yarn's `nohoist`,
declares no workspace. Each directory the globs match, and the declaring directory
itself, counts when it has a `package.json` with a `name`. A nested workspace does
not see the packages of the one around it. The names of Node's own modules
(`util`, `fs/promises`) are never packages of the workspace.

The entry points of a `package.json` mostly name build output, which is not
indexed. The first of these whose source file exists is taken:

1. The targets of the matching `exports` key, in the order they are written and
   under any condition but `test`. For the bare name, then those of `source`,
   `types`, `module` and `main`. For a subpath, `pkg/sub`, then the file `sub`. A
   target in `dist`, `build`, `lib`, `out`, `es`, `esm` or `cjs` stands for the same
   path in `src`.
2. For the bare name, `src/index` when it is a `.ts` or `.tsx` file: the target is
   then compiled from it.
3. A target in `lib`, `out`, `es`, `esm` or `cjs` itself.
4. For the bare name `src/index`, then `index`; the other way round when no field
   names an entry point. For a subpath `src/sub`.
5. A declaration file.

### Re-exports

A named or default import is followed to the module that declares the name
(`barrel.go`). With `export * from './ssg'` in `src/helper/ssg/index.ts`,
`import { toSSG } from './helper/ssg'` maps to `src/helper/ssg/ssg.toSSG`.

In the target module, its own declarations win, then named re-exports, then the
`export *` sources in order. These forms are understood:

| In target module `m` | Name | Followed to |
|----------------------|------|-------------|
| `export class X {}; export default X` | `X` | `m.default`, the name the class is indexed under |
| `export { a as b } from './x'` | `b` | `x.a`, followed further |
| `export { Hono as HonoBase }` | `HonoBase` | `m.Hono` |
| `export { x }` or `export default x` of an imported `x` | `x`, `default` | the import target of `x`, followed further |
| `export * from './x'` | any | the first source whose chain reaches a declaration |
| `const api = { f, k: g }` or `export default { f, k: g }` | `api.f`, `default.k` | the declaration of `f` or `g` |
| `export default { get() {} }` | `default.get` | `m.<Component>.get`, the method symbol |

The last two rows are why `api.f()` in an importer targets the declaration of
`f` and not `m.api.f`.

Limits of the search:

- When nothing declares the name, the target stays `<module>.<name>`. A named
  re-export whose source cannot be read still maps to that source.
- Cycles are safe. The search for one name stops after 4096 modules.
- Only regular `.ts .tsx .js .mjs .cjs .jsx` files up to 1 MiB
  (`parser.MaxSource`) are read. The file itself may not be a symlink. They are
  parsed one at a time (`parser.ParseImported`).
- A module that cannot be parsed (the timeout, the nesting limit) is treated as
  one that declares nothing, and the log gets a warning: `imported module not
  parsed, its re-exports are not followed`.
- The cache is keyed by root and path and checked against mtime and size. A file
  read within 2 seconds of its mtime is not cached (`parser.Racy`), because a
  second write could leave the mtime unchanged. It is also read again when the
  packages of its monorepo changed.

## Symbols extracted

| Construct | Kind | Owner |
|-----------|------|-------|
| `function f()`, generators, `declare function`, overload signatures | `function` | |
| `const f = () => {}`, `const f = function () {}` | `function` | |
| `const K = 1` | `constant` | |
| `let v`, `var v` | `variable` | |
| `exports.x = ...`, `module.exports.x = ...`, `window.x = ...` | `function` for a function value, else `variable` | |
| `class A`, `abstract class A`, `enum E` | `class` | |
| Class methods, accessors, abstract signatures | `method` | the class |
| Class fields that hold a function | `method` | the class |
| `@(task(function* () {...}).drop()) save;` in a file [parsed twice](#valid-code-the-grammars-refuse) | `method` named `save`; the function is its body | the class |
| `interface I` | `interface` | |
| `type T = ...` | `type` | |
| `export default {...}`, `export default defineComponent({...})` | `method` for each method and function-valued key, also inside `methods`, `computed` and `watch` | the component |
| `const C = defineComponent({...})` | the constant, and `method` as above | `C` |
| `const model = { load() {}, f: () => {} }`, also with `let` / `var` | the variable, and `method` for each function | `model` |
| `export default defineX(...)`, any other call | `function` if an argument is a function, else `constant`; named `default` | |

`require()` declarations are imports and give no symbol. When an `exports.x`,
`module.exports.x` or `window.x` assignment only names something the file
declares, that declaration becomes exported and no second symbol is made.
[Browser globals](#browser-globals) have one exception.

- Importers know a default export only as `default`, so the declaration is
  qualified `<module>.default` whatever its local name, and its members
  `<module>.default.<member>`. `Name` and `Owner` keep the local name, by which the
  [tools](../../tools/README.md) find it. An anonymous one is also named `default`.
- The component name is the file stem in PascalCase, for `.js` and `.ts` files too.
- `Exported` is true for `export` declarations and for names in `export { }`,
  `module.exports = ...`, `exports.x = name` and `window.x = name`. Methods
  follow their class or variable, except `#private` and `private` ones. The
  methods of an `export default {...}` are always exported.
- The signature is the declaration up to its body on one line, or the first line
  when there is no body.
- The doc is the JSDoc block or line comments directly above.

### Browser globals

A function that an inline HTML handler can reach has the metadata
`global: "true"`. The index binds `onclick="f()"` only to such functions. They
are the top-level functions of a classic script, and functions assigned to
`window.f` in any file. A function declared inside a wrapper is not one of them.

`window.f = g` moves the name. If the file declares a function `g`, also as
`const g = () => {}`, and no `f`,
the assignment becomes an exported global function `f` with one call to `g`. If
the file also declares an `f`, that `f` is no longer global. The last assignment
of the file wins.

### Example

File `src/components/todo-item.vue`:

```vue
<template>
  <div @click="go">{{ label }}</div>
</template>

<script>
import api from '../services/api';

export default {
  methods: {
    go() { this.stop(); api.fetch(); },
    stop: function () {},
  },
};
</script>
```

| Qualified name | Kind | Owner |
|----------------|------|-------|
| `src/components/todo-item.TodoItem` | `template` | |
| `src/components/todo-item.TodoItem.go` | `method` | `TodoItem` |
| `src/components/todo-item.TodoItem.stop` | `method` | `TodoItem` |
| `src/components/todo-item.default` | `function` | |

`go` calls `src/components/todo-item.TodoItem.stop` and
`src/services/api.default.fetch`. The template calls
`src/components/todo-item.TodoItem.go`.

## Relations extracted

| Source construct | Relation | Target qualified name |
|------------------|----------|-----------------------|
| `f()` | `call` | an import or a top-level name of the file |
| `ns.g()`, `a.b.c()` | `call` | the first segment through the imports; a local name only when it is a class or enum |
| `this.m()` in a method of a class, component or object literal | `call` | `<module>.<Owner>.m` |
| `window.f()` | `call` | as `f()`, or as `g()` after `window.f = g` |
| `new Foo()`, `<Comp />`, `<ns.Comp>` in JSX | `uses_type` | as a name; lowercase tags without a dot are skipped |
| A TypeScript type | `uses_type` | only a type that the file imports or defines; others give no relation |
| `extends`, on a class or an interface | `extends` | as a name, without generics |
| `class A implements I` | `implements` | as a name, without generics |

Types are read in parameters, return types and function bodies, in generic
arguments of calls (`useState<Plant[]>`), in the annotations of top-level
variables, and in the bodies of interfaces and type aliases.

In a file [parsed twice](#valid-code-the-grammars-refuse), the calls inside a
`@(...)` decorator belong to the method that follows it.

Calls in nested callbacks count toward the enclosing top-level function or
method. Calls in a top-level initializer (`const at = useTime(x)`) belong to
that constant. The values of an object literal are not walked, because its
methods own their calls.

For calls, a parameter or local variable shadows an import or top-level name of
the same name in the whole function, wherever it is declared. The same goes for
`new Foo()` and JSX tags. Type annotations ignore this and still point to the
import. A function or class declared inside the function is no symbol, so its
uses there are not recorded. There is no type
inference, so a call on a variable (`obj.m()`) has an empty target. The index may
still bind it by name.

### Vue templates

The relations of a `<template>` sit on the `template` symbol.

- Component tags give `uses_type`: PascalCase, dotted, or kebab-case with a dash
  (`<status-card>` is read as `StatusCard`). A dotted tag with a lowercase first
  part counts only when that part is an import. The component's own name, as in
  a recursive component, targets the `default` of the same file.
- Calls in `@event`, `v-on:`, `:prop`, `v-bind:`, `v-if`, `v-else-if`, `v-show`,
  `v-for`, `v-html`, `v-text` and `{{ }}` give `call`. A bare handler name
  (`@click="go"`) counts as a call too.
- Names resolve through the script blocks. A call may also resolve to an
  options-API method of the component.

A tag that no import explains has an empty target. This is the case of global
components (`<router-view>`) and of Nuxt auto-imports.
[tools](../../tools/README.md) lists those usages by component name.

## Known limitations visible in the code

### Not symbols

- Functions declared inside other functions, except in the wrappers of a classic
  script.
- Other class fields, and overload signatures of a class method. Overloads of a
  top-level function are all symbols.
- The members of `const K = class {...}`. `K` itself is a constant.
- Anything inside a TypeScript `namespace` or `declare module`.
- Names bound by a destructuring pattern.
- The value of `module.exports = function f() {}`, `= class {...}` or
  `= { run() {} }`. `module.exports = f` of a declared `f` works.
- `export default` of `{...} as const`, `{...} satisfies T`, `new Foo()` or an
  array. `export default Object.freeze({...})` gives only the constant `default`,
  without the methods.

### Not usages

- Calls in top-level expression statements, such as `describe()` and `it()` in a
  test, or calls written directly in the body of a wrapper. No symbol owns them.
  A file with nothing else has no symbols, so `rag_search` never returns it.
  Only `<script setup>` is an exception.
- Calls in a class `static { }` block or in a field initializer that is not a
  function.
- Types in class field annotations, type parameter constraints
  (`<X extends T>`) and the type arguments of `extends Base<T>`.
- A function passed as a value (`computed(getDefault)`), and decorators,
  except `@(...)` in a file parsed twice. `@task(function* () {...}) save;` gives
  neither a symbol for `save` nor the calls in the function.
- `super.m()` is recorded with an empty target. It is not resolved to the base
  class.

### Imports

- `require` is recognized only as `const x = require('y')` or with a
  destructuring pattern. `require('y').z` and dynamic `import()` bind nothing. A
  file whose only module syntax is a dynamic `import()` counts as a classic
  script, so its functions are marked `global`.
- After `const C = require('./c')`, `C` is the module, not the class it exports.
  `C.m()` and `new C()` keep the targets `<module>.m` and `<module>`, which match
  no symbol.
- CommonJS re-exports and `export * as ns` are not followed.
- The members of an object literal are followed one level (`A.b()`, not
  `A.b.c()`). They are not followed through a namespace import or `require`,
  inside the declaring file, for quoted or computed keys, for an object wrapped
  in `as const`, `satisfies` or `Object.freeze()`, or when the declaring module is
  a `.vue` file.
- The module of `types.d.ts` is `types.d`, while `import './types'` names
  `types`. The [index](../../index/README.md) links the two for top-level names,
  not for the members of a class.
- In the globs of a workspace, `{a,b}` is not expanded, and hidden, symlinked,
  `node_modules`, `vendor`, `target`, `build` and `dist` directories are not
  entered. The globs of one workspace read at most 20,000 directories, and those
  with `!` as many again. `.gitignore` is not applied here, so ignored directories
  count. Packages past the limit are not resolved.
- A package whose entry has another name in the source than in the build
  (`dist/index.js` from `src/main.ts`) resolves only when a field names the source.
  When the source has another `src/index.ts`, imports resolve to that one.
- `imports` of a `package.json` (`#internal`) and a package that imports itself
  outside a monorepo are not resolved.
- Package `extends` (`@tsconfig/node20`), an inherited `baseUrl` and the
  `references` of a tsconfig are not followed.
- Editing a barrel, or an object literal whose members are re-exported, does not
  re-parse the importers. Their targets stay stale until they change or are
  indexed again. The same happens when a new `lib.ts` appears beside an existing
  `lib/index.ts`.

### Vue

- A `.vue` file without `<script>` has no `default` symbol, so its tags and
  imports link to nothing. `rag_find_usages` reports 0 usages for it.
- Blocks are found by string search, and template expressions by regular
  expressions. The locals of `v-for` and slots are not known. Single-quoted
  attribute values, `v-model`, `v-slot` and an argument-less `v-bind` are
  skipped. HTML comments and string literals are blanked first, so a call inside
  `${...}` of a template literal is lost.

### Broken and very large files

- A `@(...)` decorator on a class member is not rewritten when no space or tab
  is before it, as at column 0.
- In a `.js` file, a class at column 0 with two `@(...)` on its own line,
  `@(x()) @(y()) class A {}`, is lost without an error. With the class on the
  next line it is found.
- A file with a `@(...)` decorator and a syntax error elsewhere keeps the first
  parse, with its losses.
- A broken file that keeps at least one symbol is indexed without an error, and
  the damaged declarations are missing. `class A { b() { if (x { } }` followed
  by a complete `function z() {}` gives only `z`.
- The bracket check does not recognize regex literals, so a `(` inside one counts
  as open.
- The parse time of the `javascript` grammar grows faster than the number of
  top-level statements. On 2026-12-24, on an i9-14900K, 20,000 declarations took
  2.6 s and 40,000, a file of 838 KiB, took 11.8 s. The timeout for a file of that
  size is 12 s, and one that reaches it counts as failed. The `typescript` grammar
  parsed 40,000 in 0.4 s.

### `window` assignments

- When the file also declares its own `f`, `onclick="f()"` links to nothing. A
  second `f` would share the qualified name of the declared one.

## Files

| File | Contents |
|------|----------|
| `javascript.go` | The analyzer: grammar choice, the second parse, the bracket check, Vue blocks and templates, wrappers, the two passes, specifier and name resolution. |
| `barrel.go` | Re-exports: reads an imported module with pass 1 only and maps a name to the module that declares it. |
| `alias.go` | Aliases: finds and reads the config, applies `paths` and the conventions. |
| `packages.go` | Packages of a monorepo: reads the workspace globs and the `package.json` files, maps a package name to its source. |

### Tests

| File | Covers |
|------|--------|
| `javascript_test.go` | Imports, exports, TypeScript, Vue scripts, aliases, re-exports |
| `packages_test.go` | Packages of a monorepo |
| `vue_template_test.go` | Relations of a Vue `<template>` |
| `decorator_test.go` | Parenthesised decorators on members and classes, `?.` before a digit |
| `browser_test.go` | Classic scripts, wrappers, `window.f` |
| `zz_verify_test.go` | Mixed cases: JSX, CommonJS, `defineComponent`, broken input, concurrency |
| `nul_test.go` | A raw NUL byte in the source |
| `root_test.go` | Config and module files outside the root are not read; a barrel rewritten within its mtime tick is seen, one that is not parsed is logged |
| `fifo_unix_test.go` | A `tsconfig.json` that is a FIFO is not read (Linux only) |

## Testing

```bash
go test ./parser/javascript/
```

No build tags or external services.

## See also

- [parser](../README.md): symbol model, qualified names, registry
- [web](../web/README.md): HTML documents that reference scripts
- [index](../../index/README.md): resolves targets across the workspace
