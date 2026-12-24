// Package golang is the Go analyzer: tree-sitter "go" grammar, one symbol
// per top-level declaration, relations resolved through the file's own
// import table and the types it declares.
package golang

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/odvcencio/gotreesitter"
)

func init() { parser.Register(Analyzer{}) }

// Analyzer implements parser.Analyzer for Go. It is stateless.
type Analyzer struct{}

func (Analyzer) Language() string     { return "go" }
func (Analyzer) Extensions() []string { return []string{".go"} }

// builtins are identifiers a call_expression may name without referring to a
// declared function: predeclared functions and conversion-only type names.
var builtins = map[string]bool{
	"append": true, "cap": true, "clear": true, "close": true, "complex": true, "copy": true,
	"delete": true, "imag": true, "len": true, "make": true, "max": true, "min": true, "new": true,
	"panic": true, "print": true, "println": true, "real": true, "recover": true,
	"bool": true, "byte": true, "rune": true, "string": true, "error": true, "any": true,
	"int": true, "int8": true, "int16": true, "int32": true, "int64": true,
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true, "uintptr": true,
	"float32": true, "float64": true, "complex64": true, "complex128": true, "comparable": true,
}

// file is the per-call context: nothing in it outlives Analyze.
type file struct {
	src     []byte
	lang    *gotreesitter.Language
	module  string
	imports map[string]string // local name → import path
	types   map[string]bool   // type names declared in this file
	values  map[string]bool   // var and const names declared at the top of this file
	fields  map[string]bool   // struct field names declared in this file, less its method names
	tparams map[string]bool   // type parameters of the declaration being walked
	test    bool              // a _test.go file: nothing in it is package API
	routers []*framework      // HTTP routers this file imports
	// valueRels is each value relation by the start byte of the name it was
	// read from, so a route's handler finds its own (a.Handle vs b.Handle).
	valueRels map[uint32]parser.Relation

	// fieldTypes is the qualified type of each named field of the non-generic
	// structs this file declares, by struct then field name; "" for slices,
	// maps, funcs and other unnamed types.
	fieldTypes map[string]map[string]string

	fwPkgs map[string]*framework // local import name -> the router of that import
	// top-level vars and struct field names of a router type or set from a
	// router constructor, with their framework (nil when two structs disagree on
	// a field name): the receivers a route may have besides locals.
	routerVars, routerFields map[string]*framework
	consts                   map[string]string // top-level string consts: a route path may name one
	declLocals               map[string]bool   // locals of the declaration whose routes are read
}

