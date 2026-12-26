package tools

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/doITmagic/rag-code-mcp/v2/parser/python"
)

var receiverMark = regexp.MustCompile(`(?://|#) (yes|via|stored|open|no)$`)

var pythonNames = map[string]string{
	"shop/__init__.py":   "",
	"legacy/__init__.py": "",
	"legacy/models.py":   "class Order:\n    def save(self):\n        pass\n",
	"shop/models.py":     "class Order:\n    def save(self):\n        pass\n",
	"shop/imports.py": `from shop.models import Order


def a(
    x,
):
    from legacy.models import Order
    return Order


def b() -> Order:
    pass


try:
    from shop.models import Order as Either
except ImportError:
    from legacy.models import Order as Either


def c() -> Either:
    pass
`,
	"shop/views.py": `from shop.imports import b, c

try:
    from shop.models import Order
except ImportError:
    class Order:
        pass


def imports(x: Order):
    b().save()  # yes
    c().save()  # open


def local(n):
    from legacy.models import Order as Old

    def inner(o: Old):
        o.save()  # no
`,
}

// Each call line of the sources says what the answer for the asked symbol has
// to make of it: "yes" a type_checked usage, "via" one through an interface,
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
        self.save()  # via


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
		"go iteration": {"store.DB.Close", map[string]string{
			"go.mod": "module m\n\ngo 1.23\n",
			"store/store.go": `package store

type DB struct{ n int }

func (d *DB) Close() error { return nil }

type Mem struct{}

func (m *Mem) Close() error { return nil }
`,
			"app/app.go": `package app

import (
	"encoding/json/v2"
	"iter"
	"net"
	"net/url"

	lru "github.com/hashicorp/golang-lru/v2"
	"m/store"
)

type hub struct {
	conns map[*store.DB]*store.Mem
	ch    chan *store.DB
	mems  chan *store.Mem
	cache *lru.Cache[string, *store.DB]
}

func (h *hub) run(unknown any, q url.Values) {
	for c := range h.conns {
		c.Close() // yes
	}
	for c, m := range h.conns {
		c.Close() // yes
		m.Close() // no
	}
	for c := range h.ch {
		c.Close() // yes
	}
	for c := range h.mems {
		c.Close() // no
	}
	for c := range seq() {
		c.Close() // yes
	}
	for c, m := range seq2() {
		c.Close() // yes
		m.Close() // no
	}
	for c := range lib.All() {
		c.Close() // open
	}
	for i := range []*store.DB{} {
		i.Close() // no
	}
	for i := range 3 {
		i.Close() // no
	}
	for i := range q {
		i.Close() // no
	}
	cache, _ := lru.New[string, *store.DB](10)
	d, _ := cache.Get("x")
	d.Close() // open
	e, _ := h.cache.Get("x")
	e.Close() // open
	n, _ := lru.New[string, int](10)
	f, _ := n.Get("x")
	f.Close() // no
	select {
	case c, ok := <-h.ch:
		_ = ok
		c.Close() // yes
	}
	var a, b = store.Mem{}, &store.DB{}
	a.Close() // no
	b.Close() // yes
	arr := [2]*store.DB{}
	arr[0].Close() // yes
	arr[0:1][0].Close() // yes
	made := make(map[string]*store.DB)
	made["x"].Close() // yes
	got, ok := made["x"]
	_ = ok
	got.Close() // yes
	pick := func(p *store.DB, rest ...*store.Mem) {
		p.Close() // stored
		rest[0].Close() // no
	}
	pick(nil)
	unknown.(*store.DB).Close() // yes
	append(h.list(), nil)[0].Close() // yes
	var g store.DB
	switch g := unknown.(type) {
	case *store.Mem:
		g.Close() // no
	}
	g.Close() // yes
	switch w := unknown.(type) {
	case json.Marshaler:
		w.Close() // open
	case net.PacketConn:
		w.Close() // open
	case url.Error:
		w.Close() // no
	}
}

func (h *hub) list() (all []*store.DB) { return nil }

func seq() iter.Seq[*store.DB] { return nil }

func seq2() iter.Seq2[*store.DB, *store.Mem] { return nil }
`}},
		"python names": {"shop.models.Order.save", pythonNames},
		"python names, the other class": {"legacy.models.Order.save", map[string]string{
			"shop/models.py": pythonNames["shop/models.py"], "legacy/models.py": pythonNames["legacy/models.py"], "shop/imports.py": pythonNames["shop/imports.py"],
			"shop/__init__.py": "", "legacy/__init__.py": "",
			"shop/views.py": `from shop.imports import b, c


def imports():
    b().save()  # no
    c().save()  # open
`}},
		"python narrowing": {"shop.models.Order.save", map[string]string{
			"shop/__init__.py": "",
			"shop/models.py": `from contextlib import contextmanager
from typing import Protocol, overload

import typing_extensions
from django.db import models


class Order(models.Model):
    def save(self):
        pass

    def __enter__(self) -> "Order":
        return self


class Special(Order):
    def save(self):
        pass


class Item:
    def save(self):
        pass

    def __enter__(self):
        return Order()


class Savable(Protocol):
    def save(self) -> None: ...


class Lockable(typing_extensions.Protocol):
    def save(self) -> None: ...


class Concrete(Savable):
    def save(self) -> None:
        pass


class Box:
    def __init__(self):
        self.held = Order()


@overload
def pick(n: int) -> Item: ...
@overload
def pick(n: str) -> Order: ...
def pick(n) -> Order | Item:
    return n


def either(n):
    return n


def make():
    return Order()


def orders() -> list[Order]:
    return []


if make:
    def branch() -> Order:
        return Order()
else:
    def branch() -> Item:
        return Item()


current = Order()
`,
			"shop/views.py": `from typing import ContextManager

from shop.models import Box, Concrete, Item, Lockable, Order, Savable, Special, branch, current, make, orders, pick


def protocols(a: Savable, b: Lockable, c: Concrete):
    a.save()  # open
    b.save()  # open
    c.save()  # no


def matched(o: Order, e: Order, f: Order, g: Order):
    match o:
        case Special():
            o.save()  # open
    if type(e) is Special:
        e.save()  # open
    if f.__class__ == Special:
        f.save()  # open
    if type(g) is Order:
        g.save()  # yes
    [o.save() for o in orders() if isinstance(o, Special)]  # open
    for s in [o for o in orders() if isinstance(o, Special)]:
        s.save()  # open


def nonloc():
    x = make()

    def change():
        nonlocal x
        x = Item()
        x.save()  # open

    change()
    x.save()  # open


def own():
    x = make()

    def change():
        x = Item()
        x.save()  # no

    change()
    x.save()  # yes


def outside():
    box = Box()
    box.held.save()  # open
    box.held = Item()


def held(box: Box):
    box.held.save()  # yes
    pick(1).save()  # open
    branch().save()  # open


def reset():
    global current
    current = Item()
    c = current
    c.save()  # open


def entered(item: Item, m: ContextManager[Order]):
    with m as x:
        x.save()  # open
    with open("f") as f:
        f.save()  # no
    with make() as o:
        o.save()  # yes
    with item as i:
        i.save()  # yes
    Order.objects.get(id=1).save()  # yes
    for o in Order.objects.filter(id=1):
        o.save()  # yes


def expressions(d: dict[str, Order], t: tuple[Item, Order], n):
    d["x"].save()  # yes
    d.get("x").save()  # yes
    for k, v in d.items():
        v.save()  # yes
    for k in d:
        k.save()  # open
    for i, o in enumerate(orders()):
        o.save()  # yes
    for z, y in zip(orders(), [Item()]):
        z.save()  # yes
        y.save()  # no
    first, second = t
    first.save()  # no
    second.save()  # yes
    (make() if n else Order()).save()  # yes
    (n or Order()).save()  # open
    if (w := make()):
        w.save()  # yes
    p, q = make(), Item()
    p.save()  # yes
    q.save()  # no
    next(iter(orders())).save()  # yes
    orders()[0].save()  # yes
`}},
		"javascript": {"src/cursor.Cursor.set", map[string]string{
			"src/cursor.js": `export class Cursor {
  set(name) {}
}

export class Other {
  set(name) {}
}

export function make() {
  return new Cursor();
}

export class App {
  held = new Cursor();
  kept = new Cursor();
  constructor() { this.x = new Cursor(); }
  swap() { this.held = new Other(); }
  use() {
    this.held.set("a"); // open
    this.kept.set("a"); // yes
    this.x.set("b"); // yes
  }
}
`,
			"src/app.js": `import { make, Other } from "./cursor";

const { set } = make();
const cur = make();

export function top() {
  set("a"); // open
  cur.set("a"); // yes
}

export function reassigned(list, others) {
  let c = make();
  ({ c } = list);
  c.set("a"); // open
  let d = make();
  for (d of list) {}
  d.set("a"); // open
  let e = make();
  e ??= new Other();
  e.set("a"); // open
  let f = make();
  f = make();
  f.set("a"); // yes
}

export function param(g = make()) {
  g = new Other();
  g.set("a"); // open
}

export function scoped(others) {
  const h = make();
  for (const h of others) {}
  h.set("a"); // yes
}
`,
			"src/bare.js": `export function bare() {
  set("a"); // no
}
`}},
		"typescript narrowing": {"src/cursor.Cursor.set", map[string]string{
			"src/cursor.ts": `export class Cursor {
  set(name: string) {}
}
export class Special extends Cursor {
  set(name: string) {}
}
export class Slot {
  set(name: string) {}
}
export class Collection<T> {
  get(i: number): Slot { return new Slot(); }
  shift(): Slot { return new Slot(); }
}
export type Alias = Cursor;
export function isSpecial(c: Cursor): c is Special { return true; }
export function isBusy(c: Cursor): boolean { return true; }
`,
			"src/app.ts": `import { Alias, Cursor, Special, Collection, isBusy, isSpecial } from "./cursor";

export function use(d: Collection<Cursor>, e: Cursor[], f: Cursor, m: Map<string, Cursor>, a: Alias) {
  d.get(0).set("a"); // no
  d.shift().set("a"); // no
  m.get("a").set("a"); // yes
  a.set("a"); // yes
  e.filter(isSpecial).forEach((x) => x.set("a")); // open
  e.find((y) => y instanceof Special).set("a"); // open
  e.filter((y) => isSpecial(y)).forEach((x) => x.set("a")); // open
  e.filter((y): y is Special => true).forEach((x) => x.set("a")); // open
  e.filter(isBusy).forEach((x) => x.set("a")); // yes
  if (f.constructor === Special) {
    f.set("a"); // open
  }
  for (const [k, v] of m) {
    v.set("a"); // yes
  }
  (a as unknown as Cursor).set("a"); // yes
  (a as any).set("a"); // open
  (isBusy(f) ? f : new Cursor()).set("a"); // yes
  (f ?? new Special()).set("a"); // open
  [f, new Cursor()][0].set("a"); // yes
  const { at: [g], ...rest } = { at: e };
  g.set("a"); // open
  rest.set("a"); // open
  f!.set("a"); // yes
}
`}},
		"php assignments": {`App\Repos\BaseRepo.update`, map[string]string{
			"app/Repos/BaseRepo.php": `<?php
namespace App\Repos;

use Illuminate\Database\Eloquent\Model;

class BaseRepo extends Model
{
    public function update(string $x) {}
}
`,
			"app/Repos/Other.php": `<?php
namespace App\Repos;

class Other
{
    public function update(string $x) {}
}
`,
			"app/Http/C.php": `<?php
namespace App\Http;

use App\Repos\BaseRepo;
use App\Repos\Other;

class C
{
    /**
     * @param BaseRepo $doc
     * @param Other[] $others
     */
    public function run($doc, $others, $any)
    {
        $doc->update('x'); // yes
        array_map(fn($doc) => $doc->update('x'), $others); // open
        array_map(function ($doc) {
            $doc->update('y'); // open
        }, $others);
        /** @var BaseRepo $x */
        $x = foo();
        $x = new Other();
        $x->update('x'); // open
        /** @var BaseRepo $y */
        $y = foo();
        $y->update('x'); // yes
        /** @var BaseRepo $z */
        foreach ($any as $z) {
            $z->update('x'); // yes
        }
        /** @var BaseRepo $any */
        $any->update('x'); // yes
        array_map(function ($n) use ($doc) {
            $doc->update('n'); // yes
            $others->update('n'); // open
        }, $others);
        $either = $any ? $doc : new Other();
        $either->update('x'); // open
        $same = $any ?? $doc;
        $same->update('x'); // yes
        [$doc][0]->update('x'); // yes
        $all = ['a' => $doc, 'b' => $doc];
        $all['a']->update('x'); // yes
        try {
            $this->run(1, 2, 3);
        } catch (\Exception $doc2) {
            $doc2->update('x'); // open
        }
    }

    public function refs($r, $q)
    {
        $s = $this->mk();
        $f = function () use (&$s) { $s = new Other(); };
        $f();
        $s->update('x'); // open
        $t = $this->mk();
        $g = function () use ($t) { $t = new Other(); };
        $t->update('x'); // yes
        BaseRepo::query()->first()->update('x'); // yes
        BaseRepo::where('a', 1)->get()->each(function ($b) {
            $b->update('x'); // open
        });
    }

    private function mk(): BaseRepo { return new BaseRepo(); }
}
`}},
		"go bare calls on the line": {"m.Queue.len", map[string]string{
			"go.mod": "module m\n\ngo 1.22\n",
			"q.go": `package m

type Queue struct{}

func (q *Queue) len() int { return 0 }

type Stack struct{}

func (s *Stack) len() int { return 0 }

type Pool struct {
	q *Queue
	s *Stack
}

func NewPool() *Pool { return nil }
`,
			"use.go": `package m

func use(xs []int) int {
	p := NewPool()
	a := len(xs) + p.q.len() // yes
	b := len(xs) + p.s.len() // no
	return a + b
}

func closure() int {
	p := NewPool()
	len := func() int { return 1 }
	return len() + p.q.len() // yes
}
`}},
		"go build variants": {"m.LinuxH.Flush", map[string]string{
			"go.mod": "module m\n\ngo 1.22\n",
			"plat.go": `package m

type LinuxH struct{}

func (h *LinuxH) Flush() error { return nil }

type WinH struct{}

func (h *WinH) Flush() error { return nil }
`,
			"conn_linux.go":   "package m\n\ntype conn struct {\n\th    *LinuxH\n\tboth *LinuxH\n}\n\nfunc (c *conn) handle() *LinuxH { return c.h }\n\nfunc (c *conn) same() *LinuxH { return c.h }\n",
			"conn_windows.go": "package m\n\ntype conn struct {\n\th    *WinH\n\tboth *LinuxH\n}\n\nfunc (c *conn) handle() *WinH { return c.h }\n\nfunc (c *conn) same() *LinuxH { return c.both }\n",
			"use_windows.go": `package m

func (c *conn) stop() {
	c.handle().Flush() // open
	c.h.Flush() // open
	c.same().Flush() // yes
	c.both.Flush() // yes
}
`}},
		"go receiver type parameters": {"m.Node.Do", map[string]string{
			"go.mod": "module m\n\ngo 1.22\n",
			"a.go": `package m

type Doer interface{ Do() int }

type Node struct{ v int }

func (n *Node) Do() int { return n.v }

type Other struct{}

func (o *Other) Do() int { return 0 }

type Cache[K comparable, Node Doer] struct{ last Node }

func (c *Cache[K, Node]) Last() Node { return c.last }

func (c *Cache[K, Node]) Get(k K) (Node, bool) { return c.last, true }

func (c *Cache[K, Node]) Run() int {
	var n Node
	return n.Do() // open
}

func useCache(c *Cache[int, *Other]) int {
	v, _ := c.Get(1)
	v.Do() // open
	return c.Last().Do() // open
}
`}},
		"go field over a promoted method": {"m.Base.Do", map[string]string{
			"go.mod": "module m\n\ngo 1.22\n",
			"a.go": `package m

type Base struct{}

func (b *Base) Do() int { return 0 }

type Other struct{}

func (o *Other) Do() int { return 0 }

type Plain struct{ *Base }

type FieldWins struct {
	Do func() int
	*Base
}

func makePlain() *Plain { return nil }

func makeField() *FieldWins { return nil }
`,
			"use.go": `package m

func use() {
	makePlain().Do() // yes
	makeField().Do() // open
}
`}},
		"go byte order mark": {"a.Base.Do", map[string]string{
			"go.mod":      "module m\n\ngo 1.22\n",
			"a/a.go":      "package a\n\ntype Base struct{}\n\nfunc (b *Base) Do() int { return 0 }\n\nfunc NewBase() *Base { return nil }\n",
			"a/a_test.go": "\ufeffpackage a_test\n\ntype Base struct{}\n\nfunc (b *Base) Do() int { return 0 }\n\nfunc NewBase() *Base { return nil }\n",
			"a/b_test.go": "\ufeffpackage a_test\n\nfunc use() {\n\tNewBase().Do() // no\n}\n",
		}},
		"python byte order mark": {"shop.models.Order.save", map[string]string{
			"shop/__init__.py": "",
			"shop/models.py":   "class Order:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n\n\ndef make() -> Order:\n    pass\n",
			"shop/views.py":    "\ufefffrom shop.models import make\n\n\ndef one():\n    make().save()  # yes\n",
		}},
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
			confirmed, via := 0, 0
			for _, f := range out.Files {
				for _, u := range f.Usages {
					if u.On != "" || u.Kind == relOverrides { // TestUsagesOfOverriddenMethod
						continue
					}
					if u.Via != "" {
						via++
					} else if !u.ByName {
						confirmed++
					}
					switch {
					case u.Via != "":
						got[at(f.FilePath, u.Line)] = "via"
					case u.TypeChecked:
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
			assert.Equal(t, confirmed > 0, strings.Contains(r.Message, fmt.Sprintf("; %d confirmed by ", confirmed)), r.Message)
			assert.Equal(t, via > 0, strings.Contains(r.Message, fmt.Sprintf("; %d are calls of the method it implements or overrides", via)), r.Message)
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
	require.Len(t, out.Unresolved, 31, "all of them, or an agent looks the rest up")
	assert.Equal(t, "zz.near.near", out.Unresolved[0].Caller)
	assert.Contains(t, r.Message, "not in this list: 31 other calls")
	assert.Contains(t, r.Message, "see data.unresolved")

	b, err := json.Marshal(v.hierarchy(t, "shop.models.Order.save"))
	require.NoError(t, err)
	assert.Contains(t, string(b), "not in this tree: 31 other calls")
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
	var out struct{ Incoming *Tree }
	data(t, r, &out)
	require.Len(t, out.Incoming.Callers, 1, r.Message)
	c := out.Incoming.Callers[0]
	assert.Equal(t, "shop.views.one", c.QualifiedName)
	assert.True(t, c.TypeChecked)
	assert.False(t, c.ByName)
	require.Len(t, c.Callers, 1)
	assert.Equal(t, "shop.views.top", c.Callers[0].QualifiedName)
	assert.False(t, c.Callers[0].TypeChecked)
}

// A function that calls the asked method hundreds of times is one caller:
// joining a copy of it per call took minutes and gigabytes.
func TestHierarchyCountsACallerOnce(t *testing.T) {
	v := newEnv(t, false, nil)
	const calls = 400
	v.addFiles(t, map[string]string{
		"go.mod":     "module m\n\ngo 1.22\n",
		"lib/lib.go": "package lib\n\ntype A struct{}\n\nfunc (a *A) Hit(s string) {}\n\ntype B struct{}\n\nfunc (b *B) Hit(s string) {}\n\nfunc NewA() *A { return nil }\n\nfunc Name(i int) string { return \"\" }\n",
		"g/g.go":     "package g\n\nimport \"m/lib\"\n\nfunc Giant() {\n\ta := lib.NewA()\n" + strings.Repeat("\ta.Hit(\"i\")\n\tprintln(lib.Name(1), lib.Name(2))\n", calls) + "}\n",
	})
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r := v.hierarchy(t, "lib.A.Hit")
	runtime.ReadMemStats(&after)
	var out struct{ Incoming *Tree }
	data(t, r, &out)
	require.Len(t, out.Incoming.Callers, 1, r.Message)
	assert.Equal(t, "m/g.Giant", out.Incoming.Callers[0].QualifiedName)
	assert.True(t, out.Incoming.Callers[0].TypeChecked)
	assert.Less(t, (after.TotalAlloc-before.TotalAlloc)>>20, uint64(200), "MB allocated for one question")
}

// Calls of a deleted file are neither counted nor listed.
func TestUnresolvedSkipsDeletedFiles(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "class Order:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n",
		"shop/gone.py":     "def go(x):\n    x.save()\n",
	})
	require.NoError(t, os.Remove(filepath.Join(v.root, "shop/gone.py")))
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "shop.models.Order.save"})
	var out struct {
		Unresolved []OpenCall
		Ambiguous  int `json:"ambiguous_by_name"`
	}
	data(t, r, &out)
	assert.Zero(t, out.Ambiguous, r.Message)
	assert.Empty(t, out.Unresolved)
}

