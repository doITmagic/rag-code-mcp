package tools

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/doITmagic/rag-code-mcp/v2/parser/php"
	_ "github.com/doITmagic/rag-code-mcp/v2/parser/python"
)

var byNameMark = regexp.MustCompile(`(?://|#) (yes|via|guess|no)$`)

// The index ties a call to the only method of that name in the project. The
// receiver's type then says whether it is one: "yes" a type_checked usage, "via"
// one through an interface, "no" left out, "guess" still by_name.
func TestNameOnlyLinksAreChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		symbol string
		files  map[string]string
	}{
		"go": {"cases.Store.Create", map[string]string{
			"go.mod":         "module m\n\ngo 1.22\n",
			"cases/cases.go": "package cases\n\ntype Store struct{ dir string }\n\nfunc Open(dir string) *Store { return &Store{dir} }\n\nfunc (s *Store) Create(n string) error { return nil }\n\nfunc (s *Store) Load(n string) error { return nil }\n",
			"app/app.go": `package app

import "m/cases"

type creator interface {
	Create(n string) error
	Load(n string) error
}

type bench struct {
	*cases.Store
	n int
}

func setup() *bench { return nil }

func zipped(h *holder) {
	h.z.Create("a") // no
}

func result() error {
	st := cases.Open("d")
	return st.Create("a") // yes
}

func embedded() {
	b := setup()
	b.Create("a") // yes
}

func through(c creator) {
	c.Create("a") // via
}

func unknown(x lib.Any) {
	x.Get().Create("a") // guess
}

func library(h *holder) {
	w := wrap()
	h.b.Create("a") // guess
	w.Create("a") // guess
}

func both(h *holder) {
	h.z.Create("a") // no
	cases.Open("d").Create("a") // yes
}
`,
			"app/holder.go": "package app\n\nimport \"archive/zip\"\n\ntype holder struct {\n\tz *zip.Writer\n\tb zip.Builder\n}\n\ntype wrapped struct{ zip.Builder }\n\nfunc wrap() wrapped { return wrapped{} }\n",
		}},
		"python": {"shop.models.Order.settle", map[string]string{
			"shop/__init__.py": "",
			"shop/models.py":   "class Order:\n    def settle(self):\n        pass\n\n\nclass Item:\n    pass\n",
			"shop/make.py":     "from shop.models import Order\n\n\ndef make() -> Order:\n    pass\n",
			"shop/views.py":    "from django.views import View\nfrom shop.make import make\n\n\ndef one():\n    make().settle()  # yes\n\n\ndef two(x):\n    x.settle()  # guess\n\n\ndef three(x: list[int]):\n    x.settle()  # no\n\n\ndef four(x: dict):\n    x.settle()  # guess\n\n\nclass Page(View):\n    def five(self):\n        self.settle()  # guess\n",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t, false, nil)
			v.addFiles(t, tc.files)
			want, got := map[string]string{}, map[string]string{}
			for p, c := range tc.files {
				for i, l := range strings.Split(c, "\n") {
					if m := byNameMark.FindStringSubmatch(l); m != nil {
						want[fmt.Sprintf("%s:%d", p, i+1)] = m[1]
						got[fmt.Sprintf("%s:%d", p, i+1)] = "no"
					}
				}
			}
			r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": tc.symbol})
			require.Equal(t, "ok", r.Status, r.Message)
			var out struct {
				Files  []FileUsages
				ByName int `json:"by_name"`
			}
			data(t, r, &out)
			count := map[string]int{}
			for _, f := range out.Files {
				rel, err := filepath.Rel(v.root, f.FilePath)
				require.NoError(t, err)
				for _, u := range f.Usages {
					k := "yes"
					switch {
					case u.Via != "":
						k = "via"
					case u.ByName:
						k = "guess"
					case !u.TypeChecked:
						k = "stored"
					}
					count[k]++
					got[fmt.Sprintf("%s:%d", filepath.ToSlash(rel), u.Line)] = k
				}
			}
			assert.Equal(t, want, got)
			assert.Equal(t, count["guess"], out.ByName)
			assert.Contains(t, r.Message, fmt.Sprintf("; %d confirmed by ", count["yes"]+count["stored"]))
			left := 0
			for _, k := range want {
				if k == "no" {
					left++
				}
			}
			assert.Contains(t, r.Message, fmt.Sprintf("; %d more calls of that name are left out: ", left))

			h := v.hierarchy(t, tc.symbol)
			var tree struct{ Incoming *Tree }
			data(t, h, &tree)
			nodes := map[string]string{}
			for _, c := range tree.Incoming.Callers {
				k := "yes"
				switch {
				case c.Via != "":
					k = "via"
				case c.ByName:
					k = "guess"
				case !c.TypeChecked:
					k = "stored"
				}
				nodes[c.QualifiedName[strings.LastIndex(c.QualifiedName, ".")+1:]] = k
			}
			callers := map[string]string{"one": "yes", "two": "guess", "four": "guess", "five": "guess"}
			if name == "go" {
				callers = map[string]string{"result": "yes", "embedded": "yes", "through": "via", "unknown": "guess", "library": "guess", "both": "yes"}
			}
			assert.Equal(t, callers, nodes, "the hierarchy says the same")
		})
	}
}