// Analyze parses one Go file. Malformed input yields whatever declarations
// tree-sitter could recover; an error means a parser failure or a break that
// left none of them.
func (Analyzer) Analyze(f parser.File) ([]parser.Symbol, error) {
	tree, lang, err := parser.ParseTree("go", f.Source)
	if err != nil {
		return nil, err
	}
	defer tree.Release()
	fc := &file{
		src:     f.Source,
		lang:    lang,
		module:  modulePath(f.Root, filepath.Dir(f.Path)),
		imports: map[string]string{},
		types:   map[string]bool{},
		values:  map[string]bool{},
		fields:  map[string]bool{},
		test:    strings.HasSuffix(f.Path, "_test.go"),
		fwPkgs:  map[string]*framework{}, routerVars: map[string]*framework{}, routerFields: map[string]*framework{},
		consts:     map[string]string{},
		valueRels:  map[uint32]parser.Relation{},
		fieldTypes: map[string]map[string]string{},
	}
	root := tree.RootNode()
	// Pass 1: import table, locally declared type names, and the names a
	// value use cannot be a function or method of.
	methods := map[string]bool{}
	for _, n := range parser.NamedChildren(root) {
		switch n.Type(lang) {
		case "package_clause":
			// An external test package (package flux_test) is another package
			// than flux, as go/types sees it.
			if p := parser.NamedChildren(n); fc.test && len(p) == 1 && strings.HasSuffix(fc.text(p[0]), "_test") {
				fc.module += "_test"
			}
		case "import_declaration":
			parser.Walk(n, func(c *gotreesitter.Node) bool {
				if c.Type(lang) == "import_spec" {
					fc.addImport(c)
					return false
				}
				return true
			})
		case "type_declaration":
			for _, spec := range fc.specs(n, "type_spec", "type_alias") {
				if name := fc.text(parser.Field(spec, lang, "name")); name != "" {
					fc.types[name] = true
					fc.addFieldTypes(name, spec)
				}
			}
			parser.Walk(n, func(c *gotreesitter.Node) bool {
				if c.Type(lang) == "field_declaration" {
					fw := fc.routerType(parser.Field(c, lang, "type"))
					for _, name := range fc.names(c) {
						fc.fields[name] = true
						if old, dup := fc.routerFields[name]; dup && fw != nil && old != fw {
							fc.routerFields[name] = nil
						} else if fw != nil {
							fc.routerFields[name] = fw
						}
					}
				}
				return true
			})
		case "var_declaration", "const_declaration":
			for _, spec := range fc.specs(n, "var_spec", "const_spec") {
				v := parser.NamedChildren(parser.Field(spec, lang, "value"))
				fw := fc.routerType(parser.Field(spec, lang, "type"))
				if fw == nil && len(v) == 1 {
					fw = fc.newRouter(v[0])
				}
				names := fc.names(spec)
				for _, name := range names {
					fc.values[name] = true
					if fw != nil {
						fc.routerVars[name] = fw
					}
				}
				if s, ok := fc.stringLit(v); ok && n.Type(lang) == "const_declaration" && len(names) == 1 {
					fc.consts[names[0]] = s
				}
			}
		case "method_declaration":
			methods[fc.text(parser.Field(n, lang, "name"))] = true
		}
	}
	for m := range methods {
		delete(fc.fields, m)
	}
	// Pass 2: symbols.
	var syms []parser.Symbol
	var decls []*gotreesitter.Node // functions and methods, syms[at[i]] is decls[i]
	var at []int
	for _, n := range parser.NamedChildren(root) {
		switch n.Type(lang) {
		case "function_declaration", "method_declaration":
			k := len(syms)
			if n.Type(lang) == "function_declaration" {
				syms = fc.appendFunc(syms, n, parser.KindFunction, "", "")
			} else if recv, owner := fc.receiver(n); owner != "" {
				syms = fc.appendFunc(syms, n, parser.KindMethod, recv, owner)
			}
			if len(syms) > k {
				decls, at = append(decls, n), append(at, k)
			}
		case "type_declaration":
			syms = fc.appendTypes(syms, n)
		case "var_declaration":
			syms = fc.appendValues(syms, n, "var_spec", parser.KindVariable)
		case "const_declaration":
			syms = fc.appendValues(syms, n, "const_spec", parser.KindConstant)
		}
	}
	if len(syms) == 0 {
		if err := parser.Swallowed("go", root, lang, "func", "type", "var", "const"); err != nil {
			return nil, err
		}
	}
	if len(fc.routers) > 0 && !fc.test { // a test's router setup is no route of the app
		syms = append(syms, fc.routes(decls, at, syms)...)
	}
	return parser.Finalize(f, syms), nil
}

func (fc *file) text(n *gotreesitter.Node) string { return parser.Text(n, fc.src) }

func (fc *file) addImport(spec *gotreesitter.Node) {
	path := fc.text(parser.Field(spec, fc.lang, "path"))
	if p, err := strconv.Unquote(path); err == nil {
		path = p
	}
	if path == "" {
		return
	}
	fw := fc.addFramework(path)
	name := assumedName(path)
	if n := parser.Field(spec, fc.lang, "name"); n != nil {
		switch n.Type(fc.lang) {
		case "dot", "blank_identifier":
			return
		}
		name = fc.text(n)
	}
	fc.imports[name] = path
	if fw != nil {
		fc.fwPkgs[name] = fw
	}
}

// assumedName is goimports' guess of a package's name from its import path:
// the last element (the one before a /vN major suffix), without a "go-"
// prefix, cut at the first character an identifier cannot hold, so
// gopkg.in/yaml.v3 is yaml and github.com/mattn/go-isatty is isatty.
func assumedName(path string) string {
	parts := strings.Split(path, "/")
	name := parts[len(parts)-1]
	if len(parts) > 1 && len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == "" {
		name = parts[len(parts)-2]
	}
	name = strings.TrimPrefix(name, "go-")
	if i := strings.IndexFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }); i > 0 {
		name = name[:i]
	}
	return name
}

