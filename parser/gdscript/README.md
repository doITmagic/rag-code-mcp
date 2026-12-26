[RagCode](../../README.md) › [parser](../README.md) › gdscript

# GDScript and Godot Scene Analyzer

This package indexes Godot projects. A `.gd` script gives its class,
functions, signals, variables, constants, enums and inner classes. A `.tscn`
scene gives one symbol per node, with the script attached to it and its signal
connections.

Scripts are parsed with tree-sitter, scenes with a small line scanner. The
Godot 3 forms of `export`, `onready`, `connect()` and `ExtResource` work next
to those of Godot 4.

## Where it sits

The package registers itself from `init()`, and
[`internal/app`](../../internal/app/README.md) imports it. The language is
`gdscript`, for `.gd` and `.tscn`.

Besides the source it is given, the analyzer looks on disk for a
`project.godot` file in the directories above. It checks only that the file
exists.

## Module names

`Module` is the resource path of the file, without extension. A script and the
scene next to it therefore share a module.

| File (root `/ws`) | Module |
|-------------------|--------|
| `/ws/actors/player.gd` | `res://actors/player` |
| `/ws/main.tscn` | `res://main` |
| a file outside the root, or no root | `res://<stem>` |

Modules count from the workspace root, but Godot counts `res://` from the
folder of `project.godot`. When the project is in a subfolder, the analyzer
adds that folder to every `res://` path it reads. With
`/ws/game/project.godot`, the path `res://main.gd` names the module
`res://game/main`. This keeps the names of two projects in one workspace apart.

If you add or remove a `project.godot`, only files parsed afterwards see it.
The others keep their old targets until they change or the index is recreated
(`rag_index_workspace` with `mode=recreate` and `force=true`).

A relative path (`"../base.gd"`) starts from the directory of the file that
contains it. A `uid://` path cannot be mapped and gives an empty target.

## Scripts (`.gd`)

### Symbols extracted

| Construct | Kind | Metadata |
|-----------|------|----------|
| `class_name Player` | `class` | |
| `extends X` without a `class_name` | `class`, named after the file | |
| `func f()`, `func _init()` in the script | `function` | |
| `func f()` in an inner class | `method` | |
| `class Inner extends Node:` | `class` | `gd=inner` |
| `signal died(reason)` | `variable` | `gd=signal` |
| `var x` | `variable` | `export=true`, `onready=true` |
| `const MAX = 5` | `constant` | |
| `enum State { IDLE, RUN }` | one `constant` | `gd=enum` |
| `enum { A, B }` | one `constant` per value | `gd=enum` |

The owner of a script's members is its `class_name`. Without one the owner is
empty, also when the class symbol is named after the file. Members of an inner
class are owned by that class. The inner class itself has no owner, so its name
does not show the class around it.

`Doc` is the block of `##` or `#` comments right above a member. Annotations
may stand between the two. Any `@export` annotation sets `export=true`, except
`@export_group`, `@export_subgroup` and `@export_category`, which only arrange
the editor. Names that start with `_` are not exported.

### Example

File `/ws/actors/player.gd`:

```gdscript
## A player.
class_name Player extends CharacterBody2D

@export var speed: float = 100.0
signal died(reason)

func move(delta: float) -> void:
	helper()
	died.connect(_on_died)
	died.emit()

func helper():
	pass

func _on_died():
	pass
```

| Qualified name | Kind | Owner |
|----------------|------|-------|
| `res://actors/player.Player` | `class` | |
| `res://actors/player.Player.speed` | `variable` | `Player` |
| `res://actors/player.Player.died` | `variable` | `Player` |
| `res://actors/player.Player.move` | `function` | `Player` |
| `res://actors/player.Player.helper` | `function` | `Player` |
| `res://actors/player.Player._on_died` | `function` | `Player` |

`Player` extends `CharacterBody2D`, with an empty target. `move` has a call to
each of `helper`, `_on_died` and `died`, all with their full qualified name. It
also has a call to `connect` and one to `emit`, with an empty target.

### Relations extracted

