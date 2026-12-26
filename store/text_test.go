package store

import (
	"context"
	"database/sql"
	"testing"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/vecdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWords(t *testing.T) {
	for in, want := range map[string][]string{
		"getHTTPClient_v2":   {"get", "http", "client", "gethttpclient", "v", "2", "v2"},
		"delete the watches": {"delete", "the", "watches"},
		"$x->watches()":      {"x", "watches"},
		"SalveazăTot":        {"salvează", "tot", "salveazătot"},
		"delete Delete":      {"delete", "delete"},
		"配置 ->":              {"配置"},
		"->()":               nil,
	} {
		assert.Equal(t, want, Words(in), in)
	}
}

func textItem(id, qn, content string, kind parser.Kind) Item {
	return Item{Vector: []float32{1, 0}, Symbol: parser.Symbol{ID: id, Name: qn, QualifiedName: qn, Kind: kind, FilePath: "/w/" + id + ".php", Language: "php", Content: content}}
}

func TestSearchText(t *testing.T) {
	ctx := context.Background()
	for name, s := range map[string]Store{"memory": NewMemory(), "sqlite": NewSQLite(t.TempDir())} {
		t.Run(name, func(t *testing.T) {
			defer s.Close()
			_, err := s.SearchText(ctx, "c", "x", false, Filter{}, 5)
			assert.ErrorIs(t, err, ErrNotFound)
			_, err = s.EnsureCollection(ctx, "c", 2)
			require.NoError(t, err)
			require.NoError(t, s.Upsert(ctx, "c", []Item{
				textItem("a", "TrashCan.destroy", "$entity->watches()->delete();", parser.KindMethod),
				textItem("b", "TrashCan", "class", parser.KindClass),
				textItem("c", "User.watchAll", "nothing", parser.KindMethod),
			}))
			hits, err := s.SearchText(ctx, "c", "delete watches", false, Filter{}, 5)
			require.NoError(t, err)
			assert.Equal(t, []string{"a"}, ids(hits))
			hits, _ = s.SearchText(ctx, "c", "trash can", false, Filter{Kinds: []parser.Kind{parser.KindClass}}, 5)
			assert.Equal(t, []string{"b"}, ids(hits), "a name is found by its parts, the filter holds")
			hits, _ = s.SearchText(ctx, "c", "destroy watches user", true, Filter{}, 5)
			assert.Empty(t, hits, "all words asked, no symbol has them")
			hits, err = s.SearchText(ctx, "c", "->()", true, Filter{}, 5)
			require.NoError(t, err)
			assert.Empty(t, hits)
		})
	}
}

// EnsureCollection, which every index run calls, gives an index of an older
// release its text, without a new embedding.
func TestEnsureCollectionFillsTheTextOfAnOldIndex(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := NewSQLite(dir)
	defer s.Close()
	_, err := s.EnsureCollection(ctx, "c", 2)
	require.NoError(t, err)
	require.NoError(t, s.Upsert(ctx, "c", []Item{textItem("a", "TrashCan.destroy", "watches", parser.KindMethod)}))
	require.NoError(t, s.Close())
	db, err := sql.Open("sqlite", vecdb.New(dir).Path("c"))
	require.NoError(t, err)
	_, err = db.Exec(`DROP TRIGGER text_deleted; DROP TRIGGER text_replaced; DROP TABLE text`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	hits, err := s.SearchText(ctx, "c", "watches", false, Filter{}, 5)
	require.NoError(t, err)
	assert.Empty(t, hits, "not filled yet: no error")
	_, err = s.EnsureCollection(ctx, "c", 2)
	require.NoError(t, err)
	hits, err = s.SearchText(ctx, "c", "watches", false, Filter{}, 5)
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, ids(hits))
}
