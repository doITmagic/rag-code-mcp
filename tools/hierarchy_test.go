package tools

import (
	"encoding/json"
	"slices"
)

// Tree is an answer of rag_call_hierarchy with each group hung under the
// symbol it belongs to, as the tests walk it.
type Tree struct {
	Node
	Callers, Callees []*Tree
}

func (t *Tree) UnmarshalJSON(b []byte) error {
	var groups []Group
	if err := json.Unmarshal(b, &groups); err != nil {
		return err
	}
	*t = Tree{}
	listed := []*Tree{t}
	for i, g := range groups {
		if i == 0 {
			t.QualifiedName, t.FilePath = g.CallersOf+g.CalleesOf, g.FilePath
		}
		// the first listing is the one that is followed; its code and its tests are two groups
		at := listed[slices.IndexFunc(listed, func(l *Tree) bool { return l.QualifiedName == g.CallersOf+g.CalleesOf && l.FilePath == g.FilePath })]
		for _, n := range g.Callers {
			at.Callers = append(at.Callers, &Tree{Node: n})
		}
		for _, n := range g.Callees {
			at.Callees = append(at.Callees, &Tree{Node: n})
		}
		listed = append(append(listed, at.Callers...), at.Callees...)
	}
	return nil
}