// A tree takes about 100 times its source, so those of judged callers go, and
// the declarations read for them stay under maxHeld.
func TestTreesAreDropped(t *testing.T) {
	v := newEnv(t, false, nil)
	body := strings.Repeat("    y = [a + b for a, b in zip(1, 2) if a]\n", 50)
	files := map[string]string{"shop/__init__.py": "", "shop/models.py": "class Order:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n"}
	for i := range 30 {
		files[fmt.Sprintf("far/m%d.py", i)] = fmt.Sprintf("from shop.models import Order\n\n\ndef make%d():\n%s    return Order()\n\n\ndef far():\n%s    make%d().save()\n", i, body, body, i)
	}
	v.addFiles(t, files)
	w, err := v.e.Workspace(v.root)
	require.NoError(t, err)
	syms, err := w.Scroll(t.Context(), store.Filter{QualifiedName: "shop.models.Order.save"}, 1)
	require.NoError(t, err)
	ps, _, err := unresolved(t.Context(), w, &syms[0].Symbol)
	require.NoError(t, err)
	require.Len(t, ps, 30)
	r := newReceivers(t.Context(), w)
	r.held = maxHeld - 20<<10 // nearly full: the trees so far go once
	yes, _ := r.classify(&syms[0].Symbol, ps)
	assert.Len(t, yes, 30)
	held := 0
	for _, u := range r.units {
		if held += len(u.src); u.sym.Name == "far" {
			t.Fatal("the tree of a caller is kept")
		}
	}
	assert.Equal(t, held, r.held)
}

