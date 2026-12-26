package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/doITmagic/rag-code-mcp/v2/store"
)

// A method a class gets from a library's class is no symbol, but its calls are
// found by the type of the receiver; one it gets from a class of the project
// leads to that class.
func TestInheritedMethod(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"shop/__init__.py": "",
		"shop/models.py": "from django.db import models\n\n\nclass Base(models.Model):\n    def total(self):\n        pass\n\n\nclass Order(Base):\n    name = models.CharField()\n\n    def close(self):\n        self.save()\n\n\n" +
			"class Gift(Order):\n    pass\n\n\nclass Strict(Order):\n    def save(self):\n        pass\n\n\nclass Plain:\n    pass\n",
		"shop/other.py": "from django.db import models\n\n\nclass Item(models.Model):\n    def save(self):\n        pass\n\n\nclass Tag:\n    def save(self):\n        pass\n",
		"shop/views.py": `from shop.models import Order, Gift, Strict, Plain, Base
from shop.other import Item


def direct(o: Order):
    o.save()


def made():
    x = Order()
    x.save()


def below(g: Gift):
    g.save()


def overrides(s: Strict):
    s.save()


def another(i: Item):
    i.save()


def unknown(thing):
    thing.save()


def named(order):
    order.save()


def reload(o: Order):
    o.refresh_from_db()


def base(o: Order):
    o.total()
`,
	})
	ask := func(symbol string) (Response, []string, []OpenCall) {
		r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": symbol})
		var out struct {
			Files      []FileUsages
			Unresolved []OpenCall
		}
		data(t, r, &out)
		var got []string
		for _, f := range out.Files {
			for _, u := range f.Usages {
				got = append(got, fmt.Sprintf("%s %v", u.Caller, u.TypeChecked))
			}
		}
		return r, got, out.Unresolved
	}
	r, got, open := ask("Order.save")
	assert.Equal(t, "ok", r.Status)
	assert.ElementsMatch(t, []string{"shop.models.Order.close false", "shop.views.direct true", "shop.views.made true", "shop.views.below true", "shop.models.Strict.save false", "shop.views.overrides true"}, got)
	assert.Contains(t, r.Message, "Order declares no save of its own: it gets it from django.db.models.Model, outside the project")
	require.Len(t, open, 2)
	assert.Equal(t, "shop.views.named", open[0].Caller)
	assert.True(t, open[0].Likely)

	// No class of the project declares it: the index holds no such name at all.
	_, got, _ = ask("shop.models.Order.refresh_from_db")
	assert.Equal(t, []string{"shop.views.reload true"}, got)

	r, got, _ = ask("Order.total")
	assert.Equal(t, []string{"shop.views.base true"}, got)
	assert.Contains(t, r.Message, "Order inherits total from shop.models.Base")

	for _, none := range []string{"Order.nowhere", "Plain.save", "Nobody.save"} {
		r, got, _ = ask(none)
		assert.Empty(t, got, none)
		assert.Contains(t, r.Message, "no indexed symbol named", none)
	}

	// The tree of callers starts from such a method too.
	r, _ = v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": "Order.save"})
	assert.Contains(t, r.Message, "incoming: 4 direct callers")
}

// Several classes of the name: the answer lists them, to be asked by their full name.
func TestInheritedMethodOfTwoClasses(t *testing.T) {
	v := newEnv(t, false, nil)
	src := "from django.db import models\n\n\nclass Order(models.Model):\n    pass\n\n\ndef f(o: Order):\n    o.save()\n"
	v.addFiles(t, map[string]string{"a/__init__.py": "", "b/__init__.py": "", "a/m.py": src, "b/m.py": src})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Order.save"})
	assert.Equal(t, "ambiguous", r.Status)
	var out struct {
		Candidates []Candidate
		Total      int
	}
	data(t, r, &out)
	require.Len(t, out.Candidates, 2)
	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": out.Candidates[1].QualifiedName})
	data(t, r, &out)
	assert.Equal(t, 1, out.Total, r.Message)
}

// More calls of a name than are looked at: those in tests are left out first.
func TestOpenCallsInCodeBeforeThoseInTests(t *testing.T) {
	v := newEnv(t, false, nil)
	files := map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "class Order:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n",
	}
	head := "from shop.models import Order\n"
	for i := range 40 {
		var tests strings.Builder
		for j := range 2 * store.MaxScroll / 40 {
			fmt.Fprintf(&tests, "\n\ndef test_f%d(o: Order):\n%s", j, strings.Repeat("    o.save()\n", 1+maxPending/store.MaxScroll))
		}
		files[fmt.Sprintf("tests/test_m%02d.py", i)] = head + tests.String()
		files[fmt.Sprintf("shop/m%02d.py", i)] = head + "\n\ndef f(o: Order):\n    o.save()\n"
	}
	v.addFiles(t, files)
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "shop.models.Order.save", "limit": 900})
	var out struct{ Files []FileUsages }
	data(t, r, &out)
	code := 0
	for _, f := range out.Files {
		if !isTestFile(f.FilePath) {
			code++
		}
	}
	assert.Equal(t, 40, code)
	assert.Contains(t, r.Message, "are unresolved, the rest, tests first, was not looked at")
}

// A library class reached through two bases is named once.
func TestInheritedMethodNamesALibraryClassOnce(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "from django.db import models\n\n\nclass A(models.Model):\n    pass\n\n\nclass B(models.Model):\n    pass\n\n\nclass Order(A, B):\n    pass\n\n\ndef f(o: Order):\n    o.save()\n",
	})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Order.save"})
	assert.Equal(t, 1, strings.Count(r.Message, "django.db.models.Model"), r.Message)
}
