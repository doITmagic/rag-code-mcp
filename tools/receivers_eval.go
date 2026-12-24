package tools

import (
	"slices"
	"strings"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
)

// call splits a call node: the receiver (nil for a bare call) and the name
// that is called.
func (u *unit) call(n *node) (recv, name *node, ok bool) {
	switch u.typ(n) {
	case "call_expression", "call": // Go, JavaScript, Python
		fn := u.field(n, "function")
		if u.typ(fn) == "await_expression" { // TS parses `await f<T>()` as (await f)<T>()
			fn = fn.child(0)
		}
		switch u.typ(fn) {
		case "identifier":
			return nil, fn, true
		case "selector_expression", "member_expression", "attribute":
			name = u.field(fn, "field", "property", "attribute")
			return u.field(fn, "operand", "object"), name, name != nil
		}
	case "member_call_expression", "nullsafe_member_call_expression", "scoped_call_expression", "function_call_expression":
		if name = u.field(n, "name", "function"); u.typ(name) == "name" || u.typ(name) == "qualified_name" {
			return u.field(n, "object", "scope"), name, true
		}
	}
	return nil, nil, false
}

// args are the argument expressions of a call node.
func (u *unit) args(n *node) (out []*node) {
	for _, a := range named(u.field(n, "arguments")) {
		if u.typ(a) == "argument" {
			a = a.child(0)
		}
		out = append(out, a)
	}
	return out
}

// Methods of a list, a map, a Django query set and a Laravel query or
// collection that give one element, and those that give the same list back.
var (
	oneOf = map[string]map[string]bool{
		"python":     set("get first last create earliest latest aget afirst acreate pop popleft"),
		"php":        set("first last firstOrFail findOrFail find create firstOrCreate firstOrNew updateOrCreate make sole pop shift forceCreate"),
		"javascript": set("find findLast at pop shift get"),
	}
	sameList = map[string]map[string]bool{
		"python": set("filter exclude all order_by select_related prefetch_related distinct only defer using reverse select_for_update none copy iterator alias annotate"),
		"php": set("get all query newQuery newModelQuery where orWhere whereIn whereNotIn whereNull whereNotNull whereHas whereDoesntHave whereKey has with withCount withTrashed onlyTrashed without " +
			"orderBy orderByDesc latest oldest limit take skip offset filter reject sortBy sortByDesc sort values unique each reverse slice lockForUpdate select distinct scopes withoutGlobalScopes"),
		"javascript": set("filter slice concat reverse sort toSorted toReversed values splice"),
	}
	pythonBuiltins = set("open str int float len bytes bool repr input print format hash id round abs")
	goGeneric      = set("slices maps cmp iter sync sync/atomic container/list container/ring container/heap reflect unique context")
)

// eval is the type of expression n of u, tUnknown when the code does not
// show it, or defines it by itself (x = x.next()).
func (r *receivers) eval(u *unit, n *node) typ {
	if n == nil || r.ctx.Err() != nil {
		return typ{}
	}
	t, ok := u.memo[n]
	if !ok {
		u.memo[n] = typ{}
		t = r.expr(u, n)
		u.memo[n] = t
	}
	return t
}