// specs returns the spec nodes of a grouped or single declaration; grouped
// specs may sit under a *_spec_list node.
func (fc *file) specs(decl *gotreesitter.Node, kinds ...string) []*gotreesitter.Node {
	var out []*gotreesitter.Node
	parser.Walk(decl, func(n *gotreesitter.Node) bool {
		if n == decl {
			return true
		}
		t := n.Type(fc.lang)
		for _, k := range kinds {
			if t == k {
				out = append(out, n)
				return false
			}
		}
		return strings.HasSuffix(t, "_spec_list")
	})
	return out
}

// lone is the node of a declaration's only spec: the declaration itself, or
// the spec when it stands in parentheses, as in a longer group.
func (fc *file) lone(decl, spec *gotreesitter.Node) *gotreesitter.Node {
	if bytes.IndexByte(fc.src[decl.StartByte():spec.StartByte()], '(') >= 0 {
		return spec
	}
	return decl
}

// base builds the symbol shared fields from the node that holds the whole
// declaration text.
func (fc *file) base(n *gotreesitter.Node, name string, kind parser.Kind, owner string) parser.Symbol {
	start, end := parser.Lines(n)
	content := fc.text(n)
	return parser.Symbol{
		Name:          name,
		Kind:          kind,
		Module:        fc.module,
		Owner:         owner,
		QualifiedName: parser.Qualify(fc.module, owner, name),
		Content:       content,
		Signature:     strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(firstLine(content)), "{")),
		Doc:           fc.docAbove(n),
		StartLine:     start,
		EndLine:       end,
		Exported:      !fc.test && upper(name) && (owner == "" || upper(owner)),
	}
}

// upper reports a Go exported identifier: the first rune is upper case.
func upper(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return unicode.IsUpper(r)
}

func (fc *file) appendFunc(syms []parser.Symbol, n *gotreesitter.Node, kind parser.Kind, recv, owner string) []parser.Symbol {
	name := fc.text(parser.Field(n, fc.lang, "name"))
	if name == "" {
		return syms
	}
	s := fc.base(n, name, kind, owner)
	if body := parser.Field(n, fc.lang, "body"); body != nil {
		s.Signature = strings.TrimSpace(string(fc.src[n.StartByte():body.StartByte()]))
	}
	s.Relations, _ = fc.relations(n, recv, owner)
	return append(syms, s)
}

// receiver returns the receiver variable name and base type of a method.
func (fc *file) receiver(n *gotreesitter.Node) (recv, owner string) {
	var decl *gotreesitter.Node
	parser.Walk(parser.Field(n, fc.lang, "receiver"), func(c *gotreesitter.Node) bool {
		if c.Type(fc.lang) == "parameter_declaration" {
			decl = c
		}
		return decl == nil
	})
	if decl == nil {
		return "", ""
	}
	recv = fc.text(parser.Field(decl, fc.lang, "name"))
	if recv == "_" {
		recv = ""
	}
	owner, _ = fc.resolveType(parser.Field(decl, fc.lang, "type"))
	return recv, owner
}

func (fc *file) appendTypes(syms []parser.Symbol, decl *gotreesitter.Node) []parser.Symbol {
	specs := fc.specs(decl, "type_spec", "type_alias")
	for _, spec := range specs {
		name := fc.text(parser.Field(spec, fc.lang, "name"))
		if name == "" {
			continue
		}
		node := spec
		if len(specs) == 1 {
			node = fc.lone(decl, spec)
		}
		kind := parser.KindType
		typ := parser.Field(spec, fc.lang, "type")
		switch typ.Type(fc.lang) {
		case "struct_type":
			kind = parser.KindClass
		case "interface_type":
			kind = parser.KindInterface
		}
		s := fc.base(node, name, kind, "")
		if s.Doc == "" && len(specs) == 1 { // the comment above a group of one is about it
			s.Doc = fc.docAbove(decl)
		}
		rels, elems := fc.relations(spec, "", "")
		s.Relations = rels
		var methods []parser.Symbol // no relations: the interface symbol holds its type uses once
		for _, e := range elems {
			m := fc.base(e, fc.text(parser.Field(e, fc.lang, "name")), parser.KindMethod, name)
			m.Metadata = map[string]string{"interface": "true"}
			methods = append(methods, m)
			s.Metadata = map[string]string{"methods": strings.TrimPrefix(s.Metadata["methods"]+","+m.Name, ",")}
		}
		syms = append(append(syms, s), methods...)
	}
	return syms
}

