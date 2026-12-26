package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Asked about a method of a base class or an interface, the answer holds the
// methods that override or implement it and the calls made on their classes:
// all of them change together with it.
func TestUsagesOfOverriddenMethod(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"app/Cron.php": `<?php
namespace App;
abstract class Cron { abstract public function fire(): void; private function own() {} }
class Mail extends Cron { public function fire(): void {} private function own() {} }
class FastMail extends Mail { public function fire(): void { parent::fire(); } }
class Quiet extends Mail { }
class Rule { public function fire(): void {} }
class Runner {
    public function a() { $m = new Mail(); $m->fire(); }
    public function b(FastMail $f) { $f->fire(); }
    public function c(Quiet $q) { $q->fire(); }
    public function d(Rule $r) { $r->fire(); }
    public function e(Cron $c) { $c->fire(); }
}
`,
		"shop/base.py": "class Base:\n    def run(self):\n        pass\n\n\nclass Child(Base):\n    def run(self):\n        pass\n\n\nclass Other:\n    def run(self):\n        pass\n\n\ndef go(c: Child, o: Other):\n    c.run()\n    o.run()\n",
		"go.mod":       "module x\n",
		"m/m.go":       "package m\n\ntype Model interface {\n\tTable() string\n\tKey() string\n}\n\ntype Log struct{}\n\nfunc (l *Log) Table() string { return \"\" }\nfunc (l *Log) Key() string   { return \"\" }\n\ntype Half struct{}\n\nfunc (h *Half) Table() string { return \"\" }\n\nfunc onIface(m Model) string { return m.Table() }\nfunc onLog(l *Log) string    { return l.Table() }\nfunc onHalf(h *Half) string  { return h.Table() }\n",
	})
	for symbol, want := range map[string]map[string]string{
		`App\Cron::fire`: {"App.Mail.fire": "overrides", "App.FastMail.fire": "overrides", "App.Runner.e": "call",
			"App.Runner.a": "call on App.Mail", "App.Runner.b": "call on App.FastMail", "App.Runner.c": "call on App.Mail"},
		`App\Cron::own`:      {},
		"shop.base.Base.run": {"shop.base.Child.run": "overrides", "shop.base.go": "call on shop.base.Child"},
		"x/m.Model.Table":    {"x/m.Log.Table": "overrides", "x/m.onIface": "call", "x/m.onLog": "call on x/m.Log"},
	} {
		got := map[string]string{}
		r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": symbol})
		require.Equal(t, "ok", r.Status, r.Message)
		var out struct{ Files []FileUsages }
		data(t, r, &out)
		for _, f := range out.Files {
			for _, u := range f.Usages {
				k := u.Kind
				if u.On != "" {
					k += " on " + u.On
				}
				if have := got[u.Caller]; have != "overrides" { // FastMail.fire also calls its parent's
					got[u.Caller] = k
				}
			}
		}
		assert.Equal(t, want, got, symbol+": "+r.Message)
	}
}
