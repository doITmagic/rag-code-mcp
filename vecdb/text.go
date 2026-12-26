package vecdb

import (
	"context"
	"strings"
)

// textSchema is the word index of the points, by pk. It keeps no copy of the
// text (contentless), only which words are where. The triggers drop the words of
// a point that is deleted or replaced, also when a release that does not know
// the table writes the file; FillText then adds what is missing.
const textSchema = `
CREATE VIRTUAL TABLE IF NOT EXISTS text USING fts5(title, body, content='', contentless_delete=1);
CREATE TRIGGER IF NOT EXISTS text_deleted AFTER DELETE ON points BEGIN DELETE FROM text WHERE rowid = old.pk; END;
CREATE TRIGGER IF NOT EXISTS text_replaced AFTER UPDATE ON points BEGIN DELETE FROM text WHERE rowid = old.pk; END;
`

const (
	insertText = "INSERT INTO text(rowid, title, body) VALUES(?, ?, ?)"
	maxWords   = 64 // of one query: SQLite limits how deep an expression goes
	fillBatch  = 200
)

// SearchText returns the limit points matching c that hold any of words, or
// every one with all, best first by BM25 (a rare word and a word of the title
// weigh more), ties by ID. Score is higher for a better hit and compares only
// within one answer. Upper case and diacritics do not count.
func (d *DB) SearchText(ctx context.Context, coll string, words []string, all bool, c Cond, limit int) ([]Hit, error) {
	if limit <= 0 {
		return nil, ctx.Err()
	}
	tx, _, err := d.readTx(ctx, coll)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	quoted := make([]string, 0, min(len(words), maxWords))
	for _, w := range words[:min(len(words), maxWords)] {
		// Quoted, a word is never query syntax; a NUL would end the query.
		quoted = append(quoted, `"`+strings.NewReplacer(`"`, `""`, "\x00", " ").Replace(w)+`"`)
	}
	if len(quoted) == 0 {
		return nil, nil
	}
	op := " OR "
	if all {
		op = " AND "
	}
	w, args := c.where()
	// The payloads are read for the winners only, not for every match.
	query := "SELECT id, payload, -score FROM (SELECT points.pk AS hit, bm25(text, 8, 1) AS score FROM text JOIN points ON points.pk = text.rowid WHERE text MATCH ? AND " +
		w + " ORDER BY score, points.id LIMIT ?) JOIN points ON points.pk = hit ORDER BY score, id"
	args = append(append([]any{strings.Join(quoted, op)}, args...), limit)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, d.wrap(coll, err)
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		var h Hit
		var score float64
		if err := rows.Scan(&h.ID, &h.Payload, &score); err != nil {
			return nil, d.wrap(coll, err)
		}
		h.Score = float32(score)
		hits = append(hits, h)
	}
	return hits, d.wrap(coll, rows.Err())
}

// FillText adds the words of the points that have none, written by a release
// without SearchText; text gives them from a payload. It works in short
// transactions, so other writers do not wait, and an interrupted one goes on at
// the next call. With nothing missing it only compares two keys per point.
func (d *DB) FillText(ctx context.Context, coll string, text func(payload []byte) (title, body string)) error {
	db, _, err := d.open(ctx, coll)
	if err != nil {
		return err
	}
	type row struct {
		pk      int64
		payload []byte
	}
	batch := func(after int64) (last int64, err error) {
		// One write transaction: a point read here cannot change before its words are in.
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		rows, err := tx.QueryContext(ctx, "SELECT pk, payload FROM points WHERE pk > ? AND NOT EXISTS (SELECT 1 FROM text_docsize WHERE id = pk) ORDER BY pk LIMIT ?", after, fillBatch)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		var found []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.pk, &r.payload); err != nil {
				return 0, err
			}
			found = append(found, r)
		}
		if err := rows.Err(); err != nil || len(found) == 0 {
			return 0, err
		}
		for _, r := range found {
			title, body := text(r.payload)
			if _, err := tx.ExecContext(ctx, insertText, r.pk, title, body); err != nil {
				return 0, err
			}
		}
		return found[len(found)-1].pk, tx.Commit()
	}
	for last := int64(-1); ; {
		if last, err = batch(last); err != nil || last == 0 {
			return d.wrap(coll, err)
		}
	}
}
