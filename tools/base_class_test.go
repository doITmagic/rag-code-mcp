package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A call that reaches the method of a base class is a usage of the methods
// overriding it, marked via: this.m() in the base, or a variable typed with
// it. A super call, a call on a sibling class, a private or static method and
// a constructor never reach the override.
func TestUsagesOfOverrideThroughBaseClass(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"src/ExportTask.ts": `export default abstract class ExportTask {
  constructor() { this.start(); }
  start() {}
  perform() { return this.exportAll(1); }
  protected abstract exportAll(n: number): string;
  private secret() { return 1; }
  peek() { return this.secret(); }
  static make() { return 1; }
  private a() { return 1; }
  b() { return this.a(); }
}
`,
		"src/JsonTask.ts": `import ExportTask from "./ExportTask";
export default class JsonTask extends ExportTask {
  exportAll(n: number) { return "json"; }
  secret() { return 2; }
  static make() { return 2; }
  a() { return 2; }
}
`,
		"src/ZipTask.ts": `import ExportTask from "./ExportTask";
export default class ZipTask extends ExportTask {
  zip() { return this.start(); }
}
`,
		"src/FastTask.ts": `import ExportTask from "./ExportTask";
export default class FastTask extends ExportTask {
  start() { return super.start(); }
}
`,
		"src/run.ts": `import ExportTask from "./ExportTask";
export function make() { return ExportTask.make(); }
export function run(t: ExportTask) { return t.perform(); }
`,
		"shop/base.py": `class BaseMutation:
    def mutate(self):
        return self.perform(1)

    def perform(self, data):
        raise NotImplementedError

    def __hidden(self):
        return 1

    def show(self):
        return self.__hidden()
`,
		"shop/middle.py": `from shop.base import BaseMutation


class ModelMutation(BaseMutation):
    def save(self):
        return self.perform(2)
`,
		"shop/cart.py": `from shop.middle import ModelMutation


class CartCreate(ModelMutation):
    def perform(self, data):
        return super().perform(data)

    def __hidden(self):
        return 2
`,
		"shop/order.py": `from shop.base import BaseMutation


class OrderCreate(BaseMutation):
    def again(self):
        return self.perform(3)
`,
		"app/Models.php": `<?php
namespace App;
abstract class Entity { public function index() { return $this->related(); } abstract public function related(); }
class Page extends Entity { public function related() { return 1; } }
class Book extends Entity { public function show() { return $this->related(); } }
function touch_it(Entity $e) { return $e->related(); }
`,
	})
	for symbol, want := range map[string]map[string]string{
		"src/JsonTask.default.exportAll": {"src/ExportTask.default.perform": "src/ExportTask.default"},
		"src/FastTask.default.start":     {"src/ExportTask.default.constructor": "src/ExportTask.default"}, // not ZipTask's this.start()
		"src/JsonTask.default.secret":    {},
		"src/JsonTask.default.make":      {},
		"src/JsonTask.default.a":         {},
		"shop.cart.CartCreate.perform":   {"shop.base.BaseMutation.mutate": "shop.base.BaseMutation", "shop.middle.ModelMutation.save": "shop.base.BaseMutation"},
		"shop.cart.CartCreate.__hidden":  {},
		`App\Page::related`:              {`App.Entity.index`: `App.Entity`, `App.touch_it`: `App.Entity`},
	} {
		assert.Equal(t, want, viaOf(usagesOf(t, v, symbol)), symbol)

		var out struct {
			Incoming *Tree `json:"incoming"`
		}
		r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": symbol, "depth": 1})
		require.Equal(t, "ok", r.Status, r.Message)
		data(t, r, &out)
		got := map[string]string{}
		if out.Incoming != nil {
			for _, c := range out.Incoming.Callers {
				got[c.QualifiedName] = c.Via
			}
		}
		assert.Equal(t, want, got, "callers of "+symbol)
	}
	// the base's own method keeps its callers, without via
	assert.Equal(t, map[string]string{"src/ExportTask.default.perform": ""}, viaOf(usagesOf(t, v, "src/ExportTask.default.exportAll")))
}

// Naming the class picks its method whatever the object is, as super does.
func TestNamedBaseClassCallIsNoUsageOfOverride(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"shop/model.py": `class Model:
    def save(self):
        return 1

    def store(self):
        return self.save()

    @classmethod
    def make(cls):
        return 1

    @classmethod
    def twice(cls):
        return Model.make()


class Kid(Model):
    def save(self):
        return Model.save(self)

    @classmethod
    def make(cls):
        return 2


class Sib(Model):
    def save(self):
        return Model.save(self)
`,
		"app/Models.php": `<?php
namespace App;
class Entity {
  public function save() { return 1; }
  public function store() { return $this->save(); }
  public function fixed() { return self::save(); }
  public static function make() { return 1; }
  public static function late() { return static::make(); }
  public static function early() { return self::make(); }
}
class Page extends Entity {
  public function save() { return Entity::save(); }
  public static function make() { return 2; }
}
class Book extends Entity { public function save() { return Entity::save(); } public function keep() { return $this->store(); } }
class Note extends Entity { public function touch() { return $this->save(); } }
function mixed(Entity $e, Note $n) {
  $e->save();
  $n->save();
}
`,
	})
	for symbol, want := range map[string]map[string]string{
		"shop.model.Kid.save": {"shop.model.Model.store": "shop.model.Model"},
		"shop.model.Kid.make": {},
		`App\Page::save`:      {`App.Entity.store`: `App.Entity`, `App.mixed`: `App.Entity`},
		`App\Page::make`:      {`App.Entity.late`: `App.Entity`},
	} {
		files := usagesOf(t, v, symbol)
		assert.Equal(t, want, viaOf(files), symbol)
		n := 0
		for _, f := range files {
			n += len(f.Usages)
		}
		assert.Equal(t, len(want), n, "%s: $n->save() of mixed is a sibling's", symbol)
	}
}

// The sibling classes' calls are left out before the limit counts.
func TestSiblingCallsDoNotFillTheLimit(t *testing.T) {
	v := newEnv(t, false, nil)
	var base, kids strings.Builder
	base.WriteString("class Base:\n    def perform(self):\n        return 1\n")
	for i := range 20 {
		fmt.Fprintf(&base, "\n    def step%d(self):\n        return self.perform()\n", i)
	}
	kids.WriteString("from shop.base import Base\n\n\nclass Kid(Base):\n    def perform(self):\n        return 2\n")
	for i := range 150 {
		fmt.Fprintf(&kids, "\n\nclass Sib%d(Base):\n    def go(self):\n        return self.perform()\n", i)
	}
	v.addFiles(t, map[string]string{"shop/base.py": base.String(), "shop/a_kids.py": kids.String()})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "shop.a_kids.Kid.perform"})
	assert.Contains(t, r.Message, "20 usages in 1 files")
	assert.NotContains(t, r.Message, "deleted")
	var out struct {
		Incoming *Tree `json:"incoming"`
	}
	r, _ = v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": "shop.a_kids.Kid.perform", "depth": 1})
	data(t, r, &out)
	assert.Len(t, out.Incoming.Callers, 20)
	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "shop.a_kids.Kid.perform", "limit": 7})
	assert.Contains(t, r.Message, "only the first 7 referencing symbols: raise limit for the rest")
}