func (v *env) hierarchy(t *testing.T, symbol string) Response {
	t.Helper()
	r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": symbol})
	require.Equal(t, "ok", r.Status, r.Message)
	return r
}

// A small local model read "worked out from the receiver's type, marked
// inferred" as "the type is unknown", dropped a complete list and went on for
// 34 calls. The answer says that these usages are confirmed, keeps the open
// calls apart from them, and names the tool that follows the chain.
func TestAnswerSaysWhatIsConfirmed(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "class Order:\n    def save(self):\n        pass\n\n\nclass Item:\n    def save(self):\n        pass\n",
		"shop/views.py":    "from shop.models import Item, Order\n\n\ndef one(o: Order):\n    o.save()\n\n\ndef two(x):\n    x.save()\n",
	})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "shop.models.Order.save"})
	assert.Contains(t, r.Message, "1 usages in 1 files; 1 confirmed by the type of the receiver: Order or a class that inherits this method")
	assert.Contains(t, r.Message, `; not in this list: 1 other calls named "save" whose receiver type is unknown or only a base class, see data.unresolved`)
	assert.Contains(t, r.Message, "direct callers only: rag_call_hierarchy follows the chain above them")
	assert.NotContains(t, fmt.Sprint(r.Data), "inferred")

	h := v.hierarchy(t, "shop.models.Order.save")
	assert.Contains(t, h.Message, "incoming: 1 direct callers")
	assert.NotContains(t, h.Message, "by name", "every caller is confirmed")
	assert.Contains(t, h.Message, `not in this tree: 1 other calls named "save" whose receiver type is unknown or only a base class`)
	assert.NotContains(t, fmt.Sprint(h.Data), "inferred")
}

