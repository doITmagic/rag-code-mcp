package tools

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/doITmagic/rag-code-mcp/v2/parser/python"
)

var receiverMark = regexp.MustCompile(`(?://|#) (yes|via|stored|open|no)$`)

// Each call line of the sources says what the answer for the asked symbol has
// to make of it: "yes" an inferred usage, "via" one through an interface,
// "stored" one the index already links, "open" listed as unresolved, "no" left out.
func TestReceiverTypes(t *testing.T) {
	for name, tc := range map[string]struct {
		symbol string
		files  map[string]string
	}{
		"go": {"store.DB.Close", map[string]string{
			"go.mod": "module m\n\ngo 1.22\n",
			"store/store.go": `package store

type DB struct{ n int }

func (d *DB) Close() error { return nil }

type Mem struct{}

func (m *Mem) Close() error { return nil }

func Open(p string) (*DB, error) { return &DB{}, nil }

func Both() (*Mem, *DB) { return nil, nil }

func List() []*DB { return nil }

func ByName() map[string]*DB { return nil }

type Shared interface {
	Close() error
	Ping() error
}

func (d *DB) Ping() error { return nil }

func (m *Mem) Ping(n int) error { return nil }

func Any() Shared { return nil }

var Default = &DB{}
`,
			"other/other.go": `package other

type DB struct{}

func (d *DB) Close() error { return nil }

func Open(p string) (*DB, error) { return nil, nil }
`,
			"app/types.go": `package app

import "m/store"

type Base struct{ db *store.DB }

type App struct {
	Base
	mem *store.Mem
	x   any
}

type Wrapped struct{ *store.DB }

type closer interface{ Close() error }
`,
			"app/app.go": `package app

import (
	"os"

	"m/other"
	"m/store"
)

func (a *App) Run(w Wrapped) {
	a.db.Close() // yes
	a.mem.Close() // no
	a.x.Close() // open
	w.Close() // stored
	w.DB.Close() // yes
	a.x.(closer).Close() // open
	db, _ := store.Open("x")
	defer db.Close() // yes
	o, _ := other.Open("x")
	o.Close() // no
	mem, second := store.Both()
	mem.Close() // no
	second.Close() // yes
	for _, d := range store.List() {
		d.Close() // yes
	}
	for k, d := range store.ByName() {
		_ = k
		d.Close() // yes
	}
	store.List()[0].Close() // yes
	store.Default.Close() // yes
	store.Any().Close() // via
	f, _ := os.Open("x")
	f.Close() // no
	if db, err := other.Open("y"); err == nil {
		db.Close() // no
	}
	func() {
		db.Close() // yes
	}()
	switch v := a.x.(type) {
	case *store.DB:
		v.Close() // yes
	case *store.Mem:
		v.Close() // no
	default:
		v.Close() // open
	}
	(&store.DB{}).Close() // stored
	new(store.Mem).Close() // no
}
`}},
		"python": {"shop.models.Order.save", map[string]string{
			"shop/__init__.py": "",
			"shop/models.py": `class Base:
    def refresh(self):
        self.save()  # open


class Order(Base):
    def save(self):
        pass

    def again(self):
        self.save()  # stored

    @classmethod
    def load(cls) -> "Order":
        return cls()


class Vip(Order):
    pass


class Special(Order):
    def save(self):
        super().save()  # yes


class Item:
    order: Order

    def __init__(self, order: Order, other):
        self.first = order
        self.other = other

    def save(self):
        self.order.save()  # yes
        self.first.save()  # yes
        self.other.save()  # open


def make(kind):
    order = Order()
    return order


def orders() -> list[Order]:
    return []
`,
			"legacy/__init__.py": "",
			"legacy/models.py": `class Order:
    def save(self):
        pass
`,
			"shop/views.py": `from typing import Optional

import legacy.models
from shop import models
from shop.models import Item, Order, Special, Vip, make, orders


def view(a: Order, b: Optional[Order], c: Order | Item, d, e: "Order", f: legacy.models.Order):
    a.save()  # yes
    b.save()  # yes
    c.save()  # open
    d.save()  # open
    e.save()  # yes
    f.save()  # no
    make(1).save()  # yes
    Vip().save()  # yes
    Special().save()  # no
    models.Order.load().save()  # yes
    for o in orders():
        o.save()  # yes
    [o.save() for o in orders()]  # yes
    x = Order()
    x = Item(x, 1)
    x.save()  # open
    y = legacy.models.Order()
    y.save()  # no
    kind = Order
    kind().save()  # yes


def narrowed(o: Order):
    if isinstance(o, Special):
        o.save()  # open


def shadowed(Order):
    Order().save()  # open
`}},
		"typescript": {"src/cursor.Cursor.set", map[string]string{
			"src/cursor.ts": `export class Cursor {
  set(name: string) {}
}

export interface Holder {
  cursor: Cursor;
}

export function make(): Cursor {
  return new Cursor();
}
`,
			"src/other.ts": `export class Cursor {
  set(name: string) {}
}
`,
			"src/app.ts": `import { Cursor, make } from "./cursor";
import type { Holder } from "./cursor";
import { Cursor as Other } from "./other";

export class App {
  public cursor: Cursor = new Cursor();
  other = new Other();
  names = new Map<string, Cursor>();

  constructor(private held: Holder) {}

  run() {
    this.cursor.set("a"); // yes
    this.other.set("a"); // no
    this.held.cursor.set("a"); // yes
    this.names.set("a", this.cursor); // no
    this.names.get("a")?.set("b"); // yes
  }
}

export function use(app: App, any: any, both: Cursor | Other, list: Cursor[]) {
  app.cursor.set("a"); // yes
  any.set("a"); // open
  both.set("a"); // open
  make().set("a"); // yes
  const { cursor } = app;
  cursor.set("a"); // yes
  for (const c of list) {
    c.set("a"); // yes
  }
  list.forEach((c) => {
    c.set("b"); // yes
  });
  let x: unknown = null;
  x.set("a"); // open
  let y = new Cursor();
  y.set("a"); // open
  y = new Other();
  const m = new Map();
  m.set("a", 1); // no
  if (any) {
    const cursor = new Other();
    cursor.set("a"); // no
  }
}

function isOther(c: any): c is Other {
  return c instanceof Other;
}

export function check(c: Cursor, d: Cursor) {
  if (isOther(c)) {
    c.set("a"); // open
  }
  if (d instanceof Cursor) {
    d.set("a"); // yes
  }
}
`}},
		"php": {`App\Repos\BaseRepo.update`, map[string]string{
			"app/Repos/BaseRepo.php": `<?php
namespace App\Repos;

class BaseRepo implements Updates
{
    public function update(string $x) {}

    public static function make(): static
    {
        return new static();
    }
}
`,
			"app/Repos/Updates.php": `<?php
namespace App\Repos;

interface Updates
{
    public function update(string $x);
}
`,
			"app/Repos/BookRepo.php": `<?php
namespace App\Repos;

class BookRepo extends BaseRepo
{
    public function update(string $x)
    {
        parent::update($x); // yes
    }
}
`,
			"app/Repos/PageRepo.php": `<?php
namespace App\Repos;

class PageRepo extends BaseRepo
{
    public function touch()
    {
        $this->update('x'); // stored
    }
}
`,
			"app/Http/Controller.php": `<?php
namespace App\Http;

use App\Repos\BaseRepo;
use App\Repos\BookRepo;
use App\Repos\PageRepo;
use App\Repos\Updates;

class Controller
{
    /** @var BaseRepo */
    protected $old;

    protected BookRepo $books;

    public function __construct(protected BaseRepo $repo, private PageRepo $pages, Updates $any)
    {
        $any->update('x'); // via
    }

    /**
     * @param BaseRepo $doc
     * @param BaseRepo[] $list
     */
    public function run($doc, $list, $none, BaseRepo|BookRepo $both)
    {
        $this->repo->update('x'); // stored
        $this->pages->update('x'); // stored
        $this->books->update('x'); // no
        $this->old->update('x'); // yes
        $doc->update('x'); // yes
        $none->update('x'); // open
        $both->update('x'); // open
        foreach ($list as $one) {
            $one->update('x'); // yes
        }
        app(BaseRepo::class)->update('x'); // stored
        BaseRepo::make()->update('x'); // yes
        /** @var BaseRepo $said */
        $said = resolve('repo');
        $said->update('x'); // yes
        (new BookRepo())->update('x'); // no
    }
}
`}},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t, false, nil)
			v.addFiles(t, tc.files)
			want, got := map[string]string{}, map[string]string{}
			for p, c := range tc.files {
				for i, l := range strings.Split(c, "\n") {
					if m := receiverMark.FindStringSubmatch(l); m != nil {
						want[fmt.Sprintf("%s:%d", p, i+1)] = m[1]
						got[fmt.Sprintf("%s:%d", p, i+1)] = "no"
					}
				}
			}
			r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": tc.symbol})
			require.Equal(t, "ok", r.Status, r.Message)
			var out struct {
				Files      []FileUsages
				Unresolved []OpenCall
				Ambiguous  int `json:"ambiguous_by_name"`
			}
			data(t, r, &out)
			at := func(p string, line int) string {
				rel, err := filepath.Rel(v.root, p)
				require.NoError(t, err)
				return fmt.Sprintf("%s:%d", filepath.ToSlash(rel), line)
			}
			for _, f := range out.Files {
				for _, u := range f.Usages {
					switch {
					case u.Via != "":
						got[at(f.FilePath, u.Line)] = "via"
					case u.Inferred:
						got[at(f.FilePath, u.Line)] = "yes"
					case u.Kind == "call":
						got[at(f.FilePath, u.Line)] = "stored"
					}
				}
			}
			for _, u := range out.Unresolved {
				got[at(u.FilePath, u.Line)] = "open"
				assert.Contains(t, u.Text, "(")
			}
			assert.Equal(t, len(out.Unresolved), out.Ambiguous)
			for _, k := range slices.Sorted(maps.Keys(want)) {
				p, _, _ := strings.Cut(k, ":")
				var n int
				_, _ = fmt.Sscanf(k[len(p)+1:], "%d", &n)
				assert.Equal(t, want[k], got[k], "%s  %s", k, strings.TrimSpace(strings.Split(tc.files[p], "\n")[n-1]))
			}
		})
	}
}