func (fc *file) appendValues(syms []parser.Symbol, decl *gotreesitter.Node, specKind string, kind parser.Kind) []parser.Symbol {
	specs := fc.specs(decl, specKind)
	for _, spec := range specs {
		names := fc.names(spec)
		node := spec
		if len(specs) == 1 {
			node = fc.lone(decl, spec)
		}
		rels, _ := fc.relations(spec, "", "")
		for _, name := range names {
			if name == "_" && len(rels) == 0 { // var _ = Describe(...) keeps its calls
				continue
			}
			s := fc.base(node, name, kind, "")
			if s.Doc == "" && len(specs) == 1 {
				s.Doc = fc.docAbove(decl)
			}
			s.Relations = rels
			syms = append(syms, s)
		}
	}
	return syms
}

// names lists the children of n in its "name" field: the names of a var,
// const or field declaration.
func (fc *file) names(n *gotreesitter.Node) []string {
	var out []string
	for i := 0; i < n.ChildCount(); i++ {
		if n.FieldNameForChild(i, fc.lang) == "name" {
			out = append(out, fc.text(n.Child(i)))
		}
	}
	return out
}

// addFieldTypes records the field types of struct type spec name. A generic
// struct is skipped: its field typed T would read as <module>.T.
func (fc *file) addFieldTypes(name string, spec *gotreesitter.Node) {
	typ := parser.Field(spec, fc.lang, "type")
	if typ == nil || typ.Type(fc.lang) != "struct_type" || parser.Field(spec, fc.lang, "type_parameters") != nil {
		return
	}
	fc.fieldTypes[name] = map[string]string{}
	parser.Walk(typ, func(c *gotreesitter.Node) bool {
		if c.Type(fc.lang) != "field_declaration" {
			return true
		}
		_, tqn := fc.resolveType(parser.Field(c, fc.lang, "type"))
		for _, f := range fc.names(c) {
			fc.fieldTypes[name][f] = tqn
		}
		return false // an inline struct's fields are not name's
	})
}

