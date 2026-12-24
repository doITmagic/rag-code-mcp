[RagCode](../../README.md) › [parser](../README.md) › php

# PHP and Blade Analyzer

The `php` package turns PHP files and Blade views into `parser.Symbol` values.
Besides the usual classes and functions, it recognizes Laravel routes and
WordPress hooks by the shape of the call that registers them.

PHP files are parsed with the tree-sitter `php` grammar. Blade views
(`.blade.php`) are scanned line by line with regular expressions. Both report
the language `php`.

Every name is resolved at parse time, through the namespace and the `use`
statements of the file. The analyzer reads no other file and keeps no state
between files.

## Where it sits

The analyzer registers itself from `init()`, and the binary imports it for that
effect in [`internal/app`](../../internal/app/README.md).
[`index`](../../index/README.md) and [`tools`](../../tools/README.md) call it
through `parser.Analyze`. The registry picks the longest matching extension, but
both extensions lead here, and `Analyze` itself separates Blade from PHP.

```mermaid
graph TD
    A[parser.File] --> B{.blade.php?}
    B -->|yes| BL[blade: line scanner<br/>template symbols + relations]
    B -->|no| P[ParseTree php]
    P --> W[walkTop: namespaces, use,<br/>declarations, top-level calls]
    W --> D[symbols + relations]
    W --> RC[rawCalls: plain and static calls]
    RC --> FW[frameworkSymbols:<br/>Laravel routes, WordPress hooks]
    D --> F[parser.Finalize]
    FW --> F
    BL --> F
```

Routes and hooks are built after the walk, because the prefix of a route comes
from the groups around it.