func (r *receivers) expr(u *unit, n *node) typ {
	lang := u.sym.Language
	first := func() *node {
		for _, c := range named(n) {
			if u.typ(c) != "comment" {
				return c
			}
		}
		return nil
	}
	switch t := u.typ(n); t {
	case "parenthesized_expression", "non_null_expression", "satisfies_expression", "await_expression", "await", "clone_expression", "expression_list", "as_pattern_target":
		if len(named(n)) == 1 || t == "satisfies_expression" {
			return r.eval(u, first())
		}
	case "unary_expression":
		if op := u.text(n); lang == "go" && (op[0] == '&' || op[0] == '*') {
			return r.eval(u, u.field(n, "operand"))
		} else if strings.HasPrefix(op, "<-") {
			return r.eval(u, u.field(n, "operand")).one()
		}
	case "nil", "null", "none", "undefined":
		return typ{kind: tNil}
	case "string", "encapsed_string", "concatenated_string", "template_string", "number", "integer", "float", "true", "false", "boolean", "regex", "heredoc",
		"interpreted_string_literal", "raw_string_literal", "int_literal", "float_literal", "rune_literal":
		return typ{kind: tObj, qn: "string"}
	case "this":
		for p := n.parent(); p != nil; p = p.parent() { // a function () {} has its own this
			if t := u.typ(p); t == "function_expression" || t == "function_declaration" || t == "function" || t == "generator_function" {
				return typ{}
			} else if t == "method_definition" {
				break
			}
		}
		return r.selfOf(u, n)
	case "super", "relative_scope":
		s := r.selfOf(u, n)
		if s.kind == tObj {
			s.kind = tClass
			if x := u.text(n); x == "super" || x == "parent" {
				s.kind = tSuper
			}
		}
		return s
	case "identifier", "variable_name", "name", "qualified_name", "type_identifier":
		return r.variable(u, u.text(n), n)
	case "selector_expression", "member_expression", "attribute", "member_access_expression", "nullsafe_member_access_expression", "scoped_property_access_expression":
		obj, name := u.field(n, "operand", "object", "scope"), strings.TrimPrefix(u.text(u.field(n, "field", "property", "attribute", "name")), "$")
		if s := r.imported(u, n, obj); s != nil {
			return r.value(u, s)
		}
		ts := []typ{r.memberType(r.eval(u, obj), name)}
		if x := u.text(obj); !u.static() && x != "self" && x != "this" && x != "$this" { // box.item = other() in this function
			u.assignments()
			for _, a := range u.store[u.text(n)] {
				ts = append(ts, r.eval(u, u.field(a, "right")))
			}
		}
		return join(ts...)
	case "composite_literal", "type_assertion_expression":
		return r.written(u, u.text(u.field(n, "type")), typ{})
	case "type_conversion_expression": // F[int](x) and T(x) look the same
		name, _, _ := strings.Cut(u.text(u.field(n, "type")), "[")
		for _, s := range r.find(lang, r.resolve(u, name, false)) {
			if s.Kind == parser.KindFunction {
				return typ{}
			}
		}
		return r.written(u, u.text(u.field(n, "type")), typ{})
	case "as_expression", "type_assertion":
		if ch := named(n); len(ch) == 2 {
			if t == "type_assertion" {
				return r.written(u, strings.Trim(u.text(ch[0]), "<>"), typ{})
			}
			return r.written(u, u.text(ch[1]), typ{})
		}
		return r.eval(u, first()) // as const
	case "new_expression":
		return r.written(u, u.text(u.field(n, "constructor"))+u.text(u.field(n, "type_arguments")), typ{})
	case "object_creation_expression":
		c := first()
		if u.typ(c) == "relative_scope" || u.text(c) == "static" || u.text(c) == "self" {
			return r.selfOf(u, n)
		}
		if t := u.typ(c); t == "name" || t == "qualified_name" {
			return r.written(u, u.text(c), typ{})
		}
	case "index_expression", "subscript_expression", "subscript":
		x := r.eval(u, u.field(n, "operand", "object", "value"))
		if lang == "php" {
			x = r.eval(u, first())
		}
		if i := u.field(n, "subscript"); u.typ(i) == "slice" {
			return x
		}
		return x.one()
	case "slice_expression":
		return r.eval(u, u.field(n, "operand"))
	case "conditional_expression", "ternary_expression":
		ch := named(n)
		if lang == "python" && len(ch) == 3 { // a if cond else b
			return join(r.eval(u, ch[0]), r.eval(u, ch[2]))
		}
		if len(ch) == 3 {
			return join(r.eval(u, ch[1]), r.eval(u, ch[2]))
		}
	case "boolean_operator", "binary_expression":
		ch := named(n)
		if len(ch) != 2 {
			return typ{}
		}
		switch op := strings.TrimSpace(string(u.src[ch[0].to:ch[1].from])); op {
		case "||", "??", "or":
			return join(r.eval(u, ch[0]), r.eval(u, ch[1]))
		case "&&", "and":
			return r.eval(u, ch[1])
		default: // operators of numbers and strings
			return typ{}
		}
	case "assignment_expression":
		return r.eval(u, u.field(n, "right"))
	case "named_expression":
		return r.eval(u, u.field(n, "value"))
	case "array", "list", "array_creation_expression":
		var ts []typ
		for i, c := range named(n) {
			if u.typ(c) == "array_element_initializer" {
				ch := named(c)
				c = ch[len(ch)-1]
			}
			if i == 20 {
				return listOf(typ{})
			}
			ts = append(ts, r.eval(u, c))
		}
		return listOf(join(ts...))
	case "list_comprehension", "generator_expression":
		for _, c := range named(n) {
			if t := u.text(c); c.kind == "if_clause" && (strings.Contains(t, "isinstance(") || strings.Contains(t, "type(")) {
				return listOf(typ{})
			}
		}
		return listOf(r.eval(u, u.field(n, "body")))
	case "call_expression", "call", "member_call_expression", "nullsafe_member_call_expression", "scoped_call_expression", "function_call_expression":
		return r.called(u, n)
	}
	return typ{}
}

// imported is the symbol "pkg.Name" stands for when obj is an imported
// package or module, nil otherwise.
func (r *receivers) imported(u *unit, n, obj *node) *parser.Symbol {
	if u.sym.Language == "php" || u.typ(obj) != "identifier" && u.typ(obj) != "attribute" {
		return nil
	}
	root, _, _ := strings.Cut(u.text(obj), ".")
	if root == "self" || root == "cls" {
		return nil
	}
	if _, local := r.lookup(u, root, n); local {
		return nil
	}
	if u.sym.Language != "go" {
		if s := r.find(u.sym.Language, r.resolve(u, u.text(obj), false)); len(s) > 0 { // a class or an object, not a module
			return nil
		}
	}
	qn := r.resolve(u, u.text(n), false)
	s := r.find(u.sym.Language, qn)
	if len(s) == 1 {
		return &s[0]
	}
	if i := strings.LastIndex(qn, "."); i > 0 && len(s) == 0 && u.sym.Language == "go" && len(r.scroll("m:"+qn[:i], store.Filter{Language: "go", Module: qn[:i]})) == 0 {
		return &parser.Symbol{QualifiedName: qn, Language: "go"} // of a library
	}
	return nil
}