// relations collects calls, type uses and embeddings under n. recv is the
// enclosing method's receiver variable (calls on it resolve to owner), and
// the returned nodes are its method_elem nodes when n is an interface.
// locals returns the parameter and variable names declared inside n, and the
// qualified type of those declared with one type only (s *T, var s T,
// s := &T{...}, never reassigned to something else), "" for the others.
// The parameters of a func type (fn func(s *T)) are no locals; a name only
// closures declare that is also used outside them has no type, since there
// it is a package-level name.
// shortcut: one set for the whole declaration, so a local shadows a package
// function or an import of the same name everywhere in it, not only after its
// declaration.
func (fc *file) locals(n *gotreesitter.Node) (map[string]bool, map[string]string) {
	out, types := map[string]bool{}, map[string]string{}
	decls, uses := map[uint32]string{}, map[string][]uint32{} // by start byte, by name
	var closures []*gotreesitter.Node
	idents := func(c, typ *gotreesitter.Node) {
		_, tqn := fc.resolveType(typ)
		for _, id := range parser.NamedChildren(c) {
			if id.Type(fc.lang) == "identifier" {
				name := fc.text(id)
				decls[id.StartByte()] = name
				if t, ok := types[name]; ok && t != tqn {
					tqn = ""
				}
				out[name], types[name] = true, tqn
			}
		}
	}
	recvList := parser.Field(n, fc.lang, "receiver") // the receiver is no local: a local of its name shadows it
	parser.Walk(n, func(c *gotreesitter.Node) bool {
		if recvList != nil && c.StartByte() == recvList.StartByte() && c.Type(fc.lang) == "parameter_list" {
			return false
		}
		switch c.Type(fc.lang) {
		case "function_type", "method_elem":
			return false
		case "func_literal":
			closures = append(closures, c)
		case "identifier":
			uses[fc.text(c)] = append(uses[fc.text(c)], c.StartByte())
		case "parameter_declaration", "var_spec":
			typ := parser.Field(c, fc.lang, "type")
			if v := parser.NamedChildren(parser.Field(c, fc.lang, "value")); typ == nil && len(v) == 1 {
				typ = fc.literalType(v[0])
			}
			idents(c, typ)
		case "variadic_parameter_declaration", "const_spec":
			idents(c, nil)
		case "short_var_declaration":
			var typ *gotreesitter.Node
			if v := parser.NamedChildren(parser.Field(c, fc.lang, "right")); len(v) == 1 {
				typ = fc.literalType(v[0])
			}
			idents(parser.Field(c, fc.lang, "left"), typ)
		case "assignment_statement": // s = &Other{} or s = f(): s has no single type any more
			left, right := parser.NamedChildren(parser.Field(c, fc.lang, "left")), parser.NamedChildren(parser.Field(c, fc.lang, "right"))
			for i, id := range left {
				if name := fc.text(id); id.Type(fc.lang) == "identifier" && out[name] {
					var tqn string
					if len(left) == len(right) {
						_, tqn = fc.resolveType(fc.literalType(right[i]))
					}
					if tqn != types[name] {
						types[name] = ""
					}
				}
			}
		case "range_clause", "receive_statement":
			idents(parser.Field(c, fc.lang, "left"), nil)
		case "type_switch_statement":
			idents(parser.Field(c, fc.lang, "alias"), nil)
		}
		return true
	})
	// innermost is the closure holding byte at, nil outside every closure.
	innermost := func(at uint32) *gotreesitter.Node {
		var in *gotreesitter.Node
		for _, l := range closures {
			if at >= l.StartByte() && at < l.EndByte() && (in == nil || l.StartByte() > in.StartByte()) {
				in = l
			}
		}
		return in
	}
	own, scopes := map[string]bool{}, map[string][]*gotreesitter.Node{} // declared in the function itself, closures declaring it
	for at, name := range decls {
		if l := innermost(at); l == nil {
			own[name] = true
		} else {
			scopes[name] = append(scopes[name], l)
		}
	}
	for name, ls := range scopes {
		for _, u := range uses[name] {
			if !own[name] && !slices.ContainsFunc(ls, func(l *gotreesitter.Node) bool { return u >= l.StartByte() && u < l.EndByte() }) {
				types[name] = "" // used where no closure declares it: a package-level name
				break
			}
		}
	}
	return out, types
}

// literalType is the type node of T{...} or &T{...}, nil for anything else.
func (fc *file) literalType(e *gotreesitter.Node) *gotreesitter.Node {
	if e.Type(fc.lang) == "unary_expression" && fc.text(parser.Field(e, fc.lang, "operator")) == "&" {
		e = parser.Field(e, fc.lang, "operand")
	}
	if e == nil || e.Type(fc.lang) != "composite_literal" {
		return nil
	}
	return parser.Field(e, fc.lang, "type")
}