// What a function calls is checked the same way.
func TestNameOnlyCalleesAreChecked(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"go.mod":         "module m\n\ngo 1.22\n",
		"cases/cases.go": "package cases\n\ntype Store struct{}\n\nfunc Open() *Store { return nil }\n\nfunc (s *Store) Create(n string) {}\n",
		"app/app.go":     "package app\n\nimport \"m/cases\"\n\nfunc zipped(h *holder) { h.z.Create(\"a\") }\n\nfunc real() {\n\ts := cases.Open()\n\ts.Create(\"a\")\n}\n",
		"app/holder.go":  "package app\n\nimport \"archive/zip\"\n\ntype holder struct{ z *zip.Writer }\n",
	})
	callees := func(f string) map[string]bool {
		r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": f, "direction": "outgoing"})
		require.Equal(t, "ok", r.Status, r.Message)
		var out struct{ Outgoing *Tree }
		data(t, r, &out)
		got := map[string]bool{}
		for _, c := range out.Outgoing.Callees {
			got[c.QualifiedName] = c.TypeChecked && !c.ByName
		}
		return got
	}
	assert.Empty(t, maps.Collect(maps.All(callees("app.zipped"))))
	assert.Equal(t, map[string]bool{"m/cases.Open": false, "m/cases.Store.Create": true}, callees("app.real"))
}

// A depth above the limit is not cut in silence, unless the tree ended before it.
func TestHierarchySaysTheDepthWasCut(t *testing.T) {
	v := newEnv(t, false, nil)
	var b strings.Builder
	b.WriteString("package m\n\nfunc f0() {}\n")
	for i := 1; i <= 7; i++ {
		fmt.Fprintf(&b, "\nfunc f%d() { f%d() }\n", i, i-1)
	}
	v.addFiles(t, map[string]string{"go.mod": "module m\n\ngo 1.22\n", "a.go": b.String()})
	ask := func(symbol string, depth int) string {
		r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": symbol, "depth": depth})
		require.Equal(t, "ok", r.Status, r.Message)
		return r.Message
	}
	assert.Contains(t, ask("f0", 10), "depth 10 was cut to 4, the most: 1 symbols of the last level were not followed, ask again with one of them as symbol")
	assert.NotContains(t, ask("f0", 4), "was cut")
	assert.NotContains(t, ask("f5", 10), "was cut", "f7 is the last caller, two levels up")
}

// An open call on a variable named like the class comes first and is marked
// likely, unless another class of that name has the method too.
func TestOpenCallsOnAVariableNamedLikeTheClass(t *testing.T) {
	v := newEnv(t, false, nil)
	far := "def far(x):\n    x.save()\n"
	files := map[string]string{
		"shop/__init__.py": "",
		"shop/models.py": "class OrderLine:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n" +
			"\n\nclass Tag:\n    def save(self):\n        pass\n",
		"other/__init__.py": "",
		"other/models.py":   "class Tag:\n    def save(self):\n        pass\n",
		"aa/near.py":        "from shop.models import OrderLine\n\n\ndef near(o):\n    o.save()\n",
		"zz/a.py":           "def one(order_line):\n    order_line.save()\n",
		"zz/b.py":           "def two(ctx):\n    ctx.orderLine.save()\n\n\ndef three(ctx, tag):\n    ctx.order_lines.save()\n    tag.save()\n",
	}
	for i := range 30 {
		files[fmt.Sprintf("far/m%02d.py", i)] = far
	}
	v.addFiles(t, files)
	ask := func(symbol string) (Response, []OpenCall) {
		r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": symbol})
		var out struct{ Unresolved []OpenCall }
		data(t, r, &out)
		return r, out.Unresolved
	}
	r, open := ask("shop.models.OrderLine.save")
	require.Len(t, open, 35)
	var likely []string
	for _, c := range open[:3] {
		if c.Likely {
			likely = append(likely, c.Caller)
		}
	}
	assert.Equal(t, []string{"zz.a.one", "zz.b.two"}, likely)
	assert.Equal(t, "aa.near.near", open[2].Caller, "then the order of before")
	assert.Contains(t, r.Message, "2 of them are on a variable named like the class (marked likely, listed first)")

	r, open = ask("shop.models.Tag.save")
	for _, c := range open {
		assert.False(t, c.Likely, "two classes are called Tag: %s", c.Caller)
	}
	assert.NotContains(t, r.Message, "likely")
}

// Calls in tests fill at most the first 20 rows, also the likely ones, which
// come before code.
func TestOpenCallsInTestsLeaveRoomForCode(t *testing.T) {
	v := newEnv(t, false, nil)
	files := map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "class Order:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n",
		"shop/views.py":    "def one(x):\n    x.save()\n",
	}
	for i := range 25 {
		files[fmt.Sprintf("tests/test_m%02d.py", i)] = "def test_it(order):\n    order.save()\n"
	}
	v.addFiles(t, files)
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "shop.models.Order.save"})
	var out struct{ Unresolved []OpenCall }
	data(t, r, &out)
	require.Len(t, out.Unresolved, maxOpen+1)
	assert.Equal(t, "shop.views.one", out.Unresolved[maxOpen].Caller)
}