A file with syntax errors keeps the declarations that error recovery saved. If
it kept none, although a class or function keyword sits inside the broken part,
the result is an error (`syntax errors left no declaration`). The index then
counts the file as failed and not as empty. The timeout and the nesting limit of
[`ParseTree`](../README.md#tree-sitter-helpers-tsgo) are errors too.

## Qualified names

`Module` is the namespace with its backslashes. Owner and name are joined with
`.`, so `App\Http\Controllers\UserController::show` is stored as
`App\Http\Controllers.UserController.show`. `parser.Normalize` makes both
spellings compare equal. In the global namespace the module is `""`.

A `namespace X;` statement applies until the next one, and
`namespace X { ... }` applies to its block. Each namespace starts with an empty
import table.

### Import table

| Statement | Effect |
|-----------|--------|
| `use App\Models\User;` | class alias `User` -> `App\Models\User` |
| `use Illuminate\Http\Request as Req;` | class alias `Req` |
| `use App\Services\{Mailer, Logger as Log};` | one alias per clause |
| `use function App\Helpers\format_name;` | function alias |
| `use const App\Helpers\MAX_ITEMS;` | ignored, constants are never relation targets |

Resolution follows the rules of PHP for `\X`, `namespace\X`, `Sub\X` and plain
names. Two cases need attention:

- `self` and `static` are the enclosing class. `parent` resolves to nothing.
- Inside a namespace, a plain function call that is not imported gets an empty
  target. PHP falls back to the global function at runtime, so the namespace
  would be a guess. The index looks it up by name instead.

## Symbols extracted

| Construct | Kind | Owner | Exported |
|-----------|------|-------|----------|
| `class`, `trait`, `enum` | `class` | | yes |
| `interface` | `interface` | | yes |
| Method | `method` | the class | unless `private` or `protected` |
| Property, promoted constructor parameter | `variable`, named without `$` | the class | by its modifier |
| Class constant | `constant` | the class | by its modifier |
| Enum `case` | `constant` | the enum | yes |
| `function` at file level, also inside an `if` | `function` | | yes |
| `const X = ...` at file level | `constant` | | yes |
| `define('NAME', ...)` at file level | `constant` | | yes |
| `Route::get('/users', ...)` | `route` | the enclosing function or method | yes |
| `add_action('init', ...)`, `add_filter(...)` | `hook` | the enclosing function or method | yes |

- `define()` always creates a global constant in PHP, so its module is `""` even
  inside a namespace.
- The signature is the declaration header on one line, without attributes. The
  content keeps the attributes.
- The doc is the run of comments directly above, without comment markers.
- Anonymous classes are skipped, and so are the calls inside them.
- A class with a reserved name (`class Object extends Base`) is a syntax error
  for the grammar. The name and the base are recovered from the error node.

### Example

```php
<?php
namespace App\Http\Controllers;

use App\Models\User;

final class UserController extends Controller
{
    public static function show(int $id)
    {
        $user = User::find($id);
        $this->validate($id);
    }
}

Route::get('/users', [UserController::class, 'index']);
add_action('init', 'my_init');
```

| Qualified name | Kind | Owner |
|----------------|------|-------|
| `App\Http\Controllers.UserController` | `class` | |
| `App\Http\Controllers.UserController.show` | `method` | `UserController` |
| `App\Http\Controllers./users` | `route` | |
| `App\Http\Controllers.init` | `hook` | |

`UserController` extends `App\Http\Controllers.Controller`. `show` calls
`App\Models.User.find` and `App\Http\Controllers.UserController.validate`. The
route calls `App\Http\Controllers.UserController.index`.

## Relations extracted

| Source construct | Relation | Target |
|------------------|----------|--------|
| `extends`, `implements` | `extends`, `implements` | the class |
| `use TraitA;` in a class | `uses_type` | the trait |
| `new Foo()` | `uses_type` | the class; `new $cls` is skipped |
| Types of parameters, return values and properties, also nullable and union | `uses_type` | each class; scalars, `self`, `static` and `parent` are skipped |
| `Foo::class` in a function body or in a property's default value | `uses_type` | the class; `self`, `static` and `parent` are skipped |
| `Foo::bar()`, `self::bar()`, `static::bar()` | `call` | `<class>.bar`; empty for `parent::bar()` |
| `$this->m()` | `call` | `<namespace>.<Owner>.m`; for an inherited `m` the index looks one level up, in the declared parents, interfaces and traits |
| `$x->m()` | `call` | `<class>.m` when the [receiver's class](#receiver-types) is known, else empty |
| `fn()` | `call` | the function, see [Import table](#import-table) |
| `route('users.index')` | `imports`, besides the `call` | `route:users.index`; the index finds the route with that `name` in its metadata |
| `view('users.show')` | `imports`, besides the `call` | `users.show`, the qualified name of `resources/views/users/show.blade.php` |

Calls in closures and arrow functions count toward the enclosing function or
method. Dynamic calls (`$fn()`) are skipped.

### Receiver types

The class of a receiver comes only from what the code declares:

- a parameter or property declared with one class (`Request $r`, `?Mailer $m`),
  including promoted constructor parameters;
- a property that the constructor assigns from such a parameter
  (`$this->repo = $repo`);
- a local variable, when every assignment to it in the function is `new` of the
  same class;
- `app(Foo::class)`.

Everything else is unknown: union types, untyped parameters, a local set from a
call, a `foreach` or `catch` variable. If the declared class is outside the
workspace (`Illuminate\Http\Request`), the call stays unresolved and does not
fall back to a workspace method of the same name.

A closure has its own scope. Its parameters shadow outer variables, typed or
not. It sees the properties of `$this` and what it lists in `use (...)`. An
arrow function sees every outer variable. A local captured by reference
(`use (&$x)`) loses its type, because the closure may replace it.

### Laravel names in calls

- `route()`, `to_route()`, `redirect()->route()`, `URL::route()` and
  `Redirect::route()` name a route. `$request->route('id')` does not, because it reads a
  parameter.
- `view()` and `View::make()` name a view. In a class method,
  `->view('x')` and `->markdown('x')` do so on any receiver, because Mailables,
  `MailMessage` and `response()` all use them. Package views (`mail::message`)
  are skipped.
- If the file imports another `route`, `to_route` or `view`
  with `use function`, that function is not taken for the Laravel one.
- `$this->hasMany('App\Post')` and the other relation methods give
  a `uses_type` to a model named by a string. For `hasOneThrough` and
  `hasManyThrough` the second model counts too.
- Class names written as strings in a `$listen` property give
  `uses_type`. Only strings with a `\` count.

All of these need a plain string literal. A class name in a string is read as
fully qualified, as PHP does, and `'App\\User'` equals `'App\User'`.

## Framework handling

The shape of the call is the only evidence. There is no check that the project
uses Laravel or WordPress.

| Framework | Call | Metadata |
|-----------|------|----------|
| Laravel | `Route::` with `get`, `post`, `put`, `patch`, `delete`, `options`, `any`, `match`, `resource`, `apiResource`, `view` or `redirect` | `framework=laravel`, `method=<call name>`, and `name=<route name>` when it has one |
| WordPress | `add_action`, `add_filter` | `framework=wordpress`, `kind=action` or `filter` |

The receiver must be written `Route` or resolve to
`Illuminate\Support\Facades\Route`. Route attributes may stand between it and any
verb except `view` and `redirect`: `Route::middleware('auth')->get('/x', ...)`. The symbol is named by the first argument,
or by the second for `Route::match`. That argument must be a plain string
literal: `add_action($tag, 'cb')` gives no symbol, so a callback name never ends
up as the name of a hook.

The owner is the name of the enclosing function or method, without the class.
`add_action('init', ...)` in `function free_fn()` is `<namespace>.free_fn.init`.

### Route groups and handlers

A route takes the prefix, controller namespace, name prefix and controller of
the groups around it. Both the array form (`Route::group(['prefix' => 'admin'],
fn)`) and the fluent form (`Route::prefix('admin')->group(fn)`) are read, also
when nested. A group is not a symbol. Attributes chained before the verb, as in
`Route::prefix('admin')->get(...)`, count as a group around that route.

The name of the symbol is the path Laravel registers. Slashes around each part
are trimmed, the parts are joined with `/`, and a leading `/` is added. In the
`admin` group, `Route::get('users', ...)` and `Route::get('/users', ...)` are
both `/admin/users`.

The route name in the metadata comes from `'as' => 'x'` and from `->name('x')`
anywhere in the chain. As in Laravel, each `->name()` appends:
`->name('users.')->name('index')` is `users.index`. The name prefixes of the
groups go in front. `as('admin.')` is the same as `name('admin.')`.

The argument after the URI links the route to its handler:

| Handler | Relation | Target |
|---------|----------|--------|
| `[C::class, 'm']`, `['App\Http\C', 'm']` | `call` | the class, `.m` |
| `'C@m'` | `call` | `<group namespaces>\C`, `.m` |
| `'m'` inside a `Route::controller(C::class)` group | `call` | the class of the innermost such group, `.m` |
| `C::class` or `'C'`: an invokable controller, `resource`, `apiResource` | `uses_type` | the class |
| `Route::view('/about', 'pages.about')` | `imports` | the view |

Any of the controller forms may sit under `'uses'` in an action array. Closures
and `Route::redirect` give no relation.

The target of `'C@m'` lacks the application's own controller namespace
(`App\Http\Controllers`), which is set in another file. The index therefore
matches it as a suffix. If neither that controller nor its declared parents and
traits have the method, the handler stays unresolved and never links to another
controller's method. A leading `\` makes the name fully qualified.

## Blade views

The file is one `template` symbol, named after the file without `.blade.php`. Its
module is the dotted directory below the last `views` folder of the path, so
`resources/views/users/show.blade.php` is `users.show`. That is the name Laravel
uses, and it is why a view reference resolves exactly. Outside any `views`
folder the module is `""`.

Each `@section('x')`, `@component('x')` and `@livewire('x')` is another
`template` symbol, owned by the view. A section or component lasts until its
closing directive (`@endsection`, `@endcomponent`, `@stop`, `@show`, `@append`,
`@overwrite`). `@section('x', 'v')` and `@livewire` are one line.

All relations sit on the file symbol:

| In the view | Relations |
|-------------|-----------|
| `@extends`, `@include`, `@includeIf`, `@each`, `@component` | `imports` the view |
| `route('x')`, `to_route('x')` | `imports` `route:x`, as in PHP code |
| `<x-forms.input>` | `imports` `components.forms.input`; `uses_type` `App\View\Components\Forms\Input` |
| `@livewire('likes')`, `<livewire:likes>` | `imports` `livewire.likes`; `uses_type` `App\Livewire\Likes` |

The class names follow the conventions of Laravel and Livewire 3. `-` and `_`
split words, so `post_list` is `PostList`. `<x-slot>`, `<x-dynamic-component>`
and package components (`<x-mail::button>`) give nothing.

Directives inside `{{-- --}}` comments are ignored. The content of the symbols
keeps the comments.

## Known limitations visible in the code

### Usages that are not recorded

- File-level code, because a relation needs a symbol that owns it. This covers
  calls and `new X()` in template files or at the end of a class file, `X::class`
  in `config/*.php`, and the body of a top-level closure such as
  `add_action('plugins_loaded', function () { new Health_Check(); })`.
- Attributes, `instanceof`, `catch` types, class constants (`Foo::BAR`), static
  properties (`Foo::$x`), the types of closure parameters, and `Foo::class` in
  the value of a class constant. Default values of a function's or method's
  parameters are not read either.
- Class names in strings, apart from the Laravel cases above.
- WordPress callbacks, in any form (`array($this, 'm')`, `'fn'`).
- A static call to a member inherited from outside the workspace
  (`Authority::all()` on an Eloquent model) is not a usage of the class.

### Names and types

- Functions and classes declared inside a function or method body are not
  symbols. Neither is a `define()` there.
- PHP ignores the case of namespaces, classes, functions and methods. The
  analyzer does not: `app\Core` and `App\Core` are two modules.
- A parameter reassigned in the body keeps its declared class. A local set
  through a reference argument (`preg_match($p, $s, $m)`) is not seen as
  assigned.
- When an interface and a trait of the class both declare `m`, `$this->m()` is
  ambiguous and links to neither, although the trait has the implementation.
- After a syntax error, later declarations may be missing or end up in the wrong
  place. In `class A { function b() { if (x { } }` followed by
  `function ok() {}`, `ok` becomes a method of `A`.

### Laravel and WordPress

- A route registered on a variable, `$router->get(...)`, is not found. Neither are
  `Route::resources`, `singleton` and `fallback`.
- What a provider wraps around `routes/*.php` (prefix, namespace, controller) is
  in another file and is not added.
- The routes and names that `resource` and `apiResource` generate are not stored.
  `route('photos.index')` links to nothing, and only the controller class gets a
  usage, not its actions.
- Two routes with one name, such as a GET and a POST `contact`, are both stored.
  With the same URI in the same file, `route('contact')` links to one of them.
  Otherwise it is ambiguous.
- In a controller group, an invokable controller written as a plain string is
  read as a method name.
- `do_action` and `apply_filters` give no hook symbol.

### Blade

- PHP code in a view (`{{ Foo::bar() }}`, `@php`) is not analyzed, except for
  `route()` and `to_route()`.
- `@includeWhen`, `@includeUnless` and `@includeFirst` are not read. A directive
  whose name argument is on the next line is missed.
- A closing directive ends the innermost open block, whatever its kind.
- Components are linked to classes by convention only. One registered elsewhere
  (`Blade::component(...)`, `App\Http\Livewire` of Livewire 2, a package) is not
  linked to its class. One whose class renders another view is linked to
  `components.<name>` anyway.

## Files

| File | Contents |
|------|----------|
| `php.go` | The analyzer: the walk, imports and name resolution, declarations, receiver types, call relations. |
| `framework.go` | Routes, hooks, route groups and handlers. |
| `blade.go` | The Blade scanner and the rule for a view's module. |

### Tests

| File | Covers |
|------|--------|
| `php_test.go` | Symbols and relations of plain PHP, broken input, concurrency |
| `laravel_test.go` | Routes, class strings, view and route references, receiver types |
| `blade_test.go` | Blade views |
| `zz_verify_test.go` | Mixed cases: name resolution, WordPress code, several namespaces in a file, a routes file |

## Testing

```bash
go test ./parser/php/
```

No build tags or external services.

## See also

- [parser](../README.md): symbol model, `Normalize`, registry
- [index](../../index/README.md): resolves targets across the workspace
- Other analyzers: [javascript](../javascript/README.md), [web](../web/README.md)
