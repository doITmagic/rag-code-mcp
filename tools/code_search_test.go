package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A query written as code finds the symbols that hold that very text first,
// whatever the spaces, the narrowest symbol before those around it.
func TestSearchExactCode(t *testing.T) {
	v := newEnv(t, true, nil)
	addFile(t, v, "pkg/w.fk", "func Wide\n  call entity->watches()->delete();\n  call a.other\n  call a.more\nfunc Clean\n  call entity->watches()->delete( );\nfunc Near\n  call watches.delete\n  call entity.watches\n")
	for _, q := range []string{"watches()->delete()", "->watches() -> delete()", `watches\(\)->.*delete`} {
		_, hits := searchFor(t, v, q, nil)
		require.GreaterOrEqual(t, len(hits), 2, q)
		assert.Equal(t, "m/pkg.Clean", hits[0].QualifiedName, q)
		assert.Equal(t, "m/pkg.Wide", hits[1].QualifiedName, q)
		assert.Equal(t, "code", hits[0].Match, q)
		for _, h := range hits[2:] {
			assert.NotEqual(t, "code", h.Match, "%s: %s does not hold the text", q, h.QualifiedName)
		}
	}
	// No such text: the other two searches answer as for a description.
	_, hits := searchFor(t, v, "watches()->purge()", nil)
	for _, h := range hits {
		assert.NotEqual(t, "code", h.Match)
	}
	_, hits = searchFor(t, v, "watches delete entity", nil)
	for _, h := range hits {
		assert.NotEqual(t, "code", h.Match, "plain words are not code")
	}
}

// The parts of a pattern stand on one line in this order, as grep has it.
func TestSearchCodePattern(t *testing.T) {
	v := newEnv(t, true, nil)
	addFile(t, v, "pkg/w.fk", "func Apart\n  call x.def\n  call y.saveAll\nfunc Swapped\n  call saveAll(def)\nfunc Line\n  call def.x(saveAll)\n  call more.lines\n")
	for _, q := range []string{"def.*saveAll", `def\..*\(saveAll\)`} {
		_, hits := searchFor(t, v, q, nil)
		var code []string
		for _, h := range hits {
			if h.Match == "code" {
				code = append(code, h.QualifiedName)
			}
		}
		assert.Equal(t, []string{"m/pkg.Line"}, code, q)
	}
	assert.Nil(t, codePieces("a.*b"), "nothing long enough to look for")
	assert.Nil(t, codePieces("the delete of watches"))
}
