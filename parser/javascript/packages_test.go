package javascript

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeAll(t *testing.T, ws string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(ws, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	}
}

// An import of another package of the monorepo resolves to that package's
// source; a published package, a missing file and a package no glob names
// stay as written.
func TestWorkspacePackages(t *testing.T) {
	ws := t.TempDir()
	writeAll(t, ws, map[string]string{
		"package.json": `{"name": "mono", "workspaces": ["packages/*", "./tools/**", "!tools/skip/**"]}`,
		// custom condition, build output absent; "./*" with one bundle for all in the last condition
		"packages/common/package.json": `{"name": "@x/common", "main": "./dist/index.js", "types": "./dist/index.d.ts", "exports": {
			".": {"types": "./dist/index.d.ts", "x-source": "./src/index.ts", "default": "./dist/index.js"},
			"./deep/*": {"x-source": "./src/inner/*.js"},
			"./*": {"x-source": "./src/*.js", "default": "./dist/index.js"}}}`,
		"packages/common/src/index.ts":       "export * from './utils';\nexport { fromMath } from '@x/math';\n",
		"packages/common/src/utils.ts":       "export function distance() {}\n",
		"packages/common/src/inner/value.ts": "export function value() {}\n",
		// built: the compiled files exist and are not the source
		"packages/math/package.json":       `{"name": "@x/math", "main": "lib/main.js", "exports": {"import": "./lib/main.js", "require": "./dist/main.js"}}`,
		"packages/math/src/main.ts":        "export function fromMath() {}\n",
		"packages/math/lib/main.js":        "export function fromMath() {}\n",
		"packages/math/dist/main.js":       "exports.fromMath = function () {}\n",
		"packages/plain/package.json":      `{"name": "plain", "main": "lib/plain.js"}`,
		"packages/plain/lib/plain.js":      "export function plain() {}\n",
		"packages/plain/lib/part.js":       "export function part() {}\n",
		"packages/bare/package.json":       `{"name": "bare", "source": ["src/entry.ts"], "main": {"odd": 1}}`,
		"packages/bare/src/entry.ts":       "export function bare() {}\n",
		"packages/types/package.json":      `{"name": "@x/types", "types": "./index.d.ts"}`,
		"packages/types/index.d.ts":        "export function typed(): void;\n",
		"packages/empty/package.json":      `{"name": "empty", "main": "./dist/index.js"}`,
		"packages/broken/package.json":     `{"name": "broken",`,
		"tools/a/b/package.json":           `{"name": "tool-b"}`,
		"tools/a/b/index.js":               "export default function tool() {}\n",
		"tools/skip/c/package.json":        `{"name": "tool-c"}`,
		"tools/skip/c/index.js":            "export function skipped() {}\n",
		"node_modules/react/package.json":  `{"name": "react"}`,
		"packages/node_modules/r/index.js": "",
	})
	for _, c := range []struct{ imp, want string }{
		{`import { f } from '@x/common'`, "packages/common/src/index.f"}, // not declared: the module still is
		{`import { distance as f } from '@x/common'`, "packages/common/src/utils.distance"},
		{`import { fromMath as f } from '@x/common'`, "packages/math/src/main.fromMath"},
		{`import { distance as f } from '@x/common/utils'`, "packages/common/src/utils.distance"},
		{`import { value as f } from '@x/common/deep/value'`, "packages/common/src/inner/value.value"},
		{`import { f } from '@x/common/gone'`, "@x/common/gone.f"},
		{`import { fromMath as f } from '@x/math'`, "packages/math/src/main.fromMath"},
		{`import { plain as f } from 'plain'`, "packages/plain/lib/plain.plain"},
		{`import { part as f } from 'plain/lib/part'`, "packages/plain/lib/part.part"},
		{`import { bare as f } from 'bare'`, "packages/bare/src/entry.bare"},
		{`import { typed as f } from '@x/types'`, "packages/types/index.d.typed"},
		{`import { f } from 'empty'`, "empty.f"},
		{`import { f } from 'broken'`, "broken.f"},
		{`import f from 'tool-b'`, "tools/a/b/index.default"},
		{`import { f } from 'tool-c'`, "tool-c.f"},
		{`import { f } from 'react'`, "react.f"},
		{`import { f } from '@x'`, "@x.f"},
	} {
		assert.Equal(t, c.want, callTarget(t, ws, "packages/app/main.ts", c.imp+";\nexport function run() { f(); }\n", "packages/app/main.run"), c.imp)
	}
}