// The tree is short and in the order that matters: code before tests, paths
// from the root, no ids, and callers named callers. The chain through the code
// is there even when the tests alone would fill the node cap.
func TestHierarchyPutsCodeBeforeTests(t *testing.T) {
	v := newEnv(t, false, nil)
	var tests strings.Builder
	tests.WriteString("package a\n\n")
	for i := range 45 {
		fmt.Fprintf(&tests, "func Aid%02d() { stop() }\n\nfunc Use%02dA() { Aid%02d() }\n\nfunc Use%02dB() { Aid%02d() }\n\n", i, i, i, i, i)
		fmt.Fprintf(&tests, "func Gc%02d() { stopGC() }\n\n", i)
	}
	for i := range 10 {
		fmt.Fprintf(&tests, "func Zed%02d() { zed() }\n\n", i)
	}
	v.addFiles(t, map[string]string{
		"go.mod":      "module m\n\ngo 1.22\n",
		"a/z.go":      "package a\n\nfunc stop() {}\n\nfunc stopGC() { stop() }\n\nfunc zed() { stopGC() }\n\nfunc Public() { zed() }\n\nfunc Top() { Public() }\n",
		"a/a_test.go": tests.String(),
	})
	r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": "m/a.stop", "depth": 4})
	require.Equal(t, "ok", r.Status, r.Message)
	var out struct{ Incoming *Tree }
	data(t, r, &out)
	require.Len(t, out.Incoming.Callers, 46)
	first := out.Incoming.Callers[0]
	assert.Equal(t, "m/a.stopGC", first.QualifiedName)
	assert.Equal(t, filepath.Join("a", "z.go"), first.FilePath)
	assert.Empty(t, first.ID)
	require.NotEmpty(t, first.Callers)
	require.NotEmpty(t, first.Callers[0].Callers)
	public := first.Callers[0].Callers[0]
	assert.Equal(t, "m/a.Public", public.QualifiedName)
	require.NotEmpty(t, public.Callers)
	assert.Equal(t, "m/a.Top", public.Callers[0].QualifiedName)
	assert.Contains(t, r.Message, "callers in test files come last")
	assert.Contains(t, r.Message, "incoming capped at 100 nodes")
	assert.Contains(t, r.Message, "incoming: 46 direct callers")

	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "m/a.stop"})
	var u struct{ Files []FileUsages }
	data(t, r, &u)
	require.Len(t, u.Files, 2)
	assert.Equal(t, "z.go", filepath.Base(u.Files[0].FilePath), "code before tests")

	r, _ = v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": "m/a.Public", "direction": "outgoing"})
	var down struct{ Outgoing *Tree }
	data(t, r, &down)
	require.Len(t, down.Outgoing.Callees, 1)
	assert.Empty(t, down.Outgoing.Callers)
	assert.Equal(t, "m/a.zed", down.Outgoing.Callees[0].QualifiedName)
	assert.Contains(t, r.Message, "outgoing: 1 direct callees")
}