func (fc *file) relations(n *gotreesitter.Node, recv, owner string) (rels []parser.Relation, methods []*gotreesitter.Node) {
	add := func(kind parser.RelationKind, name, tqn string, at *gotreesitter.Node) {
		if name == "" {
			return
		}
		line, _ := parser.Lines(at)
		rels = append(rels, parser.Relation{Kind: kind, TargetName: name, TargetQualifiedName: tqn, Line: line})
	}
	fc.tparams = map[string]bool{}
	parser.Walk(n, func(c *gotreesitter.Node) bool {
		if c.Type(fc.lang) == "type_parameter_declaration" {
			for i := 0; i < c.ChildCount(); i++ {
				if c.FieldNameForChild(i, fc.lang) == "name" {
					fc.tparams[fc.text(c.Child(i))] = true
				}
			}
		}
		return true
	})
	recvList := parser.Field(n, fc.lang, "receiver") // the owner, not a use of it
	parser.Walk(recvList, func(c *gotreesitter.Node) bool {
		if c.Type(fc.lang) == "type_identifier" && fc.text(c) != owner { // T of (s *Stack[T])
			fc.tparams[fc.text(c)] = true
		}
		return true
	})
	locals, localTypes := fc.locals(n)
	own := parser.Field(n, fc.lang, "type") // of a type spec: an inline interface inside it lists another type's methods
	// target is callTarget, then the single declared type of a local or
	// parameter operand (s *T, var s T, s := &T{...}): s.M is <module of T>.T.M,
	// then the field type of a struct this file declares, on the receiver or
	// on such a local: s.f.M is <type of f>.M.
	target := func(op *gotreesitter.Node, name string) string {
		tqn := fc.callTarget(op, name, recv, owner, locals)
		if t := localTypes[fc.text(op)]; tqn == "" && t != "" && op.Type(fc.lang) == "identifier" {
			tqn = t + "." + name
		}
		if x := parser.Field(op, fc.lang, "operand"); tqn == "" && op.Type(fc.lang) == "selector_expression" && x != nil && x.Type(fc.lang) == "identifier" {
			st, t := "", localTypes[fc.text(x)]
			if s := t[strings.LastIndex(t, ".")+1:]; fc.text(x) == recv && !locals[recv] {
				st = owner
			} else if fc.text(x) != recv && t != "" && parser.Qualify(fc.module, "", s) == t { // not the shadow's struct for the receiver's field
				st = s
			}
			if ft := fc.fieldTypes[st][fc.text(parser.Field(op, fc.lang, "field"))]; ft != "" {
				tqn = ft + "." + name
			}
		}
		return tqn
	}
	// value records a function or method named as a value (passed,
	// assigned, returned, put in a literal: mux.HandleFunc(p, s.h)) with the
	// target a call on it would get, marked Value: only the index sees the
	// whole package, so it tells a function from a var, const or field
	// declared in another file. What it could never link exactly (an operand
	// of unknown type) and what this file shows is no function are skipped.
	var value func(e *gotreesitter.Node)
	value = func(e *gotreesitter.Node) {
		var name, tqn string
		switch e.Type(fc.lang) {
		case "expression_list", "literal_element":
			for _, x := range parser.NamedChildren(e) {
				value(x)
			}
			return
		case "keyed_element": // the value, not the field name or map key
			value(e.NamedChild(1))
			return
		case "identifier":
			if name = fc.text(e); !builtins[name] && !locals[name] && name != recv && !fc.types[name] && !fc.values[name] {
				tqn = parser.Qualify(fc.module, "", name)
			}
		case "selector_expression":
			op := parser.Field(e, fc.lang, "operand")
			if e = parser.Field(e, fc.lang, "field"); e == nil {
				return
			}
			if name = fc.text(e); !fc.fields[name] {
				tqn = target(op, name) // s := &server{}; HandleFunc(p, s.h)
			}
		}
		if name != "" && tqn != "" {
			line, _ := parser.Lines(e)
			r := parser.Relation{Kind: parser.RelCall, TargetName: name, TargetQualifiedName: tqn, Line: line, Value: true}
			rels = append(rels, r)
			fc.valueRels[e.StartByte()] = r
		}
	}
	var visit func(c *gotreesitter.Node) bool
	visit = func(c *gotreesitter.Node) bool {
		switch c.Type(fc.lang) {
		case "argument_list", "literal_value", "return_statement":
			for _, e := range parser.NamedChildren(c) {
				value(e)
			}
		case "short_var_declaration", "assignment_statement":
			value(parser.Field(c, fc.lang, "right")) // never the left side (x.f = ...)
		case "var_spec":
			value(parser.Field(c, fc.lang, "value"))
		case "parameter_list":
			if recvList != nil && c.StartByte() == recvList.StartByte() {
				return false
			}
		case "type_spec", "type_alias": // skip the declared name
			parser.Walk(parser.Field(c, fc.lang, "type_parameters"), visit)
			parser.Walk(parser.Field(c, fc.lang, "type"), visit)
			return false
		case "type_identifier":
			if name, tqn := fc.resolveType(c); tqn != "" {
				add(parser.RelUsesType, name, tqn, c)
			}
		case "call_expression":
			fn := parser.Field(c, fc.lang, "function")
			switch fn.Type(fc.lang) {
			case "identifier":
				name := fc.text(fn)
				switch {
				case builtins[name], locals[name], name == recv: // a local or receiver func value is no package symbol
				case fc.types[name]: // conversion to a local type
					add(parser.RelUsesType, name, parser.Qualify(fc.module, "", name), c)
				default:
					add(parser.RelCall, name, parser.Qualify(fc.module, "", name), c)
				}
			case "selector_expression":
				field := parser.Field(fn, fc.lang, "field")
				name := fc.text(field)
				// at the field: a chain split over lines is on the method name's line
				add(parser.RelCall, name, target(parser.Field(fn, fc.lang, "operand"), name), field)
			}
		case "composite_literal", "type_conversion_expression":
			t := parser.Field(c, fc.lang, "type")
			if c.Type(fc.lang) == "type_conversion_expression" && t != nil && t.Type(fc.lang) == "generic_type" {
				// "F[int](x)" parses as a conversion; without type info it
				// is a generic call unless F is a type declared here.
				kind, name, tqn := fc.genericCall(t)
				add(kind, name, tqn, c)
				parser.Walk(parser.Field(c, fc.lang, "operand"), visit)
				return false
			}
			// The type itself is picked up by the type_identifier and
			// qualified_type cases.
		case "qualified_type":
			name, tqn := fc.resolveType(c)
			add(parser.RelUsesType, name, tqn, c)
			return false
		case "field_declaration":
			if parser.Field(c, fc.lang, "name") == nil { // embedded
				name, tqn := fc.resolveType(parser.Field(c, fc.lang, "type"))
				add(parser.RelExtends, name, tqn, c)
				return false
			}
		case "interface_type":
			for _, e := range parser.NamedChildren(c) {
				switch e.Type(fc.lang) {
				case "type_elem":
					name, tqn := fc.resolveType(e.NamedChild(0))
					add(parser.RelExtends, name, tqn, e)
				case "method_elem":
					if own != nil && c.StartByte() == own.StartByte() {
						methods = append(methods, e)
					}
					parser.Walk(e, visit)
				}
			}
			return false
		}
		return true
	}
	parser.Walk(n, visit)
	return rels, methods
}

