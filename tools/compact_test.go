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
		Unresolved []string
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
	assert.Equal(t, []string{"src/use.ts:8 Queue.task: task(task) { task.run(); } [likely]", "src/use.ts:7 Queue.any: any(x) { x.run(); }"}, out.Unresolved)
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
