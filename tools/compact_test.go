package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What an agent reads: one line per usage, as grep prints it, with the
// function around the call, paths from the root and the marks in brackets.
func TestUsagesAreOneLineEach(t *testing.T) {
	v := newEnv(t, false, nil)
	defer func(old bool) { fullRows = old }(fullRows)
	fullRows = false
	v.addFiles(t, map[string]string{
		"src/Task.ts":     "export default abstract class Task {\n  run() {}\n}\n",
		"src/MailTask.ts": "import Task from \"./Task\";\nexport default class MailTask extends Task {\n  run() {}\n}\n",
		"src/use.ts": "import Task from \"./Task\";\nimport MailTask from \"./MailTask\";\nexport class Other { run() {} }\n" +
			"export class Queue {\n  add(t: Task) { t.run(); }\n  mail(m: MailTask) { m.run(); }\n  any(x) { x.run(); }\n  task(task) { task.run(); }\n}\n",
	})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Task.run", "file_path": "src/Task.ts"})
	require.Equal(t, "ok", r.Status, r.Message)
	var out struct {
		Files []struct {
			FilePath string `json:"file_path"`
			Usages   []string
		}
		Unresolved []struct {
			FilePath string `json:"file_path"`
			Calls    []string
		}
	}
	data(t, r, &out)
	got := map[string][]string{}
	for _, f := range out.Files {
		got[f.FilePath] = f.Usages
	}
	assert.Equal(t, map[string][]string{
		"src/MailTask.ts": {"3 MailTask.run: run() {} [overrides]"},
		"src/use.ts":      {"5 Queue.add: add(t: Task) { t.run(); }", "6 Queue.mail: mail(m: MailTask) { m.run(); } [on MailTask]"},
	}, got, r.Message)
	require.Len(t, out.Unresolved, 1)
	assert.Equal(t, "src/use.ts", out.Unresolved[0].FilePath)
	assert.Equal(t, []string{"8 Queue.task: task(task) { task.run(); } [likely]", "7 Queue.any: any(x) { x.run(); }"}, out.Unresolved[0].Calls)
	assert.Contains(t, r.Message, "1 confirmed by the type of the receiver: Task or a class")
	for _, unused := range []string{"by_name", "ambiguous_by_name", "total", "truncated"} {
		assert.NotContains(t, r.Data, unused)
	}
	assert.NotContains(t, r.Data.(map[string]any)["symbol"], "id")
}

// The class of the receiver is in the row where the source shows it and it is
// another than the asked one: an agent opened the file to see it.
func TestRowsNameTheReceiversClass(t *testing.T) {
	v := newEnv(t, false, nil)
	defer func(old bool) { fullRows = old }(fullRows)
	fullRows = false
	v.addFiles(t, map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "from lib import Model\n\n\nclass Base(Model):\n    def total(self):\n        pass\n\n\nclass Order(Base):\n    def save(self):\n        pass\n\n\nclass Gift(Order):\n    pass\n",
		"shop/views.py": "from lib import Model\nfrom shop.models import Base, Gift, Order\n\n\ndef one(o: Order):\n    o.save()\n\n\ndef two(g: Gift):\n    g.save()\n\n\n" +
			"def three(b: Base):\n    b.save()\n\n\ndef four(m: Model):\n    m.save()\n",
	})
	r, _ := v.call(t, "rag_find_usages", map[string]any{"workspace_root": v.root, "symbol": "Order.save"})
	b, err := json.Marshal(r.Data)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"6 one: o.save()"`)
	assert.Contains(t, string(b), `"10 two: g.save() [a Gift]"`)
	assert.Contains(t, string(b), `"14 three: b.save() [a Base, by name]"`)
	assert.Contains(t, string(b), `"18 four: m.save() [a Model, by name]"`)
}

// Every request of an agent carries the tool definitions, eight or so per
// question, so they are part of the price of each answer.
func TestToolDefinitionsAreSmall(t *testing.T) {
	v := newEnv(t, false, nil)
	l, err := v.cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	b, err := json.Marshal(l.Tools)
	require.NoError(t, err)
	assert.Less(t, len(b), 5700)
}

// A search result is one line too, with the code under it when the answer
// carries code, and a line of the text search is as grep prints it.
func TestSearchResultsAreOneLineEach(t *testing.T) {
	v := newEnv(t, false, nil)
	defer func(old bool) { fullRows = old }(fullRows)
	fullRows = false
	v.addFiles(t, map[string]string{
		"shop/cart.py": "class Cart:\n    def close(self):\n        pass\n\n    def pay(self, sum):\n        self.total_field = sum\n",
	})
	var out struct{ Results, Grep []string }
	r, _ := v.call(t, "rag_search", map[string]any{"workspace_root": v.root, "query": "Cart.pay"})
	require.Equal(t, "ok", r.Status, r.Message)
	data(t, r, &out)
	require.Len(t, out.Results, 1)
	assert.Equal(t, "shop/cart.py:5-6 method Cart.pay [exact]\ndef pay(self, sum):\n        self.total_field = sum", out.Results[0])

	r, _ = v.call(t, "rag_search", map[string]any{"workspace_root": v.root, "query": "total_field"})
	data(t, r, &out)
	assert.Equal(t, []string{"shop/cart.py:6 self.total_field = sum"}, out.Grep)
}

// A chain that ends because the calls of the last name could not be tied says
// so and shows the likely ones; without it an agent took the end for the top.
func TestHierarchySaysWhereAChainMayGoOn(t *testing.T) {
	v := newEnv(t, false, nil)
	defer func(old bool) { fullRows = old }(fullRows)
	fullRows = false
	v.addFiles(t, map[string]string{
		"shop/__init__.py": "",
		"shop/models.py":   "def lock():\n    pass\n\n\nclass Order:\n    def close(self):\n        lock()\n\n\nclass Item:\n    def close(self):\n        pass\n",
		"shop/views.py":    "def one(order):\n    order.close()\n\n\ndef two(x):\n    x.close()\n",
		"shop/top.py":      "from shop.models import lock\n\n\ndef top():\n    lock()\n",
	})
	r, _ := v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": "lock", "depth": 3})
	d := r.Data.(map[string]any)
	assert.Equal(t, []any{"shop/models.py:6 Order.close: 1 likely calls; shop/views.py:2 one: order.close() [likely]"}, d["open_ends"])
	assert.Contains(t, r.Message, "1 chains may go on: the last symbol has no confirmed caller but likely ones, see data.open_ends")
	assert.NotContains(t, d["symbol"], "id")
	assert.Equal(t, "shop/models.py", d["symbol"].(map[string]any)["file_path"])

	r, _ = v.call(t, "rag_call_hierarchy", map[string]any{"workspace_root": v.root, "symbol": "lock", "depth": 1})
	assert.NotContains(t, r.Data, "open_ends")
	assert.Contains(t, r.Message, "the callers of the 2 symbols of the last level are not looked up")
}
