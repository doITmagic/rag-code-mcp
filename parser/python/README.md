[RagCode](../../README.md) › [parser](../README.md) › python

# Python Analyzer

The `python` package turns one Python source or stub file into `parser.Symbol`
values: functions, classes, methods and module-level assignments, with their
calls and base classes.

It reads the syntax tree of the file through tree-sitter and has no type
information. Call targets are resolved through the file's own imports and
module-level names. When neither explains a receiver, the relation keeps its short
name and an empty `TargetQualifiedName`.

## Where it sits

- `init()` registers the analyzer for `.py` and `.pyi` files under the language
  name `python`. The binary imports the package from
  [`internal/app`](../../internal/app/README.md).
- [`index`](../../index/README.md) calls it through `parser.Analyze`, and so does
  [`tools`](../../tools/README.md) when it parses a file live.
- Besides the source it is given, it reads the `__init__.py` files of the packages
  that the file imports from.

## Module names

Qualified names start with the dotted module path, relative to the workspace root.

| File (root `/ws`) | Module |
|-------------------|--------|
| `/ws/pkg/mod.py` | `pkg.mod` |
| `/ws/src/pkg/mod.py` | `src.pkg.mod` |
| `/ws/pkg/__init__.py` | `pkg` |
| `/ws/__init__.py` | empty |
| `/ws/top.pyi` | `top` |
| a file outside the root, or no root | the file name without extension |

