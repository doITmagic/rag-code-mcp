package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An agent greps the name again after an answer, to see whether it is
// complete: the answer says where every line with the name went, and shows
// those the index knows nothing about.
func TestTextCheckOfUsages(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "class Order:\n    def close(self):\n        pass\n\n\nclass Shop:\n    def close(self):\n        pass\n",
		"shop/views.py": "from shop.models import Order, Shop\n\n\n# close the order first\ndef one(o: Order):\n    (o\n     .close())\n\n\n" +
			"def two(s: Shop, x):\n    s.close()\n    x.close()\n\n\ndef three(o: Order):\n    return map(o.close, [1])\n",
		"shop/late.py":  "from shop.models import Shop\n\nlate = [Shop.close]\nShop().close()\n",
		"docs/close.md": "# How to close\n\nUse close.\n",
		"shop/calm.py":  "from shop.models import Order\n\n\ndef calm(o: Order):\n    o.pause()\n",
	})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Order.close"})
	require.Equal(t, "ok", r.Status, r.Message)
	assert.Contains(t, r.Message, `; text check: "close" is on 9 lines of the python files: 1 in this list, 1 in data.unresolved, 1 of other symbols of that name (Shop.close), 3 declarations, imports, comments or other text, 3 not known to the index, in data.text_only`)
	var out struct {
		TextOnly []string `json:"text_only"`
	}
	data(t, r, &out)
	assert.Equal(t, []string{"shop/late.py:4 Shop().close()", "shop/late.py:3 late: late = [Shop.close]", "shop/views.py:16 three: return map(o.close, [1])"}, out.TextOnly)

	v.addFiles(t, map[string]string{"shop/late.py": "", "shop/views.py": "from shop.models import Order\n\n\ndef one(o: Order):\n    o.close()\n"})
	r, _ = v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Order.close"})
	assert.Contains(t, r.Message, `; text check: "close" is on 3 lines of the python files: 1 in this list, 2 declarations, imports, comments or other text: a grep finds nothing more`)
	assert.NotContains(t, r.Data, "text_only")
}

func TestTextUse(t *testing.T) {
	for line, use := range map[string]bool{
		"await new UploadTask().run({":            true,
		".run({ userId: user.id })":               true,
		"h.app.trail?.run<T>();":                  true,
		"$this->run($x);":                         true,
		"Task::run();":                            true,
		"http.HandleFunc(path, s.run)":            true,
		"tasks.run.delay(1)":                      true,
		`@patch("shop.tasks.run")`:                true,
		`mock.patch("shop.tasks.run.delay")`:      true,
		`spyOn(Task.prototype, "run")`:            true,
		`Route::get('/x', 'TaskController@run');`: true,
		"run() // starts it":                      false, // a method needs its object
		"stop() // before x.run()":                false,
		"stop()  # before x.run()":                false,
		`log("the task will run now")`:            false,
		`log("it's done"); log("x.run failed")`:   false,
		`'icon' => 'bi-run',`:                     false,
		"parsed.run = other":                      false,
		"if parsed.run == other {":                false,
		"run, err := start()":                     false,
		"or run a different browser":              false,
		"x.rerun()":                               false,
		`log("don't", x.run())`:                   true,
		"log(`before ${x.run()}`)":                true,
	} {
		assert.Equal(t, use, textUse(line, "run", true), line)
	}
	for line, use := range map[string]bool{
		"run(1)":                true,
		"router.use(run)":       true,
		"onClick={run}":         true,
		"run.delay_on_commit(":  true,
		"if run is None:":       false,
		"run: list[int] | None": false,
		"run=result.ids,":       false,
		"run = start()":         false,
	} {
		assert.Equal(t, use, textUse(line, "run", false), line)
	}
}

// Prose in a docstring and the names of an import over several lines are not
// uses; both need the lines above.
func TestTextUseNeedsTheLinesAbove(t *testing.T) {
	py := []string{"from shop import (", "    Order,", "    run,", ")", "def f():", `    """Starts.`, "    run() starts it", `    """`, "    run()", "    start(", "        run,", "    )", `    """One line."""`, "    run()"}
	for n, want := range map[int]bool{3: true, 7: true, 9: false, 11: false, 14: false} {
		assert.Equal(t, want, noCode(py, n, "python"), n)
	}
	assert.True(t, noCode([]string{"import {", "  type Order,", "  run,", `} from "./shop";`}, 3, "javascript"))
	assert.True(t, noCode([]string{"/*", "  run() starts it", "*/"}, 2, "javascript"))
	assert.False(t, noCode([]string{`const all = "src/*";`, "run()"}, 2, "javascript"))
}

// A call in a member or constant that is no symbol of the index (a throttled
// function, an action object) says whose code it is: without it an agent
// answered "no other caller" or opened the file.
func TestTextOnlyLinesNameWhatHoldsThem(t *testing.T) {
	v := newEnv(t, false, nil)
	v.addFiles(t, map[string]string{
		"src/portal.ts": "export class Portal {\n  cast(n: number) {}\n}\n",
		"src/collab.ts": "import { Portal } from './portal';\nimport { throttle } from 'x';\n\nexport class Collab {\n  portal = new Portal();\n\n" +
			"  queue = throttle(() => {\n    this.portal.cast(\n      1,\n    );\n  }, 10);\n}\n\n" +
			"export const action = register({\n  perform: () => {\n    const p = new Portal();\n    p.cast(2);\n  },\n});\n",
		"shop/__init__.py": "",
		"shop/models.py":   "class Order:\n    def close(self):\n        pass\n\n\ndef end(o: Order):\n    o.close()\n",
		"shop/late.py":     "from shop.models import Order\n\n\nclass Late:\n    done = [Order.close]\n\n    def run(self):\n        x = [Order.close]\n\n\nOrder.close()\n",
		"app/Order.php":    "<?php\nclass Order {\n  public function shut() {}\n  public function end() {\n    $this->shut();\n  }\n}\n",
		"app/late.php":     "<?php\nclass Late {\n  public function run() {\n    return [Order::class, 'shut'];\n  }\n}\n",
	})
	ask := func(symbol string) []string {
		r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": symbol})
		var out struct {
			TextOnly []string `json:"text_only"`
		}
		data(t, r, &out)
		return out.TextOnly
	}
	assert.Equal(t, []string{"src/collab.ts:8 Collab.queue: this.portal.cast("}, ask("Portal.cast"))
	assert.Equal(t, []string{"shop/late.py:11 Order.close()", "shop/late.py:5 Late.done: done = [Order.close]", "shop/late.py:8 Late.run: x = [Order.close]"}, ask("Order.close"))
	assert.Equal(t, []string{"app/late.php:4 Late.run: return [Order::class, 'shut'];"}, ask("Order.shut"))
}