// A long list of unknown receivers is cut, counted, and starts with the files
// that name the class.
func TestUnresolvedListIsShortAndRanked(t *testing.T) {
	v := newEnv(t, false, nil)
	files := map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "class Order:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n",
		"zz/near.py":       "from shop.models import Order\n\n\ndef near(o, k=Order):\n    o.save()\n",
		"zz/__init__.py":   "",
	}
	for i := range 30 {
		files[fmt.Sprintf("far/m%02d.py", i)] = "def far(x):\n    x.save()\n"
	}
	v.addFiles(t, files)
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "shop.models.Order.save"})
	var out struct {
		Unresolved []OpenCall
		Ambiguous  int `json:"ambiguous_by_name"`
	}
	data(t, r, &out)
	assert.Equal(t, 31, out.Ambiguous)
	require.Len(t, out.Unresolved, maxOpen)
	assert.Equal(t, "zz.near.near", out.Unresolved[0].Caller)
	assert.Contains(t, r.Message, "31 more relations")
	assert.Contains(t, r.Message, "check them")

	b, err := json.Marshal(v.hierarchy(t, "shop.models.Order.save"))
	require.NoError(t, err)
	assert.Contains(t, string(b), "31 more calls")
}

// The incoming tree has the same callers as rag_find_usages, marked the same.
func TestHierarchyFollowsReceiverTypes(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "class Order:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n",
		"shop/views.py":    "from shop.models import Item, Order\n\n\ndef one(o: Order):\n    o.save()\n\n\ndef two(i: Item):\n    i.save()\n\n\ndef top():\n    one(None)\n",
	})
	r := v.hierarchy(t, "shop.models.Order.save")
	var out struct{ Incoming *Node }
	data(t, r, &out)
	require.Len(t, out.Incoming.Children, 1, r.Message)
	c := out.Incoming.Children[0]
	assert.Equal(t, "shop.views.one", c.QualifiedName)
	assert.True(t, c.Inferred)
	assert.False(t, c.ByName)
	require.Len(t, c.Children, 1)
	assert.Equal(t, "shop.views.top", c.Children[0].QualifiedName)
	assert.False(t, c.Children[0].Inferred)
}

func (v *env) hierarchy(t *testing.T, symbol string) Response {
	t.Helper()
	r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": symbol})
	require.Equal(t, "ok", r.Status, r.Message)
	return r
}