// pnpm-workspace.yaml and yarn's object form declare packages too, and a
// nested workspace does not see those of the one around it.
func TestWorkspaceDeclarations(t *testing.T) {
	src := "import { f } from 'lib';\nexport function run() { f(); }\n"
	lib := map[string]string{"libs/lib/package.json": `{"name": "lib"}`, "libs/lib/src/index.ts": "export function f() {}\n"}

	ws := t.TempDir()
	writeAll(t, ws, lib)
	assert.Equal(t, "lib.f", callTarget(t, ws, "app/a.ts", src, "app/a.run"), "no workspace declared")
	writeAll(t, ws, map[string]string{"package.json": `{"workspaces": {"packages": ["libs/*"], "nohoist": []}}`})
	assert.Equal(t, "libs/lib/src/index.f", callTarget(t, ws, "app/a.ts", src, "app/a.run"))

	ws = t.TempDir()
	writeAll(t, ws, lib)
	writeAll(t, ws, map[string]string{"pnpm-workspace.yaml": "packages:\n  - libs/*\n", "docs/pnpm-workspace.yaml": "packages: ['.']\n"})
	assert.Equal(t, "libs/lib/src/index.f", callTarget(t, ws, "app/a.ts", src, "app/a.run"))
	assert.Equal(t, "lib.f", callTarget(t, ws, "docs/a.ts", src, "docs/a.run"))
}

// Globs and package.json files that lead out of the root are not followed.
func TestWorkspaceOutsideRootNotRead(t *testing.T) {
	base := t.TempDir()
	ws, src := filepath.Join(base, "ws"), "import { f } from 'secret';\nexport function run() { f(); }\n"
	writeAll(t, base, map[string]string{
		"outside/p/package.json": `{"name": "secret", "main": "./i.js"}`, "outside/p/i.js": "export function f() {}\n",
		"ws/package.json": `{"workspaces": ["../outside/*", "linked/*", "pk/*"]}`,
		"ws/pk/p/i.js":    "export function f() {}\n",
	})
	symlink(t, filepath.Join(base, "outside"), filepath.Join(ws, "linked"))
	symlink(t, filepath.Join(base, "outside", "p", "package.json"), filepath.Join(ws, "pk", "p", "package.json"))
	assert.Equal(t, "secret.f", callTarget(t, ws, "a.ts", src, "a.run"))
}

// The key of a workspace moves with a package's name or entry point, not with
// its dependencies, and only the declaring file has one.
func TestProjectKey(t *testing.T) {
	ws := t.TempDir()
	key := func(rel string) string {
		return analyzer{}.ProjectKey(parser.File{Path: filepath.Join(ws, filepath.FromSlash(rel)), Root: ws})
	}
	writeAll(t, ws, map[string]string{"package.json": `{"name": "one", "main": "index.js"}`})
	assert.Empty(t, key("package.json"), "no workspace")
	writeAll(t, ws, map[string]string{
		"package.json":     `{"workspaces": ["p/*"]}`,
		"p/a/package.json": `{"name": "a", "main": "a.js", "version": "1.0.0"}`,
	})
	first := key("package.json")
	assert.NotEmpty(t, first)
	assert.Empty(t, key("p/a/package.json"))
	writeAll(t, ws, map[string]string{"p/a/package.json": `{"name": "a", "main": "a.js", "version": "1.0.1", "dependencies": {"x": "1"}}`})
	assert.Equal(t, first, key("package.json"))
	writeAll(t, ws, map[string]string{"p/a/package.json": `{"name": "a", "main": "b.js"}`})
	assert.NotEqual(t, first, key("package.json"))
}
