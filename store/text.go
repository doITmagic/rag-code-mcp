package store

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
)

// Words splits text into the lower-case words the text search compares: a name
// gives its parts and, when it has several, the whole ("getUser" is get, user
// and getuser), so both a description and a name find it.
func Words(s string) []string {
	var out []string
	for _, run := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.Is(unicode.Mn, r) }) {
		rs := []rune(run)
		from := 0
		for i := 1; i < len(rs); i++ {
			digit := unicode.IsDigit(rs[i])
			switch {
			case digit != unicode.IsDigit(rs[i-1]):
			case unicode.IsUpper(rs[i]) && !unicode.IsUpper(rs[i-1]) && !digit: // get|User
			case unicode.IsUpper(rs[i]) && i+1 < len(rs) && unicode.IsLower(rs[i+1]): // HTTP|Client
			default:
				continue
			}
			out = append(out, strings.ToLower(string(rs[from:i])))
			from = i
		}
		out = append(out, strings.ToLower(string(rs[from:])))
		if from > 0 {
			out = append(out, strings.ToLower(run))
		}
	}
	return out
}

// queryWords is Words without repeats.
func queryWords(q string) []string {
	var out []string
	for _, w := range Words(q) {
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// text is what SearchText finds s by. The path tells a symbol's subject as
// often as its name does.
func text(s *parser.Symbol) (title, body string) {
	return strings.Join(Words(s.QualifiedName+" "+s.FilePath), " "), strings.Join(Words(s.Signature+" "+s.Doc+" "+s.Content), " ")
}

func (s *SQLite) SearchText(ctx context.Context, collection, query string, all bool, f Filter, limit int) ([]Hit, error) {
	hs, err := s.db.SearchText(ctx, collection, queryWords(query), all, cond(f), limit)
	if err != nil {
		return nil, mapErr(err)
	}
	return toHits(hs)
}

// fillText adds the words an index of an older release lacks.
func (s *SQLite) fillText(ctx context.Context, name string) error {
	return s.db.FillText(ctx, name, func(payload []byte) (string, string) {
		var sym parser.Symbol
		if json.Unmarshal(payload, &sym) != nil {
			return "", "" // a search that meets the point reports it
		}
		return text(&sym)
	})
}

// SearchText of the in-memory store counts the words found, twice in the
// title: enough for tests, no BM25.
func (m *Memory) SearchText(ctx context.Context, collection, query string, all bool, f Filter, limit int) ([]Hit, error) {
	hits, err := m.matching(ctx, collection, f)
	if err != nil {
		return nil, err
	}
	words := queryWords(query)
	kept := hits[:0]
	for _, h := range hits {
		title, body := text(&h.Symbol)
		inTitle, inBody, n := strings.Fields(title), strings.Fields(body), 0
		for _, w := range words {
			t, b := slices.Contains(inTitle, w), slices.Contains(inBody, w)
			if t {
				h.Score += 2
			}
			if b {
				h.Score++
			}
			if t || b {
				n++
			}
		}
		if n > 0 && (!all || n == len(words)) {
			kept = append(kept, h)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Score > kept[j].Score })
	return kept[:max(0, min(limit, len(kept)))], nil
}