// A base class calls a method that only its subclasses have (a hook): the call
// runs theirs, so the chain goes on through it instead of ending without a word.
func TestHooksOfABaseClass(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"src/base.ts":      "export abstract class Mail {\n  protected before?(n: number): void;\n\n  send() {\n    this.before?.(1);\n  }\n}\n",
		"src/news.ts":      "import { Mail } from './base';\nimport { lock } from './lock';\n\nexport class News extends Mail {\n  protected before(n: number) {\n    lock();\n  }\n}\n",
		"src/lock.ts":      "export function lock() {}\n",
		"shop/__init__.py": "",
		"shop/base.py": "class Step:\n    def run(self):\n        self.handle()\n\n\nclass Pack(Step):\n    def handle(self):\n        pass\n\n\n" +
			"class Ship(Step):\n    def handle(self):\n        pass\n",
		"shop/lib.py": "from ext import View\n\n\nclass Page(View):\n    def show(self):\n        self.render()\n\n\nclass Home(Page):\n    def render(self):\n        pass\n\n\nclass Other:\n    def render(self):\n        pass\n",
	})
	usages := func(symbol string) (string, []Usage, []OpenCall) {
		r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": symbol})
		var out struct {
			Files      []FileUsages
			Unresolved []OpenCall
		}
		data(t, r, &out)
		var all []Usage
		for _, f := range out.Files {
			all = append(all, f.Usages...)
		}
		return r.Message, all, out.Unresolved
	}
	for symbol, via := range map[string]string{"News.before": "src/base.Mail", "Pack.handle": "shop.base.Step", "Ship.handle": "shop.base.Step"} {
		msg, got, open := usages(symbol)
		if assert.Len(t, got, 1, "%s: %s", symbol, msg) {
			assert.Equal(t, via, got[0].Via, symbol)
		}
		assert.Empty(t, open, symbol)
	}
	_, got, open := usages("Home.render")
	assert.Empty(t, got, "the library's View may have a render of its own")
	assert.Len(t, open, 1)

	r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": "lock", "depth": 3})
	assert.Contains(t, fmt.Sprint(r.Data), "src/base.Mail.send")
}