| Source | Relation | Target qualified name |
|--------|----------|-----------------------|
| `extends "res://x/y.gd"` | `extends` | the module `res://x/y` |
| `extends Node`, `extends ClassName` | `extends` | empty, it may be an engine class |
| `f()`, `self.f()` | `call` | the member `f` of this class, else empty |
| `super.f()`, or `super()` inside `f` | `call` to `f` | `<Base>.f` when the base is a class name, empty for a path |
| `obj.f()`, `$Node.f()` | `call` | empty |
| `died.emit()`, `emit_signal("died")` | `call` to `died` | the signal `died` of this class |
| `sig.connect(handler)`, `connect("sig", handler)` | `call` to `handler` | the member `handler` of this class |
| `connect("sig", target, "handler")` (Godot 3) | `call` to `handler` | the same, only when the target is `self` |

A member counts only if the same class body declares it as a function or a
signal. An inner class does not see the members of the script around it. For an
undeclared signal, `died.emit()` gives no call to `died`, and `emit_signal`
gives one with an empty target.

Calls are read from function bodies and from the inline `set` and `get` bodies
of a property. Those of a property belong to the variable. The same call twice
on one line is recorded once.

An empty target is not the end. The indexer then looks for the short name, and
links it as `unique` when the workspace has one candidate. That is how
`extends ClassName` and `obj.f()` can still find their symbol. See
[parser](../README.md#relations) for what `unique` means.

## Scenes (`.tscn`)

The scanner splits the file at its `[...]` lines. `[ext_resource]` sections
give a table from id to path, each `[node]` becomes a `scene` symbol, and each
`[connection]` becomes a call.

| Field | Value |
|-------|-------|
| Name | the node's `name` |
| Owner | path of the parent, with the root name (`Main`, `Main/Hud`), empty for the root |
| Signature | the node `type` |
| Metadata | `type`, `parent`, and `instance` with the path of an instanced scene |
| Content | the lines of the section, at most 8 KiB |

`script` is the only property the scanner reads. A node that has it gets a
`uses_type` relation to the module of that script. A connection is a `call` on
its `from` node to its `method`. The target is `<script module>.<method>` when
the `to` node has a script, else empty.

The content is capped because an embedded resource, such as a mesh, can be one
line of several megabytes. A scene gives at most 500 nodes. When there are more,
the last one carries `truncated=true`.

### Example

```ini
[ext_resource type="Script" path="res://actors/player.gd" id="1_p"]

[node name="Main" type="Node2D"]
script = ExtResource("1_p")

[node name="Body" type="CharacterBody2D" parent="."]

[connection signal="body_entered" from="Body" to="." method="_on_body"]
```

For `/ws/levels/main.tscn`:

| Qualified name | Relation |
|----------------|----------|
| `res://levels/main.Main` | `uses_type` to `res://actors/player` |
| `res://levels/main.Main.Body` | `call` to `res://actors/player._on_body` |

## Known limitations visible in the code

These are not recorded as usages:

- Calls in the initial value of a variable (`var x = compute()`).
- The class in `ClassName.new()` and in type annotations
  (`var x: Gamepiece`).
- A function passed as a value (`sort_custom(Battler.sort)`,
  `f.call_deferred()`, `sig.connect(f.bind(x))`) or named as an accessor
  (`set = _set_b`).
- A signal in `await sig`, or one connected or emitted through another object
  (`Events.done.emit()`).
- The base scene of an instanced or inherited node. It is only metadata.
- An autoload name from `project.godot`. The script keeps its own name.

Links that fail:

- A scene connection to a script with a `class_name` stays unresolved. The
  target is `res://x/y.method`, but the symbol is `res://x/y.Player.method`.
- A relation that names a script by path (`extends "res://x.gd"`, an attached
  script) goes to the class of the script. A script with neither `class_name` nor
  `extends` has no class symbol, so the link stays unresolved.

A script broken by a syntax error keeps the symbols tree-sitter recovered. If
there are none, the file is reported as failed.

## Files

| File | Contents |
|------|----------|
| `gdscript.go` | Registration, module names, the search for `project.godot`. |
| `script.go` | The `.gd` analyzer. |
| `scene.go` | The `.tscn` scanner. |

`gdscript_test.go` covers scripts and scenes. `zz_verify_test.go` holds the edge
cases, such as CRLF scenes and large files. The linking of these relations is
tested in `index/gdscript_test.go`.

## Testing

```bash
go test ./parser/gdscript/
```

No build tags or external services.

## See also

- [parser](../README.md): symbol model, qualified names, registry
- [index](../../index/README.md): resolves targets across the workspace