In a `src/` layout the module has the `src.` prefix, while the code imports
`pkg.mod`. The [index](../../index/README.md#6-resolve) matches the two by suffix.

## How a file is analyzed

```mermaid
graph TD
    A[parser.File] --> B[ParseTree python]
    B --> C[scan: import table +<br/>module-level def/class names]
    C --> D[collect: module body,<br/>then each class body]
    D --> E[calls per symbol]
    E --> F[resolveDotted / resolveMethod]
    F --> G[canonical: follow<br/>__init__.py re-exports]
    G --> H[parser.Finalize]
```

`scan` runs first so that a call can name a function defined further down. It
reads the top-level statements, and also the imports inside a module-level `if`,
`try` or `with` block, such as `if TYPE_CHECKING:`. When two imports bind the same
name, the later one wins.

A call belongs to the symbol whose body contains it. Calls in nested functions,
lambdas and comprehensions count toward the enclosing function. Calls in a class
body outside its methods, such as `Field(default_factory=lambda: guids.new())`,
count toward the class.

An `import` inside a function or class body resolves the calls of that body only,
wherever it stands in it.

### Import table

| Statement | Local name | Maps to |
|-----------|-----------|---------|
| `import os.path` | `os` | `os` |
| `import a.b as c` | `c` | `a.b` |
| `from x.y import z` | `z` | `x.y.z` |
| `from x.y import w as v` | `v` | `x.y.w` |
| `from . import sib` (in `pkg/sub/mod.py`) | `sib` | `pkg.sub.sib` |
| `from ..up import far` (in `pkg/sub/mod.py`) | `far` | `pkg.up.far` |
| `from .k import *` | | not recorded |

A relative import climbs one level less from an `__init__.py`, because the module
name of that file is already the package.

## Symbols extracted

| Construct | Kind | Owner |
|-----------|------|-------|
| `def` / `async def` at module level | `function` | |
| `def` in a class body | `method` | dotted class path, e.g. `Outer.Inner` |
| `class` at module level or in a class body | `class` | path of the enclosing class, if any |
| `NAME = ...` or `a, b = ...` at module level | `constant` for UPPER_SNAKE names, else `variable` | |

- **Signature** is the header up to its colon, on one line:
  `async def fetch(url: str, *args, timeout=2, **kw) -> str`. For an assignment it
  is the text before the first `=`.
- **Doc** is the dedented docstring. Assignments have none.
- **Decorators** are in `Metadata["decorators"]`, comma separated and without `@`.
  The lines and the content of the symbol include them.
- **Exported** is false for names that start with `_`.

### Example

File `/ws/pkg/sub/mod.py`:

```python
from x.y import z

class Base(z):
    """Base class."""
    def _m(self):
        self.n()
        Base.q()

def helper():
    z()
```

| Qualified name | Kind | Exported | Relations |
|----------------|------|----------|-----------|
| `pkg.sub.mod.Base` | `class` | yes | `extends` `x.y.z` |
| `pkg.sub.mod.Base._m` | `method` | no | `call` `pkg.sub.mod.Base.n`, `call` `pkg.sub.mod.Base.q` |
| `pkg.sub.mod.helper` | `function` | yes | `call` `x.y.z` |

## Relations extracted

| Source construct | Relation | Target |
|------------------|----------|--------|
| `f()`, `mod.f()`, `a.b.f()` | `call` | first segment through the import table, then the module-level names; otherwise empty |
| `self.m()`, `cls.m()` | `call` | `<module>.<Owner>.m`, empty outside a method |
| `super().m()` | `call` | empty; `super()` itself is not recorded |
| `obj.m()` on an unknown name, `self.x.m()`, `f().m()` | `call` | empty |
| `class C(Base, pkg.Other, Generic[T])` | `extends` | same as for a call; `Generic[T]` counts as `Generic`, keyword arguments are skipped |
| `class C(six.with_metaclass(Meta, Base))` | `extends` | that of `Base`; any other call as a base gives no relation |

The calls on the right-hand side of a module-level assignment belong to its first
target. In `a, b = f()` that is `a`.

A parameter or local hides an import or module-level name. After
`def clean(remove):` the call `remove()` has an empty target. A `def` or `class`
nested in a function hides them too. It is not a symbol, so a call to it is not
recorded.

### `__init__.py` re-exports

When a name goes through a package whose `__init__.py` imports it from a
submodule, the target is rewritten to the place where the symbol is defined:

```
app/models/__init__.py:  from .user import User
call site:               from app.models import User; User.find()
target:                  app.models.user.User.find   (not app.models.User.find)
```

The analyzer looks for the package under the workspace root, then under each
directory on the way down to the analyzed file, and last under `<root>/src`. The
middle step serves monorepo subprojects. The last one serves `tests/` and
`examples/`, which import a `src/` package from outside `src/`. Up to nine
re-exports in a row are followed.

Only a regular file of at most 1 MiB (`parser.MaxSource`) whose real path is inside the root is read.
An `__init__.py` that is a symlink, or that sits behind a symlinked directory
leading out of the workspace, counts as absent.

The parsed import table of an `__init__.py` is cached for the whole process, keyed
by root and path, and dropped when its mtime or size changes. A file read within
2 s of its mtime is not cached (`parser.Racy`), because a same-size write in the
same timestamp tick would go unseen.

## Known limitations visible in the code

Symbols:

- Only direct statements of a module or class body become symbols. A `def`,
  `class` or assignment inside an `if`, `try`, `with`, `for`, `while` or `match`
  block gives none, for example a fallback under `except ImportError:`.
- Functions and classes nested in a function, and class-level assignments, are
  not symbols. The bases of such a class are not recorded either.
- `a = b = 1` gives a symbol for `a` only. `[a, b] = ...` gives none.
- A file with syntax errors keeps the symbols that survived, without an error.
  Those after the break may be missing. If none survived and the broken part holds
  a `class` or `def`, the file is reported as failed
  (`syntax errors left no declaration`) instead of being indexed as empty.

Calls that are not recorded:

- module-level calls outside an assignment, such as `main()` in an
  `if __name__ == "__main__":` block
- calls in decorators (`@pytest.mark.parametrize(..., f())`), in parameter
  defaults (`def f(x=make())`) and in the list of base classes
- calls whose callee is a subscript or another call:
  `ConfigAttribute[bool]()`, the outer call of `f()()`

Uses that are not recorded: annotations (`-> NullSession`), classes named as values
(`cls = NullSession`, `pytest.raises(E)`), and decorators as uses of the function
they name.

Targets:

- There is no type inference, so `obj.method()` on a local has an empty target.
  A call through `super()` is not resolved to the parent class.
- `from m import *` is ignored, both in the file and in an `__init__.py` it goes
  through. Names it brings in stay unresolved.
- Editing, renaming or removing an `__init__.py` does not parse again the files
  that import through it. Their targets stay as they were until those files change
  or are indexed again.
- A local name hides an import in the whole function, not only after its
  assignment (`shortcut:` in `locals`). `self` and `cls` are exempt.
- In a class body, a method does not hide a module-level function of the same
  name. A class-level call after it gets the module-level symbol as its target.
- A stdlib call can be linked to project code by name. If some project symbol ends
  in `.json`, `json.dumps()` may bind to the only project function called `dumps`.
  The link is always marked `by_name`. When the symbol is added later, the link can
  be missing until the caller is indexed again (see the
  [index](../../index/README.md#known-limitations)).

## Files

All the code is in `python.go`.

### Tests

| File | Covers |
|------|--------|
| `python_test.go` | Symbols, call targets, base classes, module names and re-exports. |
| `zz_verify_test.go` | A second fixture with every import form, `.pyi` files and malformed input. |
| `broken_class_test.go` | A class cut off mid-edit: its methods must not come out as functions. |
| `empty_name_test.go` | Malformed assignments must not give a symbol without a name. |

## Testing

```bash
go test ./parser/python/
```

No build tags or external services.

## See also

- [parser](../README.md): the symbol model, qualified names and the registry
- [index](../../index/README.md): resolves targets across the workspace
- Other analyzers: [golang](../golang/README.md), [javascript](../javascript/README.md)