// callTarget resolves the qualified name of "operand.name(...)": the
// receiver variable, a type declared here (T.M, (*T).M, T{}.M), or an
// import; "" when the operand's type is unknown, as for a parameter or local
// that shadows an import.
func (fc *file) callTarget(operand *gotreesitter.Node, name, recv, owner string, locals map[string]bool) string {
	switch operand.Type(fc.lang) {
	case "identifier":
		id := fc.text(operand)
		switch {
		case locals[id]:
			return ""
		case recv != "" && id == recv:
			return parser.Qualify(fc.module, owner, name)
		case fc.types[id]:
			return parser.Qualify(fc.module, id, name)
		}
		if p, ok := fc.imports[id]; ok {
			return p + "." + name
		}
	case "parenthesized_expression":
		if u := operand.NamedChild(0); u != nil && u.Type(fc.lang) == "unary_expression" {
			return fc.callTarget(parser.Field(u, fc.lang, "operand"), name, "", "", locals)
		}
	case "composite_literal":
		if _, tqn := fc.resolveType(parser.Field(operand, fc.lang, "type")); tqn != "" {
			return tqn + "." + name
		}
	}
	return ""
}

// genericCall classifies "F[T](x)" / "pkg.F[T](x)": a conversion to a type
// declared in this file, otherwise a call resolved like an identifier or
// an import selector.
func (fc *file) genericCall(t *gotreesitter.Node) (parser.RelationKind, string, string) {
	name, tqn := fc.resolveType(t)
	inner := fc.bare(t)
	switch {
	case inner == nil || builtins[name]:
		return parser.RelUsesType, "", ""
	case inner.Type(fc.lang) == "qualified_type":
		return parser.RelCall, name, tqn
	case fc.types[name]:
		return parser.RelUsesType, name, tqn
	}
	return parser.RelCall, name, parser.Qualify(fc.module, "", name)
}

// bare strips pointers, generics and parentheses off a type node.
func (fc *file) bare(t *gotreesitter.Node) *gotreesitter.Node {
	for t != nil {
		switch t.Type(fc.lang) {
		case "generic_type":
			t = parser.Field(t, fc.lang, "type")
		case "pointer_type", "parenthesized_type", "unary_expression":
			t = t.NamedChild(0)
		default:
			return t
		}
	}
	return nil
}

