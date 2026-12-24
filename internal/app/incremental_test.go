package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/embed"
	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/stretchr/testify/require"
)

// An index kept up to date by random edits holds the same points, relations
// and vectors as one built from scratch on the same files. The files are some
// of this module's own Go sources and the seed is fixed; RAGCODE_DIFF_REPO
// names another git repository (its files are copied, never changed) and
// RAGCODE_DIFF_SEED another seed.
func TestIncrementalEqualsFull(t *testing.T) {
	repo, prefixes, rounds, maxSize := os.Getenv("RAGCODE_DIFF_REPO"), []string{""}, 12, 256<<10
	if repo == "" { // small files, few rounds: the parsers are some 15 times slower under -race
		repo, prefixes, rounds, maxSize = filepath.Join("..", ".."), []string{"store/", "vecdb/", "embed/", "go.mod"}, 6, 8<<10
	}
	out, err := exec.Command("git", "-C", repo, "ls-files", "-z").Output()
	if err != nil {
		t.Skip("not a git checkout")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	var files []string
	for _, rel := range strings.Split(strings.Trim(string(out), "\x00"), "\x00") {
		for _, p := range prefixes {
			if data, err := os.ReadFile(filepath.Join(repo, rel)); err == nil && strings.HasPrefix(rel, p) && len(data) <= maxSize {
				dst := filepath.Join(root, filepath.FromSlash(rel))
				if parser.ForFile(dst) != nil {
					if _, err := parser.Analyze(parser.File{Path: dst, Root: root, Source: data}); err != nil {
						break
					}
				}
				require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
				require.NoError(t, os.WriteFile(dst, data, 0o644))
				files = append(files, dst)
				break
			}
		}
	}
	require.NotEmpty(t, files)
	seed := int64(1)
	if s := os.Getenv("RAGCODE_DIFF_SEED"); s != "" {
		_, err := fmt.Sscan(s, &seed)
		require.NoError(t, err)
	}
	rnd := rand.New(rand.NewSource(seed))

	ctx := context.Background()
	home, live := t.TempDir(), store.NewMemory()
	emb := &countEmbedder{}
	run := func(home string, st store.Store, em embed.Embedder, changed, deleted []string) index.Status {
		t.Setenv("RAGCODE_HOME", home)
		s, err := index.Run(ctx, index.Options{Root: root, Collection: "c", Store: st, Embedder: em, Files: changed, Deleted: deleted})
		require.NoError(t, err)
		require.Zero(t, s.Failed)
		return s
	}
	run(home, live, emb, nil, nil)
	first := emb.texts
	tick := time.Now().Add(-time.Hour).Truncate(time.Second)
	write := func(f string, data string) {
		require.NoError(t, os.WriteFile(f, []byte(data), 0o644))
		tick = tick.Add(time.Second) // every edit has an mtime of its own
		require.NoError(t, os.Chtimes(f, tick, tick))
	}
	read := func(f string) []string {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		return strings.Split(string(data), "\n")
	}
	for round := range rounds {
		var changed, deleted, what []string
		for range 1 + rnd.Intn(4) {
			i := rnd.Intn(len(files))
			f := files[i]
			if _, err := os.Stat(f); err != nil {
				continue // deleted in this round
			}
			lines := read(f)
			op := rnd.Intn(5)
			what = append(what, fmt.Sprintf("%d %s", op, strings.TrimPrefix(f, root)))
			switch op {
			case 0: // everything moves down
				write(f, "\n"+strings.Join(lines, "\n"))
				changed = append(changed, f)
			case 1: // a block of lines goes
				a := rnd.Intn(len(lines))
				b := min(len(lines), a+1+rnd.Intn(40))
				cut := strings.Join(append(lines[:a:a], lines[b:]...), "\n")
				if _, err := parser.Analyze(parser.File{Path: f, Root: root, Source: []byte(cut)}); err != nil {
					continue // a file that does not parse keeps its last symbols, which a new index cannot have
				}
				write(f, cut)
				changed = append(changed, f)
			case 2: // the file goes
				require.NoError(t, os.Remove(f))
				deleted = append(deleted, f)
				files = append(files[:i], files[i+1:]...)
			case 3: // a copy under another name: every symbol has a twin elsewhere
				g := filepath.Join(filepath.Dir(f), fmt.Sprintf("copy%d_%s", round, filepath.Base(f)))
				write(g, strings.Join(lines, "\n"))
				changed, files = append(changed, g), append(files, g)
			case 4: // moved to another directory
				g := filepath.Join(filepath.Dir(files[rnd.Intn(len(files))]), fmt.Sprintf("moved%d_%s", round, filepath.Base(f)))
				require.NoError(t, os.Rename(f, g))
				deleted, changed = append(deleted, f), append(changed, g)
				files[i] = g
			}
		}
		if len(changed)+len(deleted) == 0 {
			continue
		}
		project := slices.ContainsFunc(append(slices.Clone(changed), deleted...), func(f string) bool { return index.ProjectLanguage(filepath.Base(f)) != "" })
		if round%3 == 2 || project { // a full walk, as after a branch switch or an edited go.mod
			changed, deleted = nil, nil
		}
		run(home, live, emb, changed, deleted)

		fresh := store.NewMemory()
		run(t.TempDir(), fresh, &countEmbedder{}, nil, nil)
		want, got := points(t, ctx, fresh), points(t, ctx, live)
		diffs := 0
		for id, w := range want {
			if g, ok := got[id]; !ok || !reflect.DeepEqual(g, w) {
				if diffs++; diffs <= 3 {
					t.Errorf("round %d (%s): point differs\n full        %s\n incremental %s", round, strings.Join(what, ", "), brief(w), brief(g))
				}
			}
		}
		for id, g := range got {
			if _, ok := want[id]; !ok {
				if diffs++; diffs <= 3 {
					t.Errorf("round %d (%s): only in the incremental index: %s", round, strings.Join(what, ", "), brief(g))
				}
			}
		}
		if diffs > 0 {
			t.Fatalf("round %d: %d of %d points differ", round, diffs, len(want))
		}
	}
	t.Logf("%d files, %d texts embedded at first, %d in all the edits", len(files), first, emb.texts-first)
}

// A new module line in go.mod renames every package, also those whose files did
// not change: an edited caller must find them under the new import path, and
// nothing is parsed again when only a requirement changes.
func TestModuleRename(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	tick := time.Now().Add(-time.Hour).Truncate(time.Second)
	write := func(rel, data string) {
		f := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, []byte(data), 0o644))
		tick = tick.Add(time.Second)
		require.NoError(t, os.Chtimes(f, tick, tick))
	}
	st := store.NewMemory()
	run := func() index.Status {
		s, err := index.Run(context.Background(), index.Options{Root: root, Collection: "c", Store: st, Embedder: &embed.Fake{}})
		require.NoError(t, err)
		return s
	}
	link := func() (string, bool) {
		hits, err := st.Scroll(context.Background(), "c", store.Filter{Name: "Use"}, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		r := hits[0].Symbol.Relations[0]
		to, err := st.Scroll(context.Background(), "c", store.Filter{IDs: []string{r.TargetID}}, 1)
		require.NoError(t, err)
		return r.TargetQualifiedName, r.TargetID != "" && len(to) == 1 && to[0].Symbol.QualifiedName == r.TargetQualifiedName
	}
	write("a/a.go", "package a\n\nfunc Leaf() {}\n")
	write("b/b.go", "package b\n\nimport \"x.org/old/a\"\n\nfunc Use() { a.Leaf() }\n")
	write("web/tsconfig.json", "{}\n")
	run() // no go.mod yet
	write("go.mod", "module x.org/old\n")
	run()
	name, ok := link()
	require.Equal(t, "x.org/old/a.Leaf", name)
	require.True(t, ok, "a go.mod added later")

	write("go.mod", "module x.org/old\n\nrequire x.org/dep v1.0.0\n")
	require.Zero(t, run().Total, "a requirement changes no name")

	write("go.mod", "module x.org/new\n")
	write("b/b.go", "package b\n\nimport \"x.org/new/a\"\n\nfunc Use() { a.Leaf() }\n")
	run()
	name, ok = link()
	require.Equal(t, "x.org/new/a.Leaf", name)
	require.True(t, ok, "the unchanged package under its new import path")
}

