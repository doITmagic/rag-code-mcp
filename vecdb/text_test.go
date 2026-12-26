package vecdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func texted(id, title, text string, fields map[string][]string) Point {
	p := pt(id, []float32{1, 0}, fields)
	p.Title, p.Text = title, text
	return p
}

func searchText(t *testing.T, d *DB, words []string, all bool, c Cond) []string {
	t.Helper()
	hits, err := d.SearchText(ctx, "c", words, all, c, 10)
	require.NoError(t, err)
	return ids(hits)
}

func TestSearchText(t *testing.T) {
	d := New(t.TempDir())
	defer d.Close()
	_, err := d.SearchText(ctx, "c", []string{"x"}, false, nil, 10)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = d.Ensure(ctx, "c", 2)
	require.NoError(t, err)
	require.NoError(t, d.Upsert(ctx, "c", []Point{
		texted("body", "other name", "delete the watches of a user", map[string][]string{"kind": {"method"}}),
		texted("title", "delete watches", "body", map[string][]string{"kind": {"function"}}),
		texted("one", "nothing", "delete a file", nil),
		texted("none", "nothing", "salvează", nil),
	}))

	assert.Equal(t, []string{"title", "body", "one"}, searchText(t, d, []string{"delete", "watches"}, false, nil), "the title weighs more, a rarer word too")
	assert.ElementsMatch(t, []string{"title", "body"}, searchText(t, d, []string{"delete", "watches"}, true, nil), "all: every word is there")
	assert.Equal(t, []string{"body"}, searchText(t, d, []string{"delete"}, false, Cond{{Field: "kind", Values: []string{"method"}}}))
	assert.Equal(t, []string{"none"}, searchText(t, d, []string{"salveaza"}, false, nil), "diacritics do not count")
	assert.Empty(t, searchText(t, d, nil, false, nil))
	assert.Empty(t, searchText(t, d, []string{`"`, "zz\x00", "OR", "NEAR("}, false, nil), "a word is never query syntax")
	hits, err := d.SearchText(ctx, "c", []string{"delete"}, false, nil, 1)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
	assert.NotEmpty(t, hits[0].Payload)

	// The text follows its point: replaced, deleted, dropped.
	require.NoError(t, d.Upsert(ctx, "c", []Point{texted("one", "nothing", "rename a file", nil)}))
	assert.NotContains(t, searchText(t, d, []string{"delete"}, false, nil), "one")
	assert.Equal(t, []string{"one"}, searchText(t, d, []string{"rename"}, false, nil))
	require.NoError(t, d.Delete(ctx, "c", Cond{{Field: "kind", Values: []string{"method"}}}))
	assert.Equal(t, []string{"title"}, searchText(t, d, []string{"watches"}, false, nil))
	_, err = d.Ensure(ctx, "c", 3)
	require.NoError(t, err)
	assert.Empty(t, searchText(t, d, []string{"rename", "watches"}, false, nil))
}

// An index written by a release without the text table, or one it writes to
// after this one did, gets the missing text from the payloads.
func TestFillText(t *testing.T) {
	d, c := seeded(t)
	db, err := d.conn(c, false)
	require.NoError(t, err)
	_, err = db.Exec(`DROP TRIGGER text_deleted; DROP TRIGGER text_replaced; DROP TABLE text`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	fromPayload := func(p []byte) (string, string) { return string(p), "" }
	require.NoError(t, d.FillText(ctx, c, fromPayload))
	assert.Equal(t, []string{"b"}, searchText(t, d, []string{"b"}, false, nil))

	// What the older release does to a point: no text statement of its own.
	db, err = d.conn(c, false)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE points SET payload='payload-new' WHERE id='b'; DELETE FROM points WHERE id='c'`)
	require.NoError(t, err)
	assert.Empty(t, searchText(t, d, []string{"b", "c"}, false, nil), "old text never stands for new content")
	calls := 0
	require.NoError(t, d.FillText(ctx, c, func(p []byte) (string, string) { calls++; return fromPayload(p) }))
	assert.Equal(t, 1, calls, "only the missing one")
	assert.Equal(t, []string{"b"}, searchText(t, d, []string{"new"}, false, nil))
	assert.ErrorIs(t, d.FillText(ctx, "none", fromPayload), ErrNotFound)
}
