package index

import (
	"testing"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	_ "github.com/doITmagic/rag-code-mcp/v2/parser/gdscript"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// extends "res://x.gd" names a script, not a symbol: it resolves to the
// script's class, whether declared by class_name or named after the file.
func TestResolveGDScriptPathExtends(t *testing.T) {
	e := newEnv(t)
	e.write(t, "project.godot", "")
	base := e.write(t, "actors/base.gd", "class_name BaseEnemy\nextends Node\n\nfunc hit():\n\tpass\n")
	plain := e.write(t, "actors/plain.gd", "extends Node\n\nfunc a():\n\tpass\n")
	orc := e.write(t, "actors/orc.gd", "extends \"res://actors/base.gd\"\n\nfunc b():\n\tpass\n")
	gob := e.write(t, "actors/gob.gd", "extends \"res://actors/plain.gd\"\n\nfunc c():\n\tpass\n")

	extends := func(t *testing.T, path, class string) parser.Relation {
		t.Helper()
		rels := e.symbols(t, path)[class].Relations
		require.Len(t, rels, 1)
		require.Equal(t, parser.RelExtends, rels[0].Kind)
		return rels[0]
	}
	check := func(t *testing.T) {
		assert.Equal(t, e.symbols(t, base)["BaseEnemy"].ID, extends(t, orc, "orc").TargetID)
		assert.Equal(t, e.symbols(t, plain)["plain"].ID, extends(t, gob, "gob").TargetID)
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	t.Run("full run", check)

	// Only the subclasses are re-parsed: the bases come from the store.
	e.write(t, "actors/orc.gd", "extends \"res://actors/base.gd\"\n\nfunc b2():\n\tpass\n")
	e.write(t, "actors/gob.gd", "extends \"res://actors/plain.gd\"\n\nfunc c2():\n\tpass\n")
	_, err = e.run(t, func(o *Options) { o.Files = []string{orc, gob} })
	require.NoError(t, err)
	t.Run("incremental run", check)
}

// super.run() in a class_name hierarchy names <Base>.run with the short class
// name; run is defined two levels up, in the base's own base, which is
// declared by name only (extends Cutscene).
func TestResolveGDScriptSuperThroughClassNameBases(t *testing.T) {
	e := newEnv(t)
	e.write(t, "project.godot", "")
	cut := e.write(t, "cutscene.gd", "class_name Cutscene extends Node\n\nfunc run():\n\tpass\n")
	e.write(t, "trigger.gd", "class_name BaseTrigger extends Cutscene\n\nfunc _ready():\n\tpass\n")
	src := "class_name Pickup extends BaseTrigger\n\nfunc _go():\n\tsuper.run()\n"
	pick := e.write(t, "pickup.gd", src)
	check := func(t *testing.T) {
		t.Helper()
		rels := e.symbols(t, pick)["_go"].Relations
		require.Len(t, rels, 1)
		require.Equal(t, "BaseTrigger.run", rels[0].TargetQualifiedName)
		assert.Equal(t, e.symbols(t, cut)["run"].ID, rels[0].TargetID)
		assert.Equal(t, parser.ResolutionExact, rels[0].Resolution)
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	t.Run("full run", check)

	// Only pickup.gd is re-parsed: BaseTrigger is in the store and brings its
	// stored bases, so run resolves exactly, as in the full run.
	e.write(t, "pickup.gd", src+"\n")
	_, err = e.run(t, func(o *Options) { o.Files = []string{pick} })
	require.NoError(t, err)
	t.Run("files run", check)
}

// A scene node's attached script (script = ExtResource(...)) is a use of the
// script's class, as extends "res://x.gd" is.
func TestResolveGDScriptSceneScript(t *testing.T) {
	e := newEnv(t)
	e.write(t, "project.godot", "")
	plain := e.write(t, "actors/plain.gd", "extends Node\n\nfunc a():\n\tpass\n")
	scene := e.write(t, "main.tscn", "[gd_scene load_steps=2 format=3]\n\n[ext_resource type=\"Script\" path=\"res://actors/plain.gd\" id=\"1_a\"]\n\n[node name=\"Map\" type=\"Node2D\"]\nscript = ExtResource(\"1_a\")\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)
	var got []string
	for _, s := range e.symbols(t, scene) {
		for _, r := range s.Relations {
			if r.Kind == parser.RelUsesType {
				got = append(got, r.TargetID)
			}
		}
	}
	assert.Equal(t, []string{e.symbols(t, plain)["plain"].ID}, got)
}

// A script added in a later incremental run re-resolves the unchanged files
// that name it by path, an extends "res://..." and a scene node's attached
// script, as a full run would: they name its module, not its class.
func TestResolveGDScriptPathReferrersOfAddedScript(t *testing.T) {
	e := newEnv(t)
	hero := e.write(t, "hero.gd", "extends \"res://actors/player.gd\"\nfunc act():\n\tpass\n")
	scene := e.write(t, "level.tscn", "[gd_scene load_steps=2 format=3]\n[ext_resource type=\"Script\" path=\"res://actors/player.gd\" id=\"1\"]\n[node name=\"Root\" type=\"Node\"]\nscript = ExtResource(\"1\")\n")
	_, err := e.run(t, nil)
	require.NoError(t, err)

	player := e.write(t, "actors/player.gd", "class_name Player\nextends Node\n")
	_, err = e.run(t, nil)
	require.NoError(t, err)
	id := e.symbols(t, player)["Player"].ID
	require.NotEmpty(t, id)

	rels := e.symbols(t, hero)["hero"].Relations
	require.Len(t, rels, 1)
	assert.Equal(t, parser.ResolutionExact, rels[0].Resolution)
	assert.Equal(t, id, rels[0].TargetID, "extends")
	rels = e.symbols(t, scene)["Root"].Relations
	require.Len(t, rels, 1)
	assert.Equal(t, id, rels[0].TargetID, "scene script")
}

// An inner class is not what a script's path names: it neither makes the
// link to the script's own class ambiguous nor takes it.
func TestResolveGDScriptPathIgnoresInnerClasses(t *testing.T) {
	e := newEnv(t)
	e.write(t, "project.godot", "")
	player := e.write(t, "actors/player.gd", "class_name Player extends Node\n\nclass Inner extends Node:\n\tvar v = 1\n")
	e.write(t, "actors/bare.gd", "class Only extends Node:\n\tvar v = 1\n")
	orc := e.write(t, "actors/orc.gd", "extends \"res://actors/player.gd\"\n")
	gob := e.write(t, "actors/gob.gd", "extends \"res://actors/bare.gd\"\n")
	check := func(t *testing.T) {
		r := e.symbols(t, orc)["orc"].Relations[0]
		assert.Equal(t, e.symbols(t, player)["Player"].ID, r.TargetID)
		assert.Equal(t, parser.ResolutionExact, r.Resolution)
		assert.Empty(t, e.symbols(t, gob)["gob"].Relations[0].TargetID)
	}
	_, err := e.run(t, nil)
	require.NoError(t, err)
	t.Run("full run", check)

	e.write(t, "actors/orc.gd", "extends \"res://actors/player.gd\"\n\nfunc a():\n\tpass\n")
	_, err = e.run(t, func(o *Options) { o.Files = []string{orc} })
	require.NoError(t, err)
	t.Run("files run", check)
}