// resolveType returns the short name of a type node and its qualified name:
// an import for pkg.T, this module for a type declared in the file, "" when
// unknown. Pointers, generics and parentheses are stripped.
func (fc *file) resolveType(t *gotreesitter.Node) (name, tqn string) {
	t = fc.bare(t)
	if t == nil {
		return "", ""
	}
	switch t.Type(fc.lang) {
	case "type_identifier":
		// Not predeclared, not a type parameter: declared in this package,
		// in this file or another one.
		name = fc.text(t)
		if !builtins[name] && !fc.tparams[name] {
			tqn = parser.Qualify(fc.module, "", name)
		}
	case "qualified_type":
		name = fc.text(parser.Field(t, fc.lang, "name"))
		if p, ok := fc.imports[fc.text(parser.Field(t, fc.lang, "package"))]; ok {
			tqn = p + "." + name
		}
	}
	return name, tqn
}

// docAbove returns the comment block that ends on the line right above n,
// without comment markers; "//go:" directives are dropped.
func (fc *file) docAbove(n *gotreesitter.Node) string {
	var lines []string
	next := int(n.StartPoint().Row)
	for p := n.PrevSibling(); p != nil && p.Type(fc.lang) == "comment" && int(p.EndPoint().Row) == next-1; p = p.PrevSibling() {
		next = int(p.StartPoint().Row)
		lines = append([]string{fc.text(p)}, lines...)
	}
	var out []string
	for _, c := range lines {
		if strings.HasPrefix(c, "/*") {
			c = strings.TrimSuffix(strings.TrimPrefix(c, "/*"), "*/")
			for _, l := range strings.Split(c, "\n") {
				out = append(out, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "*")))
			}
			continue
		}
		c = strings.TrimPrefix(c, "//")
		if strings.HasPrefix(c, "go:") {
			continue
		}
		out = append(out, strings.TrimSpace(c))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ---- module path ----

// modCache maps root+go.mod path to a modEntry, so a go.mod is read once and
// only stat-ed afterwards; one read within the racy window of its mtime is not
// cached (parser.Racy).
var modCache sync.Map

type modEntry struct {
	mod   string
	mtime time.Time
}

// modulePath is the Go import path of dir: the nearest go.mod at or above
// dir (not above root) plus the relative directory, or the directory
// relative to root when there is no go.mod.
func modulePath(root, dir string) string {
	root, dir = filepath.Clean(root), filepath.Clean(dir)
	for d := dir; ; {
		if m := moduleLine(root, filepath.Join(d, "go.mod")); m != "" {
			return joinSlash(m, relSlash(d, dir))
		}
		parent := filepath.Dir(d)
		if d == root || parent == d {
			return relSlash(root, dir)
		}
		d = parent
	}
}

// moduleLine is readModuleLine through modCache.
func moduleLine(root, path string) string {
	at := time.Now()
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	key := root + "\x00" + path
	if v, ok := modCache.Load(key); ok && v.(modEntry).mtime.Equal(fi.ModTime()) {
		return v.(modEntry).mod
	}
	m := readModuleLine(root, path)
	if !parser.Racy(fi.ModTime(), at) {
		modCache.Store(key, modEntry{m, fi.ModTime()})
	}
	return m
}

// readModuleLine is the module path in the go.mod at path, "" when it has
// none or is not a regular file inside root (a symlink out of the workspace).
func readModuleLine(root, path string) string {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || !parser.InRoot(root, path) { // a FIFO would block the open
		return ""
	}
	fh, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		// "module" then the path, split by any blank; a comment may follow.
		if f := strings.Fields(sc.Text()); len(f) >= 2 && f[0] == "module" {
			m := f[1]
			if u, err := strconv.Unquote(m); err == nil {
				m = u
			}
			return m
		}
	}
	return ""
}

// relSlash is dir relative to base with forward slashes, "" when equal or
// not computable.
func relSlash(base, dir string) string {
	rel, err := filepath.Rel(base, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.ToSlash(rel)
}

func joinSlash(a, b string) string {
	if b == "" {
		return a
	}
	return a + "/" + b
}