// A call on an object declared with a class above the asked method's may run
// it, in TypeScript and Python as in PHP: marked via that class.
func TestCallsOnTheTypeAbove(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"src/find.ts": "export abstract class Finder {\n  abstract find(q: string): string[];\n}\n\nexport class PgFinder extends Finder {\n  find(q: string) { return [q]; }\n}\n\n" +
			"export class Other {\n  find(q: string) { return []; }\n}\n",
		"src/use.ts":       "import { Finder } from './find';\n\nexport function use(f: Finder) {\n  return f.find('x');\n}\n",
		"shop/__init__.py": "",
		"shop/find.py": "class Finder:\n    def look(self):\n        pass\n\n\nclass PgFinder(Finder):\n    def look(self):\n        pass\n\n\n" +
			"class Mixin:\n    def look(self):\n        pass\n\n\nclass Both(PgFinder, Mixin):\n    pass\n",
		"shop/use.py": "from shop.find import Finder, Mixin\n\n\ndef use(f: Finder):\n    return f.look()\n\n\ndef mix(m: Mixin):\n    return m.look()\n",
	})
	for symbol, want := range map[string][]string{"PgFinder.find": {"use via src/find.Finder"}, "PgFinder.look": {"use via shop.find.Finder"}} {
		r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": symbol})
		var out struct{ Files []FileUsages }
		data(t, r, &out)
		var got []string
		for _, f := range out.Files {
			for _, u := range f.Usages {
				got = append(got, shortName(u.Caller)+" via "+u.Via)
			}
		}
		assert.Equal(t, want, got, "%s: %s", symbol, r.Message)
	}
}