// A package of a JavaScript monorepo that gets another name or entry point
// moves the imports of files nobody edited, also those that reach it through
// a re-export; a new version or dependency parses nothing again.
func TestPackageEntryChange(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	tick := time.Now().Add(-time.Hour).Truncate(time.Second)
	write := func(rel, data string) {
		f := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, []byte(data), 0o644))
		tick = tick.Add(time.Second)
		require.NoError(t, os.Chtimes(f, tick, tick))
	}
	st := store.NewMemory()
	run := func() index.Status {
		s, err := index.Run(context.Background(), index.Options{Root: root, Collection: "c", Store: st, Embedder: &embed.Fake{}})
		require.NoError(t, err)
		return s
	}
	links := func() string {
		hits, err := st.Scroll(context.Background(), "c", store.Filter{Name: "use"}, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		r := hits[0].Symbol.Relations[0]
		return r.TargetQualifiedName + " " + r.Resolution
	}
	write("package.json", `{"workspaces": ["packages/*"]}`)
	write("packages/lib/package.json", `{"name": "lib", "main": "src/one.js"}`)
	write("packages/lib/src/one.js", "export function f() {}\n")
	write("packages/lib/src/two.js", "export function f() {}\n")
	write("packages/mid/package.json", `{"name": "mid"}`)
	write("packages/mid/index.js", "export { f } from 'lib';\n")
	write("app/use.js", "import { f } from 'mid';\nexport function use() { f(); }\n")
	run()
	require.Equal(t, "packages/lib/src/one.f exact", links())

	write("packages/lib/package.json", `{"name": "lib", "version": "2.0.0", "main": "src/one.js", "dependencies": {"x": "1"}}`)
	require.LessOrEqual(t, run().Total, 1, "a version and a dependency move no import")

	write("packages/lib/package.json", `{"name": "lib", "main": "src/two.js"}`)
	run()
	require.Equal(t, "packages/lib/src/two.f exact", links())

	write("packages/lib/package.json", `{"name": "other", "main": "src/two.js"}`)
	run()
	require.Equal(t, "lib.f ", links())
}

type countEmbedder struct {
	embed.Fake
	texts int
}

func (c *countEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	c.texts += len(texts)
	return c.Fake.Embed(ctx, texts)
}

func points(t *testing.T, ctx context.Context, st store.Store) map[string]store.Item {
	t.Helper()
	out := map[string]store.Item{}
	var f store.Filter
	for {
		hits, err := st.Scroll(ctx, "c", f, store.MaxScroll)
		require.NoError(t, err)
		for _, h := range hits {
			if _, ok := out[h.Symbol.ID]; ok {
				continue
			}
			items, err := st.ByFile(ctx, "c", h.Symbol.FilePath)
			require.NoError(t, err)
			for _, it := range items {
				out[it.Symbol.ID] = it
			}
		}
		if len(hits) < store.MaxScroll {
			return out
		}
		f.AfterID = hits[len(hits)-1].Symbol.ID
	}
}

func brief(it store.Item) string {
	s := it.Symbol
	s.Content, s.Doc = "", ""
	data, _ := json.Marshal(s)
	return fmt.Sprintf("%s vector %v", data, it.Vector)
}
