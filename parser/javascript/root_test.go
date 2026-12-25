package javascript

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// symlink makes link point to target, skipping the test where the OS refuses
// (Windows without the symlink privilege).
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
}

// callTarget analyzes file (root-relative) in ws and returns the
// TargetQualifiedName of the single relation of symbol fn.
func callTarget(t *testing.T, ws, file, src, fn string) string {
	t.Helper()
	p := filepath.Join(ws, file)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(src), 0o644))
	syms, err := analyzer{}.Analyze(parser.File{Path: p, Root: ws, Source: []byte(src), Language: "javascript"})
	require.NoError(t, err)
	run := find(t, syms, fn)
	require.Len(t, run.Relations, 1)
	return run.Relations[0].TargetQualifiedName
}

// A re-exporting module or a tsconfig reached through `..` or a symlinked
// directory that leads out of the workspace root is treated as absent: no
// name written there reaches the index. Symlinks and parent-directory
// "extends" that stay inside the root keep working.
func TestProjectFilesOutsideRootNotRead(t *testing.T) {
	setup := func(t *testing.T) (ws, outside string) {
		base := t.TempDir()
		ws, outside = filepath.Join(base, "ws"), filepath.Join(base, "outside")
		require.NoError(t, os.MkdirAll(ws, 0o755))
		require.NoError(t, os.MkdirAll(outside, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(outside, "barrel.ts"), []byte("export { hiddenVaultKey as pub } from './private_vault';\n"), 0o644))
		return ws, outside
	}
	call := "export function run() { pub(); }\n"

	t.Run("barrel through ..", func(t *testing.T) {
		ws, _ := setup(t)
		got := callTarget(t, ws, "src/app.ts", "import { pub } from '../../outside/barrel';\n"+call, "src/app.run")
		assert.Equal(t, "../outside/barrel.pub", got)
	})

	t.Run("barrel through a symlinked directory", func(t *testing.T) {
		ws, outside := setup(t)
		symlink(t, outside, filepath.Join(ws, "linked"))
		got := callTarget(t, ws, "app.ts", "import { pub } from './linked/barrel';\n"+call, "app.run")
		assert.Equal(t, "linked/barrel.pub", got)
	})

	t.Run("barrel through a symlink inside the root", func(t *testing.T) {
		ws, _ := setup(t)
		require.NoError(t, os.MkdirAll(filepath.Join(ws, "lib"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "lib", "barrel.ts"), []byte("export * from './impl';\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "lib", "impl.ts"), []byte("export function pub() {}\n"), 0o644))
		symlink(t, filepath.Join(ws, "lib"), filepath.Join(ws, "linked"))
		got := callTarget(t, ws, "app.ts", "import { pub } from './linked/barrel';\n"+call, "app.run")
		assert.Equal(t, "linked/impl.pub", got)
	})

	t.Run("tsconfig extends through a symlinked directory", func(t *testing.T) {
		ws, outside := setup(t)
		require.NoError(t, os.MkdirAll(filepath.Join(ws, "real"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "real", "auth.ts"), []byte("export function pub() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(outside, "base.json"), []byte(`{"compilerOptions":{"baseUrl":"..","paths":{"@outside-secret/*":["./real/*"]}}}`), 0o644))
		symlink(t, outside, filepath.Join(ws, "linked"))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "tsconfig.json"), []byte(`{"extends":"./linked/base.json"}`), 0o644))
		got := callTarget(t, ws, "app.ts", "import { pub } from '@outside-secret/auth';\n"+call, "app.run")
		assert.Equal(t, "@outside-secret/auth.pub", got)
	})

	t.Run("tsconfig extends a parent directory inside the root", func(t *testing.T) {
		ws, _ := setup(t)
		require.NoError(t, os.MkdirAll(filepath.Join(ws, "real"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "real", "auth.ts"), []byte("export function pub() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "tsconfig.base.json"), []byte(`{"compilerOptions":{"paths":{"@/*":["./*"]}}}`), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(ws, "packages", "web"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "packages", "web", "tsconfig.json"), []byte(`{"extends":"../../tsconfig.base.json"}`), 0o644))
		got := callTarget(t, ws, "packages/web/app.ts", "import { pub } from '@/real/auth';\n"+call, "packages/web/app.run")
		assert.Equal(t, "real/auth.pub", got)
	})
}

// A re-exporting module rewritten with the same size and mtime within two
// seconds of its read (coarse timestamps, cp -p) is read again: a racy mtime
// is not cached.
func TestBarrelRacyRewriteSeen(t *testing.T) {
	ws := t.TempDir()
	barrel := filepath.Join(ws, "barrel.ts")
	now := time.Now().Truncate(time.Second) // whole seconds: ecryptfs drops the rest of a Chtimes
	write := func(src string) {
		require.NoError(t, os.WriteFile(barrel, []byte(src), 0o644))
		require.NoError(t, os.Chtimes(barrel, now, now))
	}
	call := "import { pub } from './barrel';\nexport function run() { pub(); }\n"
	write("export { aaa as pub } from './impl';\n")
	assert.Equal(t, "impl.aaa", callTarget(t, ws, "app.ts", call, "app.run"))
	write("export { bbb as pub } from './impl';\n")
	assert.Equal(t, "impl.bbb", callTarget(t, ws, "app.ts", call, "app.run"))
}

// A module over the size the index takes is a bundle: it is not parsed for its
// re-exports, one just under it is.
func TestHugeBarrelNotRead(t *testing.T) {
	ws := t.TempDir()
	call := "import { pub } from './barrel';\nexport function run() { pub(); }\n"
	src := "export { aaa as pub } from './impl';\n"
	for size, want := range map[int]string{parser.MaxSource + 1: "barrel.pub", parser.MaxSource: "impl.aaa"} {
		pad := "/*" + strings.Repeat("x", size-len(src)-4) + "*/"
		require.NoError(t, os.WriteFile(filepath.Join(ws, "barrel.ts"), []byte(src+pad), 0o644))
		assert.Equal(t, want, callTarget(t, ws, "app.ts", call, "app.run"), size)
	}
}

// A module whose parse fails (here the nesting limit, on a slow computer the
// timeout) leaves its importers with the plain target, and the log says so.
func TestBarrelNotParsedIsLogged(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "barrel.js"), []byte("export { aaa as pub } from './impl';\n"+strings.Repeat("(", 1100)), 0o644))
	call := "import { pub } from './barrel';\nexport function run() { pub(); }\n"
	assert.Equal(t, "barrel.pub", callTarget(t, ws, "app.js", call, "app.run"))
	assert.Contains(t, log.String(), "barrel.js")
	assert.Contains(t, log.String(), "not parsed")
}