// value is the type of the symbol s named as a value in u.
func (r *receivers) value(u *unit, s *parser.Symbol) typ {
	switch s.Kind {
	case "":
		return typ{kind: tObj, qn: s.QualifiedName, lib: true}
	case parser.KindClass, parser.KindInterface:
		return typ{kind: tClass, qn: classKey(s), cls: []parser.Symbol{*s}}
	case parser.KindVariable, parser.KindConstant:
		var ts []typ
		for _, v := range r.variants(s) {
			d := r.unit(&v)
			if d == nil || !r.enter(&v) {
				return typ{}
			}
			defer r.leave(&v)
			t, _ := r.lookup(d, s.Name, nil)
			ts = append(ts, t)
		}
		t := join(ts...)
		if t.kind == tUnknown && s.Language == "javascript" { // const api = { list() {} }: its methods are owned by it
			return typ{kind: tClass, qn: classKey(s), cls: []parser.Symbol{*s}}
		}
		return t
	}
	return typ{}
}

// variable is the type of the name used at n: a local, then a name of the
// file, its package or its imports.
func (r *receivers) variable(u *unit, name string, n *node) typ {
	lang := u.sym.Language
	switch {
	case name == "$this", lang == "python" && name == "self":
		return r.selfOf(u, n)
	case lang == "python" && name == "cls":
		t := r.selfOf(u, n)
		if t.kind == tObj {
			t.kind = tClass
		}
		return t
	case lang == "php" && (name == "static" || name == "self" || name == "parent"):
		t := r.selfOf(u, n)
		if t.kind == tObj {
			if t.kind = tClass; name == "parent" {
				t.kind = tSuper
			}
		}
		return t
	case lang == "php" && !strings.HasPrefix(name, "$"): // Foo::bar()
		t := r.written(u, name, typ{})
		if t.kind == tObj {
			t.kind = tClass
		}
		return t
	}
	if t, ok := r.lookup(u, name, n); ok || lang == "php" {
		return t
	}
	ss := r.refers(u, name, false)
	var ts []typ
	for i := range ss {
		ts = append(ts, r.value(u, &ss[i]))
	}
	return join(ts...)
}

