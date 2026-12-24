package tools

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A line range of a binary file over 8 MiB returns no lines: the NUL byte in
// its first 8 KiB is seen although the file is streamed, not loaded.
func TestReadFileLargeBinaryRange(t *testing.T) {
	v := newEnv(t, false, nil)

	binPath := filepath.Join(v.root, "firmware.bin")
	f, err := os.Create(binPath)
	require.NoError(t, err)
	_, err = f.Write([]byte("\x7fELF\x00\x00\x00binary-header\nreadable line two\nreadable line three\n"))
	require.NoError(t, err)
	chunk := bytes.Repeat([]byte("a"), 64<<10)
	chunk[len(chunk)-1] = '\n'
	for range 130 { // > 8 MiB total
		_, err = f.Write(chunk)
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())

	r, res := v.call(t, "rag_read_file_context", map[string]any{
		"workspace_root": v.root,
		"file_path":      "firmware.bin",
		"start_line":     2,
		"end_line":       3,
	})
	require.False(t, res.IsError, r.Message)

	var out struct {
		Lines string `json:"lines"`
	}
	data(t, r, &out)
	assert.Empty(t, out.Lines, "binary file (NUL in first 8 KiB) must return no lines")
	assert.Contains(t, r.Message, "the file is binary; its content is not returned")
}

// The class of a 372 KB component file is most of the file, and a file of 900
// symbols has an outline of 200 KB: the client refuses an answer that large.
func TestReadFileLargeAnswerIsCut(t *testing.T) {
	v := newEnv(t, false, nil)
	var body, many strings.Builder
	body.WriteString("func Big\n")
	for i := 2; i <= 5000; i++ {
		fmt.Fprintf(&body, "  call m/pkg.Line%04d\n", i)
	}
	for i := range 900 {
		fmt.Fprintf(&many, "func Name%04d\n", i)
	}
	require.NoError(t, os.WriteFile(filepath.Join(v.root, "big.fk"), []byte(body.String()), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(v.root, "many.fk"), []byte(many.String()), 0o644))
	var out struct {
		Symbols []SymbolContext `json:"symbols"`
		Outline []Outline       `json:"outline"`
		More    []string        `json:"more_symbols"`
	}

	r, res := v.call(t, "rag_read_file_context", map[string]any{"workspace_root": v.root, "file_path": "big.fk", "symbol": "Big"})
	require.False(t, res.IsError, r.Message)
	data(t, r, &out)
	require.Len(t, out.Symbols, 1)
	lines := strings.Split(out.Symbols[0].Content, "\n")
	assert.Less(t, len(out.Symbols[0].Content), contentBudget+200)
	assert.Contains(t, lines[len(lines)-2], fmt.Sprintf("Line%04d", len(lines)-1))
	assert.Contains(t, lines[len(lines)-1], fmt.Sprintf("pass start_line %d and end_line", len(lines)), "the first line left out")

	r, res = v.call(t, "rag_read_file_context", map[string]any{"workspace_root": v.root, "file_path": "many.fk"})
	require.False(t, res.IsError, r.Message)
	data(t, r, &out)
	assert.Greater(t, len(out.Outline), 50)
	require.Len(t, out.More, 900-len(out.Outline), "every symbol is in the answer")
	assert.Contains(t, r.Message, fmt.Sprintf("%d are in outline, %d in more_symbols", len(out.Outline), len(out.More)))
	assert.Less(t, len(res.Content[0].(*mcp.TextContent).Text), contentBudget+120*30)
	line, name, _ := strings.Cut(out.More[len(out.More)-1], " ")
	assert.Equal(t, "900", line)
	r, res = v.call(t, "rag_read_file_context", map[string]any{"workspace_root": v.root, "file_path": "many.fk", "symbol": name})
	require.False(t, res.IsError, r.Message)
	data(t, r, &out)
	require.Len(t, out.Symbols, 1)
	assert.Equal(t, 900, out.Symbols[0].StartLine)

	r, _ = v.call(t, "rag_read_file_context", map[string]any{"workspace_root": v.root, "file_path": "pkg/a.fk"})
	assert.Empty(t, r.Message)
}

// The names of a cut outline drop the package they share, and still work as
// the symbol input. With too many symbols even for names the message says
// where the list ends.
func TestCutOutline(t *testing.T) {
	rows := func(n int, name func(i int) string) []Outline {
		o := make([]Outline, n)
		for i := range o {
			o[i] = Outline{Name: "Copy", QualifiedName: name(i), StartLine: i + 1, Signature: strings.Repeat("s", 100)}
		}
		return o
	}
	for _, name := range []func(i int) string{
		func(i int) string { return fmt.Sprintf("example.com/m/pkg.T%d.Copy", i) },
		func(i int) string { return fmt.Sprintf(`App\Models\User.m%d`, i) },
		func(i int) string { return fmt.Sprintf("web.GET /api/v1.2/u%d", i) },
	} {
		in := rows(400, name)
		whole, more, _ := cutOutline(in)
		require.Len(t, more, 400-len(whole))
		assert.NotEmpty(t, whole)
		for i, m := range more {
			_, short, _ := strings.Cut(m, " ")
			assert.True(t, parser.MatchQualified(in[len(whole)+i].QualifiedName, short), m)
		}
	}
	in := rows(400, func(i int) string { return fmt.Sprintf("example.com/m/pkg.T%d.Copy", i) })
	_, more, _ := cutOutline(in)
	assert.Equal(t, "400 T399.Copy", more[len(more)-1])

	in = rows(9000, func(i int) string { return fmt.Sprintf("example.com/m/pkg.C%d", i) })
	whole, more, msg := cutOutline(in)
	assert.Empty(t, whole)
	assert.Greater(t, len(more), 2000)
	assert.Contains(t, msg, fmt.Sprintf("The other %d, from line %d on", 9000-len(more), len(more)+1))

	whole, more, msg = cutOutline(in[:100])
	assert.Len(t, whole, 100)
	assert.Empty(t, more)
	assert.Empty(t, msg)
}
