package javascript

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
)

// The grammars refuse a parenthesised decorator (ember-concurrency tasks). The
// class keeps all its members, and the task is the body of the member after it.
func TestParenthesisedDecorator(t *testing.T) {
	src := `import { task, timeout } from 'ember-concurrency';

export default class Copy extends Component {
  get text() { return trim(this.args.text); }

  // Says that it worked.
  @(task(function* (msg = ")") {
    const re = /[)(]/, s = '))' + "((" + ` + "`) ${fmt(')')} @(`" + `; // ) @(
    /* ))) */ this.fetchX(re, s);
    yield timeout(2000);
  }).restartable())
  save;

  @tracked @(service('x').lazy()) store;
  @(guard('y').once()) close() { this.save.perform(); }
  mail() { return ' @(x) '; }
}
export function after() {}
`
	for _, ext := range []string{".js", ".ts", ".tsx"} {
		t.Run(ext, func(t *testing.T) {
			syms := analyze(t, "src/copy"+ext, src)
			save := find(t, syms, "src/copy.default.save")
			assert.Equal(t, parser.KindMethod, save.Kind)
			assert.Equal(t, "Copy", save.Owner)
			assert.Equal(t, []int{7, 12}, []int{save.StartLine, save.EndLine})
			assert.Equal(t, `@(task(function* (msg = ")") {...}).restartable()) save`, save.Signature)
			assert.Equal(t, "Says that it worked.", save.Doc)
			assert.Regexp(t, `(?s)^@\(task\(.*\.restartable\(\)\)\n  save;?$`, save.Content)
			assert.Equal(t, "src/copy.default.fetchX", rel(t, save, parser.RelCall, "fetchX").TargetQualifiedName)
			assert.Equal(t, 9, rel(t, save, parser.RelCall, "fetchX").Line)
			assert.Equal(t, "ember-concurrency.timeout", rel(t, save, parser.RelCall, "timeout").TargetQualifiedName)
			rel(t, save, parser.RelCall, "fmt")
			seen := map[string]int{}
			for _, r := range save.Relations {
				seen[r.TargetName]++
			}
			assert.Equal(t, map[string]int{"task": 1, "restartable": 1, "fmt": 1, "fetchX": 1, "timeout": 1}, seen)

			closeFn := find(t, syms, "src/copy.default.close")
			assert.Equal(t, 15, closeFn.StartLine)
			rel(t, closeFn, parser.RelCall, "guard")
			rel(t, closeFn, parser.RelCall, "perform")
			assert.Equal(t, "mail() { return ' @(x) '; }", find(t, syms, "src/copy.default.mail").Content)
			assert.Equal(t, 18, find(t, syms, "src/copy.after").StartLine)
			find(t, syms, "src/copy.default.text")
			assert.Len(t, syms, 6, "store holds no function: no symbol, as any such field")
		})
	}
}

// An importer reads the exports of a module with such a decorator.
func TestParenthesisedDecoratorInImportedModule(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "a.js"), []byte("export class A {\n  @(task(f).drop()) b;\n}\nexport default A;\n"), 0o644))
	syms, err := analyzer{}.Analyze(parser.File{Path: filepath.Join(ws, "m.js"), Root: ws,
		Source: []byte("import { A } from './a';\nexport function run() { new A(); }\n")})
	require.NoError(t, err)
	assert.Equal(t, "a.default", rel(t, find(t, syms, "m.run"), parser.RelUsesType, "A").TargetQualifiedName)
}

// `?.` before a digit is a conditional and a number, as minifiers write it.
func TestConditionalBeforeFraction(t *testing.T) {
	syms := analyze(t, "min.js", "function ease(t){return t<.5?.5*f(2*t):.5}\nfunction g(o){return o?.a}\n")
	assert.Equal(t, "function ease(t){return t<.5?.5*f(2*t):.5}", find(t, syms, "min.ease").Content)
	rel(t, find(t, syms, "min.ease"), parser.RelCall, "f")
	find(t, syms, "min.g")
}

// A number can go on with an exponent or a member; it is no name of the file,
// also beside a default class without one.
func TestConditionalBeforeFractionMember(t *testing.T) {
	for _, ext := range []string{".js", ".ts"} {
		syms := analyze(t, "min"+ext, "function f(a){return a?.5.toFixed(1):g(2)}\nfunction h(a){return a?.5e-3:k(.1)}\nexport default class { m() {} }\n")
		assert.Equal(t, "function f(a){return a?.5.toFixed(1):g(2)}", find(t, syms, "min.f").Content)
		assert.Empty(t, rel(t, find(t, syms, "min.f"), parser.RelCall, "toFixed").TargetQualifiedName)
		rel(t, find(t, syms, "min.f"), parser.RelCall, "g")
		rel(t, find(t, syms, "min.h"), parser.RelCall, "k")
	}
}

// The javascript grammar loses a class on the line of its `@(...)` without an error.
func TestParenthesisedDecoratorOnClassLine(t *testing.T) {
	for src, qn := range map[string]string{
		"@(x(')')) class A { b() { c(); } }":                 "m.A",
		"@(x()) export class A { b() { c(); } }":             "m.A",
		"@(x()) export default class A { b() { c(); } }":     "m.default",
		"  @(x().y()) class A { b() { c(); } }":              "m.A",
		"export @(x()) class A { b() { c(); } }":             "m.A",
		"export default @(x().y()) class A { b() { c(); } }": "m.default",
		"export default @(x()) class { b() { c(); } }":       "m.default",
	} {
		for _, ext := range []string{".js", ".ts"} {
			t.Run(ext+" "+src, func(t *testing.T) {
				syms := analyze(t, "m"+ext, "// first\n"+src+"\nfunction z() {}\n")
				a := find(t, syms, qn)
				assert.Equal(t, 2, a.StartLine)
				assert.Contains(t, src, a.Content)
				rel(t, find(t, syms, qn+".b"), parser.RelCall, "c")
				assert.Equal(t, 3, find(t, syms, "m.z").StartLine)
			})
		}
	}
}