// called is the type a call gives back.
func (r *receivers) called(u *unit, n *node) typ {
	lang := u.sym.Language
	args := u.args(n)
	recv, name, ok := u.call(n)
	if !ok {
		return typ{}
	}
	fn := u.text(name)
	arg := func(i int) typ {
		if i < len(args) {
			return r.eval(u, args[i])
		}
		return typ{}
	}
	object := func(t typ) typ { // the instance of a class passed as Foo, Foo::class
		if t.kind != tClass {
			return typ{}
		}
		t.kind = tObj
		return t
	}
	classArg := func(i int) typ {
		if i < len(args) && u.typ(args[i]) == "class_constant_access_expression" {
			if c, ok := strings.CutSuffix(u.text(args[i]), "::class"); ok {
				return object(r.variable(u, c, args[i]))
			}
		}
		return typ{}
	}
	if recv == nil {
		if t, local := r.lookup(u, fn, n); local {
			return object(t) // a function value, unless it holds a class
		}
		switch lang + " " + fn {
		case "go new", "go make":
			if len(args) > 0 {
				return r.written(u, u.text(args[0]), typ{})
			}
		case "go append", "go min", "go max", "python reversed", "python sorted", "python list", "python set", "python tuple", "python iter":
			return arg(0)
		case "python next":
			return arg(0).one()
		case "python enumerate":
			return listOf(typ{kind: tTuple, of: []typ{{kind: tObj, qn: "int"}, arg(0).one()}})
		case "python zip":
			t := typ{kind: tTuple}
			for i := range args {
				t.of = append(t.of, arg(i).one())
			}
			return listOf(t)
		case "python super":
			s := r.selfOf(u, n)
			if s.kind == tObj && len(args) == 0 {
				s.kind = tSuper
				return s
			}
			return typ{}
		case "python cast":
			if len(args) > 0 {
				return r.written(u, u.text(args[0]), typ{})
			}
		case "python get_object_or_404":
			return object(arg(0))
		case "php app", "php resolve":
			return classArg(0)
		}
		if strings.HasPrefix(fn, `\`) {
			return typ{}
		}
		return r.invoke(u, fn, lang == "php")
	}
	if s := r.imported(u, u.field(n, "function"), recv); s != nil {
		if s.Kind == "" { // a library function gives a library type, unless it is generic
			pkg := s.QualifiedName[:strings.LastIndex(s.QualifiedName, ".")]
			first, _, _ := strings.Cut(pkg, "/")
			if goGeneric[pkg] || strings.Contains(first, ".") && slices.ContainsFunc(args, func(a *node) bool { return !r.eval(u, a).foreign() }) ||
				slices.ContainsFunc(named(u.field(n, "type_arguments")), func(a *node) bool { return !r.written(u, u.text(a), typ{}).foreign() }) {
				return typ{}
			}
			return r.value(u, s)
		}
		return r.invoke(u, u.text(u.field(n, "function")), false)
	}
	if (fn == "filter" || fn == "find" || fn == "findLast" || fn == "first") && lang != "python" && len(args) > 0 && r.narrows(u, args[0]) {
		return typ{}
	}
	t := r.eval(u, recv)
	switch t.kind {
	case tList, tMap:
		el := t.one()
		switch {
		case fn == "items" && lang == "python", fn == "entries" && lang == "javascript":
			return listOf(typ{kind: tTuple, of: []typ{{}, el}})
		case fn == "values":
			return listOf(el)
		case fn == "get_or_create" || fn == "update_or_create":
			return typ{kind: tTuple, of: []typ{el, {kind: tObj, qn: "bool"}}}
		case oneOf[lang][fn]:
			return el
		case t.kind == tList && sameList[lang][fn]:
			return t
		}
		return typ{}
	case tObj, tClass, tSuper:
	default:
		return typ{}
	}
	if m, outside := r.memberUp(t, fn); m != nil {
		if len(outside) > 0 && m.Owner == "" {
			return typ{}
		}
		return r.result(m, t)
	} else if t.lib {
		return typ{kind: tObj, qn: t.qn + "." + fn, lib: true}
	} else if lang == "php" && t.kind != tSuper && slices.Contains(outside, `Illuminate\Database\Eloquent.Model`) { // Book::query(), Book::where()
		el := typ{kind: tObj, qn: t.qn, cls: t.cls}
		switch {
		case fn == "find" || fn == "get" || !oneOf[lang][fn] && !sameList[lang][fn]:
			return typ{}
		case oneOf[lang][fn] && t.kind == tClass:
			return el
		case sameList[lang][fn]:
			return listOf(el)
		}
	}
	if lang == "php" && fn == "make" && u.typ(recv) == "function_call_expression" && u.text(recv) == "app()" {
		return classArg(0)
	}
	return typ{}
}

// invoke is what calling the function, or class, that name stands for gives.
func (r *receivers) invoke(u *unit, name string, php bool) typ {
	lang := u.sym.Language
	ss := r.refers(u, name, true)
	if len(ss) == 0 && php {
		ss = r.find(lang, name) // PHP falls back to the global function
	}
	if len(ss) == 0 {
		switch qn := r.resolve(u, name, true); {
		case lang == "python" && qn == "" && pythonBuiltins[name] && !r.starImport(u):
			return typ{kind: tObj, qn: "str"}
		case lang == "python" && qn != "" && name[strings.LastIndex(name, ".")+1:][0] < 'a': // Path(p)
			return r.written(u, name, typ{})
		}
		return typ{}
	}
	var ts []typ
	for i := range ss {
		switch s := &ss[i]; {
		case s.Kind == parser.KindFunction:
			ts = append(ts, r.result(s, typ{}))
		case s.Kind == parser.KindClass && lang == "python", isType(s) && lang == "go":
			ts = append(ts, typ{kind: tObj, qn: classKey(s), cls: []parser.Symbol{*s}})
		default:
			return typ{}
		}
	}
	return join(ts...)
}

// ---- locals ----

// lookup finds the declaration of name that the code at n sees inside u and
// its type; ok says there is one, whatever its type. n nil looks at the
// top level of u: the declaration that is u's symbol.
func (r *receivers) lookup(u *unit, name string, at *node) (typ, bool) {
	if at == nil {
		return r.assigned(u, name, u.root)
	}
	lang := u.sym.Language
	for n := at.parent(); n != nil; n = n.parent() {
		t := u.typ(n)
		switch t {
		case "function_definition", "function_declaration", "method_declaration", "method_definition", "lambda", "func_literal", "arrow_function", "function_expression", "generator_function", "generator_function_declaration", "anonymous_function":
			p, ok := r.param(u, name, n)
			if lang == "python" || lang == "php" { // one scope per function
				if a, set := r.assigned(u, name, n); set && ok {
					return join(p, a), true
				} else if set {
					return a, true
				}
				if doc := r.varDoc(u, name, n); lang == "php" && doc.kind != tUnknown {
					return doc, true
				}
				if !ok && t == "anonymous_function" && !strings.Contains(u.text(childOf(u, n, "anonymous_function_use_clause")), name) {
					return typ{}, false
				}
				if t == "method_declaration" || t == "function_definition" && lang == "php" {
					return p, ok
				}
			}
			if ok && !u.static() {
				return r.settled(u, name, n, p), true
			} else if ok {
				return p, true
			}
			continue
		case "list_comprehension", "generator_expression", "set_comprehension", "dictionary_comprehension":
			for _, c := range named(n) {
				if u.typ(c) == "for_in_clause" {
					if v, ok := r.bind(u, u.field(c, "left"), r.iterated(u, u.field(c, "right")), name); ok {
						return v, true
					}
				}
			}
			continue
		}
		if lang == "python" || lang == "php" {
			continue
		}
		var last typ
		found := false
		for _, c := range u.declaring(n) {
			if c.from <= at.from && at.to <= c.to || lang == "go" && c.from > at.from {
				continue
			}
			if v, ok := r.declares(u, name, c, at); ok && !(found && lang == "go" && u.typ(c) == "short_var_declaration" && last.kind != tUnknown) {
				last, found = v, true
			}
		}
		if !found && (t == "type_switch_statement" || t == "for_in_statement" || t == "catch_clause" || t == "class_declaration") {
			last, found = r.declares(u, name, n, at)
		}
		if found {
			return last, true
		}
	}
	return typ{}, false
}

// declaring lists the statements of block n that declare names in it.
func (u *unit) declaring(n *node) []*node {
	out, ok := u.decls[n]
	if !ok {
		for _, c := range named(n) {
			switch c.kind {
			case "for_in_statement", "type_switch_statement", "catch_clause": // their names end with them
				continue
			}
			if declarators[c.kind] || slices.ContainsFunc(named(c), func(d *node) bool { return declarators[d.kind] }) {
				out = append(out, c)
			}
		}
		u.decls[n] = out
	}
	return out
}

var declarators = set("short_var_declaration receive_statement var_declaration lexical_declaration variable_declaration var_spec_list const_declaration " +
	"var_spec const_spec range_clause variable_declarator function_declaration class_declaration generator_function_declaration")

// assignments of u, in order.
func (u *unit) assignments() []*node {
	if u.sets == nil {
		u.sets, u.store = []*node{}, map[string][]*node{}
		walk(u.root, func(n *node) bool {
			switch n.kind {
			case "assignment", "assignment_expression", "augmented_assignment_expression":
				u.sets = append(u.sets, n)
				if left := u.field(n, "left"); left != nil && (left.kind == "attribute" || strings.Contains(left.kind, "member")) {
					u.store[u.text(left)] = append(u.store[u.text(left)], n)
				}
			case "for_in_statement":
				if u.field(n, "kind") == nil {
					u.sets = append(u.sets, n)
				}
			}
			return true
		})
	}
	return u.sets
}

// settled is t, the type JavaScript name starts with, if everything assigned
// to it inside scope agrees.
func (r *receivers) settled(u *unit, name string, scope *node, t typ) typ {
	later, some := u.once(scope, name+"=", func() (typ, bool) {
		var ts []typ
		for _, a := range u.assignments() {
			left := u.field(a, "left")
			if a.from < scope.from || a.to > scope.to {
				continue
			}
			if _, ok := r.bind(u, left, typ{}, name); !ok {
				continue
			}
			var v typ
			if a.kind == "for_in_statement" {
				v = r.iterated(u, u.field(a, "right"))
			} else {
				v = r.eval(u, u.field(a, "right"))
			}
			v, _ = r.bind(u, left, v, name)
			ts = append(ts, v)
		}
		return join(ts...), len(ts) > 0
	})
	if !some {
		return t
	}
	return join(t, later)
}

func childOf(u *unit, n *node, kind string) *node {
	for _, c := range named(n) {
		if u.typ(c) == kind {
			return c
		}
	}
	return nil
}

// varDoc reads /** @var T $x */ inside function fn for a variable nothing
// there assigns; several must agree.
func (r *receivers) varDoc(u *unit, name string, fn *node) typ {
	if !strings.Contains(u.text(fn), "@var") {
		return typ{}
	}
	var ts []typ
	walk(fn, func(n *node) bool {
		if n != fn && functions[n.kind] {
			return false
		}
		if u.typ(n) == "comment" && strings.Contains(u.text(n), "@var") {
			if t := r.docText(u, u.text(n), "var", name, typ{}); t.kind != tUnknown {
				ts = append(ts, t)
			}
		}
		return true
	})
	return join(ts...)
}

// param is the type of parameter name of function fn.
func (r *receivers) param(u *unit, name string, fn *node) (typ, bool) {
	lang := u.sym.Language
	if lang == "javascript" {
		if p := u.field(fn, "parameter"); p != nil && u.text(p) == name { // x => x.save()
			return r.callback(u, fn, 0), true
		}
	}
	for _, f := range []string{"receiver", "parameters", "result"} {
		list := u.field(fn, f)
		if f == "result" && u.typ(list) != "parameter_list" {
			continue
		}
		for i, p := range named(list) {
			switch u.typ(p) {
			case "parameter_declaration", "variadic_parameter_declaration": // Go
				for _, k := range p.kids {
					if k.name == "name" && u.text(k) == name {
						t := r.written(u, u.text(u.field(p, "type")), typ{})
						if u.typ(p) == "variadic_parameter_declaration" {
							t = listOf(t)
						}
						return t, true
					}
				}
			case "required_parameter", "optional_parameter":
				t, pat := typ{}, u.field(p, "pattern")
				if a := u.field(p, "type"); a != nil {
					t = r.written(u, u.text(a), r.selfOf(u, fn))
				} else if v := u.field(p, "value"); v != nil {
					t = r.eval(u, v)
				} else {
					t = r.callback(u, fn, i)
				}
				if strings.HasPrefix(u.text(p), "...") {
					t = listOf(t.one())
				}
				if v, ok := r.bind(u, pat, t, name); ok {
					return v, true
				}
			case "simple_parameter", "property_promotion_parameter", "variadic_parameter": // PHP
				if u.text(u.field(p, "name")) != name {
					continue
				}
				var t typ
				if a := u.field(p, "type"); a != nil {
					t = r.written(u, u.text(a), r.selfOf(u, fn))
				}
				if d := r.docText(u, u.sym.Doc, "param", name, typ{}); len(t.cls) == 0 && d.kind != tUnknown && u.text(u.field(fn, "name")) == u.sym.Name { // not a closure's

					t = d
				} else if u.typ(p) == "variadic_parameter" {
					t = listOf(t)
				}
				return t, true
			default: // Python, plain JavaScript
				if a := u.field(p, "type"); a != nil {
					id := u.field(p, "name")
					if id == nil {
						id = p.child(0)
					}
					if strings.TrimLeft(u.text(id), "*") == name {
						t := r.written(u, u.text(a), r.selfOf(u, fn))
						if strings.HasPrefix(u.text(id), "**") {
							return typ{kind: tMap, of: []typ{t}}, true
						} else if strings.HasPrefix(u.text(id), "*") {
							return listOf(t), true
						}
						return t, true
					}
					continue
				}
				t := typ{}
				if lang == "javascript" {
					t = r.callback(u, fn, i)
				}
				if id := u.field(p, "name"); id != nil { // x=None
					p = id
				}
				if v, ok := r.bind(u, p, t, name); ok {
					return v, true
				}
			}
		}
	}
	return typ{}, false
}

// callback is the type of parameter i of a function passed to a list's
// method: items.forEach((item) => ...).
func (r *receivers) callback(u *unit, fn *node, i int) typ {
	list := fn.parent()
	if i > 0 || u.typ(list) != "arguments" || list.child(0).from != fn.from {
		return typ{}
	}
	recv, name, ok := u.call(list.parent())
	if !ok || recv == nil || !callbacks[u.text(name)] {
		return typ{}
	}
	return r.eval(u, recv).one()
}

var callbacks = set("forEach map filter some every find findIndex findLast flatMap")

// iterated is the type a for loop takes from expression n.
func (r *receivers) iterated(u *unit, n *node) typ {
	t := r.eval(u, n)
	if t.kind == tMap {
		if u.sym.Language == "javascript" { // for (const [key, value] of map)
			return typ{kind: tTuple, of: []typ{{}, t.one()}}
		}
		if u.sym.Language == "python" {
			return typ{}
		}
	}
	return t.one()
}

// bind gives name its part of t when pattern p declares it.
func (r *receivers) bind(u *unit, p *node, t typ, name string) (typ, bool) {
	switch u.typ(p) {
	case "":
		return typ{}, false
	case "identifier", "variable_name", "shorthand_property_identifier_pattern":
		return t, u.text(p) == name
	case "object_pattern": // const { cursor } = this.app
		for _, c := range named(p) {
			key, val := c, c
			switch u.typ(c) {
			case "pair_pattern":
				key, val = u.field(c, "key"), u.field(c, "value")
			case "object_assignment_pattern", "assignment_pattern":
				key, val = u.field(c, "left"), u.field(c, "left")
			case "rest_pattern":
				if strings.TrimPrefix(u.text(c), "...") == name {
					return typ{}, true
				}
				continue
			}
			if u.typ(val) == "identifier" || u.typ(val) == "shorthand_property_identifier_pattern" {
				if u.text(val) == name {
					return r.memberType(t, u.text(key)), true
				}
			} else if v, ok := r.bind(u, val, typ{}, name); ok {
				return v, true
			}
		}
		return typ{}, false
	case "assignment_pattern", "object_assignment_pattern":
		return r.bind(u, u.field(p, "left"), t, name)
	case "attribute", "subscript", "member_expression", "subscript_expression", "member_access_expression", "selector_expression", "index_expression":
		return typ{}, false
	}
	for i, c := range named(p) {
		v := typ{}
		switch {
		case t.kind == tTuple && i < len(t.of):
			v = t.of[i]
		case t.kind == tList:
			v = t.one()
		}
		if got, ok := r.bind(u, c, v, name); ok {
			return got, true
		}
	}
	return typ{}, false
}

// declares: statement c of a Go or JavaScript block declares name.
func (r *receivers) declares(u *unit, name string, c, at *node) (typ, bool) {
	switch u.typ(c) {
	case "export_statement", "for_clause", "var_spec_list", "const_declaration", "expression_statement", "ambient_declaration":
		for _, d := range named(c) {
			if t := u.typ(d); strings.HasSuffix(t, "_declaration") || strings.HasSuffix(t, "_spec") {
				if v, ok := r.declares(u, name, d, at); ok {
					return v, true
				}
			}
		}
	case "short_var_declaration", "receive_statement":
		return r.pairs(u, name, u.field(c, "left"), u.field(c, "right"))
	case "var_declaration", "lexical_declaration", "variable_declaration":
		for _, d := range named(c) {
			if v, ok := r.declares(u, name, d, at); ok {
				return v, true
			}
		}
	case "var_spec", "const_spec":
		k := 0
		for _, id := range c.kids {
			if id.name != "name" {
				continue
			}
			if u.text(id) == name {
				if t := u.field(c, "type"); t != nil {
					return r.written(u, u.text(t), typ{}), true
				}
				vs := named(u.field(c, "value"))
				if len(vs) == 1 {
					t := r.eval(u, vs[0])
					if t.kind == tTuple && k < len(t.of) {
						t = t.of[k]
					}
					return t, true
				} else if k < len(vs) {
					return r.eval(u, vs[k]), true
				}
				return typ{}, true
			}
			k++
		}
	case "range_clause":
		t := r.eval(u, u.field(c, "right"))
		k, v := typ{}, t.one()
		switch {
		case t.kind == tMap && len(t.of) == 2: // the key, or what a channel or an iter.Seq gives
			k = t.of[1]
		case t.kind == tList, t.kind == tObj && scalars[t.qn]:
			k = typ{kind: tObj, qn: "int"}
		case t.lib:
			k, v = t, t
		}
		return r.bind(u, u.field(c, "left"), typ{kind: tTuple, of: []typ{k, v}}, name)
	case "variable_declarator":
		id, v := u.field(c, "name"), u.field(c, "value")
		if t := u.field(c, "type"); t != nil {
			return r.bind(u, id, r.written(u, u.text(t), r.selfOf(u, c)), name)
		}
		if _, ok := r.bind(u, id, typ{}, name); !ok {
			return typ{}, false
		}
		t := typ{kind: tNil}
		if v != nil {
			t = r.eval(u, v)
		}
		t, _ = r.bind(u, id, t, name)
		if u.typ(id) != "identifier" || c.parent() == nil || strings.HasPrefix(u.text(c.parent()), "const") {
			return t, true
		}
		return r.settled(u, name, c.parent().parent(), t), true // let x = ...
	case "function_declaration", "class_declaration", "generator_function_declaration":
		return typ{}, u.text(u.field(c, "name")) == name && c.parent() != u.root
	case "catch_clause":
		return typ{}, u.text(u.field(c, "parameter")) == name
	case "for_in_statement":
		if x := u.field(c, "right"); x != nil && at.from >= x.from && at.to <= x.to {
			return typ{}, false
		}
		if op := u.field(c, "operator"); op != nil && u.text(op) == "in" {
			return r.bind(u, u.field(c, "left"), typ{kind: tObj, qn: "string"}, name)
		}
		return r.bind(u, u.field(c, "left"), r.iterated(u, u.field(c, "right")), name)
	case "type_switch_statement":
		if u.text(u.field(c, "alias")) != name {
			return typ{}, false
		}
		for _, k := range named(c) {
			if u.typ(k) != "type_case" || at.from < k.from || at.to > k.to {
				continue
			}
			var ts []string
			for _, t := range k.kids {
				if t.name == "type" {
					ts = append(ts, u.text(t))
				}
			}
			if len(ts) == 1 {
				return r.written(u, ts[0], typ{}), true
			}
		}
		return typ{}, true
	}
	return typ{}, false
}

// pairs matches the names of a Go assignment with its values: one to one, or
// the results of one call.
func (r *receivers) pairs(u *unit, name string, left, right *node) (typ, bool) {
	names, vals := named(left), named(right)
	if u.typ(right) != "expression_list" {
		vals = []*node{right}
	}
	for i, n := range names {
		if u.text(n) != name {
			continue
		}
		if len(vals) == len(names) {
			return r.eval(u, vals[i]), true
		}
		if len(vals) != 1 {
			return typ{}, true
		}
		t := r.eval(u, vals[0])
		switch {
		case t.kind == tTuple && i < len(t.of):
			return t.of[i], true
		case t.kind == tTuple:
			return typ{}, true
		case i == 0, t.lib: // v, ok := m[k]; f, err := os.Open(p)
			return t, true
		}
		return typ{}, true
	}
	return typ{}, false
}

// assigned is the type all assignments to name in function fn (Python, PHP),
// or at the top level of a declaration, agree on.
func (r *receivers) assigned(u *unit, name string, fn *node) (typ, bool) {
	return u.once(fn, name, func() (typ, bool) { return r.agreed(u, name, fn) })
}

var functions = set("function_definition lambda anonymous_function arrow_function func_literal function_expression method_declaration")

// noted is the T of a comment /** @var T $name */ right above the PHP
// statement of n.
func (r *receivers) noted(u *unit, name string, n *node) typ {
	for n != nil && !strings.HasSuffix(n.kind, "_statement") {
		n = n.up
	}
	if u.sym.Language != "php" {
		return typ{}
	}
	for c := n.prev(); u.typ(c) == "comment"; c = c.prev() {
		if t := r.docText(u, u.text(c), "var", name, typ{}); t.kind != tUnknown {
			return t
		}
	}
	return typ{}
}

// shares: the nested function fn assigns to the name of the function around
// it: nonlocal in Python, use (&$x) in PHP.
func (u *unit) shares(fn *node, name string) (yes bool) {
	walk(fn, func(n *node) bool {
		if n.kind == "nonlocal_statement" || n.kind == "by_ref" && n.up.kind == "anonymous_function_use_clause" {
			yes = yes || slices.ContainsFunc(named(n), func(c *node) bool { return u.text(c) == name })
		}
		return !yes
	})
	return yes
}

func (r *receivers) agreed(u *unit, name string, fn *node) (typ, bool) {
	var ts []typ
	add := func(t typ, ok bool) {
		if ok {
			ts = append(ts, t)
		}
	}
	var visit func(n *node)
	visit = func(n *node) {
		if n != fn && n.from != fn.from {
			switch u.typ(n) {
			case "function_definition", "class_definition", "lambda", "anonymous_function", "arrow_function", "anonymous_class", "class_declaration", "func_literal", "function_expression", "list_comprehension", "generator_expression", "set_comprehension", "dictionary_comprehension":
				if id := u.field(n, "name"); id != nil && u.text(id) == name {
					add(typ{}, true)
				}
				if !u.shares(n, name) {
					return
				}
			}
		}
		switch u.typ(n) {
		case "var_declaration", "const_declaration", "lexical_declaration", "variable_declaration":
			add(r.declares(u, name, n, n))
			return
		case "assignment", "assignment_expression", "augmented_assignment", "augmented_assignment_expression", "reference_assignment_expression":
			left := u.field(n, "left")
			if _, ok := r.bind(u, left, typ{}, name); !ok {
				break
			}
			switch t, doc := u.field(n, "type"), r.noted(u, name, n); {
			case doc.kind != tUnknown:
				add(doc, true)
			case t != nil:
				add(r.written(u, u.text(t), typ{}), true)
			case strings.HasPrefix(u.typ(n), "augmented") && !strings.Contains(u.text(n), "??="):
				add(typ{}, true)
			case u.field(n, "right") == nil:
			case u.typ(u.field(n, "right")) == "expression_list": // a, b = x, y
				t := typ{kind: tTuple}
				for _, c := range named(u.field(n, "right")) {
					t.of = append(t.of, r.eval(u, c))
				}
				add(r.bind(u, left, t, name))
			default:
				add(r.bind(u, left, r.eval(u, u.field(n, "right")), name))
			}
		case "named_expression":
			if u.text(u.field(n, "name")) == name {
				add(r.eval(u, u.field(n, "value")), true)
			}
		case "for_statement":
			if left := u.field(n, "left"); left != nil {
				if _, ok := r.bind(u, left, typ{}, name); ok {
					add(r.bind(u, left, r.iterated(u, u.field(n, "right")), name))
				}
			}
		case "foreach_statement": // the iterated expression, then $value or $key => $value
			ch := named(n)
			if len(ch) < 2 {
				break
			}
			v := ch[1]
			if u.typ(v) == "pair" {
				if u.text(v.child(0)) == name {
					add(typ{}, true)
				}
				v = v.child(1)
			}
			if _, ok := r.bind(u, v, typ{}, name); !ok {
				break
			}
			if doc := r.noted(u, name, n); doc.kind != tUnknown {
				add(doc, true)
			} else {
				add(r.bind(u, v, r.iterated(u, ch[0]), name))
			}
		case "as_pattern": // with x() as name, except E as name, case T() as name
			if alias := u.field(n, "alias"); u.text(alias) == name {
				t := typ{}
				if u.typ(n.parent()) == "with_item" {
					t = r.entered(r.eval(u, n.child(0)))
				}
				add(t, true)
			}
		case "catch_clause", "global_declaration", "static_variable_declaration":
			for _, c := range named(n) {
				if u.text(c) == name {
					add(typ{}, true)
				}
			}
		case "nonlocal_statement", "anonymous_function_use_clause": // fn's own: the function around it may set it too
			p := n.up
			for p != nil && !functions[p.kind] {
				p = p.up
			}
			if p == fn && u.shares(n, name) {
				add(typ{}, true)
			}
		case "global_statement":
			if slices.ContainsFunc(named(n), func(c *node) bool { return u.text(c) == name }) {
				for _, s := range r.refers(u, name, false) {
					add(r.value(u, &s), true)
				}
			}
		}
		for _, c := range named(n) {
			visit(c)
		}
	}
	visit(fn)
	return join(ts...), len(ts) > 0
}

// entered is what "with x as y" gives y: the result of x's __enter__, or
// what a @contextmanager function yields.
func (r *receivers) entered(t typ) typ {
	switch t.kind {
	case tList:
		return t.one()
	case tObj:
		if len(t.cls) == 0 {
			if strings.HasSuffix(t.qn, "ContextManager") { // typing.ContextManager[T]
				return typ{}
			}
			return t
		}
		for _, n := range []string{"__enter__", "__aenter__"} {
			if m := r.member(t, n); m != nil {
				return r.result(m, t)
			}
		}
	}
	return typ{}
}
