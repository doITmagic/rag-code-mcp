package tools

import (
	"go/ast"
	"go/parser"
	"go/token"
)

// goNodes reads Go source with the standard parser, which takes a small part of
// the time and memory of tree-sitter, and gives the tree of nodes the receiver
// types are worked out on. The kinds and field names are those of the
// tree-sitter grammar, as for the other languages; what no question looks at has
// the kind "other". Source with errors gives what could be read of it.
func goNodes(src []byte) *node {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}
	file := fset.File(f.FileStart)
	g := &goTree{file: file, size: len(src)}
	root := &node{kind: "source_file", named: true, to: uint32(len(src))}
	for _, d := range f.Decls {
		g.add(root, "", g.decl(d))
	}
	return root
}

type goTree struct {
	file *token.File
	size int
}

// at makes a node for the source from..to. A position the parser made up for
// something missing may be outside of the source.
func (g *goTree) at(kind string, from, to token.Pos) *node {
	in := func(p token.Pos) int {
		if !p.IsValid() {
			return 0
		}
		return min(max(int(p)-g.file.Base(), 0), g.size)
	}
	a := in(from)
	return &node{kind: kind, named: true, from: uint32(a), to: uint32(max(a, in(to))), row: g.file.PositionFor(g.file.Pos(a), false).Line - 1}
}

// add appends k to n as its field name; a nil k is left out.
func (g *goTree) add(n *node, name string, k *node) {
	if k == nil {
		return
	}
	if k.name, k.up = name, n; len(n.kids) > 0 {
		k.left = n.kids[len(n.kids)-1]
	}
	n.kids = append(n.kids, k)
	n.sub = n.kids
}

func (g *goTree) of(kind string, n ast.Node) *node { return g.at(kind, n.Pos(), n.End()) }

func (g *goTree) list(xs []ast.Expr) *node {
	if len(xs) == 0 {
		return nil
	}
	l := g.at("expression_list", xs[0].Pos(), xs[len(xs)-1].End())
	for _, x := range xs {
		g.add(l, "", g.expr(x))
	}
	return l
}

func (g *goTree) decl(d ast.Decl) *node {
	switch d := d.(type) {
	case *ast.FuncDecl:
		kind := "function_declaration"
		if d.Recv != nil {
			kind = "method_declaration"
		}
		n := g.of(kind, d)
		if d.Recv != nil {
			g.add(n, "receiver", g.params(d.Recv, "parameter_declaration"))
		}
		g.add(n, "name", g.of("identifier", d.Name))
		g.signature(n, d.Type)
		if d.Body != nil {
			g.add(n, "body", g.stmt(d.Body))
		}
		return n
	case *ast.GenDecl:
		kind := map[token.Token]string{token.VAR: "var_declaration", token.CONST: "const_declaration", token.TYPE: "type_declaration"}[d.Tok]
		if kind == "" {
			return nil
		}
		n := g.of(kind, d)
		for _, s := range d.Specs {
			switch s := s.(type) {
			case *ast.ValueSpec:
				v := g.of(kind[:len(kind)-len("declaration")]+"spec", s)
				for _, id := range s.Names {
					g.add(v, "name", g.of("identifier", id))
				}
				if s.Type != nil {
					g.add(v, "type", g.expr(s.Type))
				}
				g.add(v, "value", g.list(s.Values))
				g.add(n, "", v)
			case *ast.TypeSpec:
				kind := "type_spec"
				if s.Assign.IsValid() {
					kind = "type_alias"
				}
				t := g.of(kind, s)
				g.add(t, "name", g.of("type_identifier", s.Name))
				g.typeParams(t, s.TypeParams)
				g.add(t, "type", g.expr(s.Type))
				g.add(n, "", t)
			}
		}
		return n
	}
	return nil
}

func (g *goTree) typeParams(n *node, l *ast.FieldList) {
	if l == nil {
		return
	}
	for _, f := range l.List {
		p := g.of("type_parameter_declaration", f)
		for _, id := range f.Names {
			g.add(p, "name", g.of("identifier", id))
		}
		g.add(n, "", p)
	}
}

func (g *goTree) signature(n *node, t *ast.FuncType) {
	g.typeParams(n, t.TypeParams)
	if t.Params != nil {
		g.add(n, "parameters", g.params(t.Params, "parameter_declaration"))
	}
	if r := t.Results; r != nil && r.Opening.IsValid() {
		g.add(n, "result", g.params(r, "parameter_declaration"))
	} else if r != nil && len(r.List) == 1 {
		g.add(n, "result", g.expr(r.List[0].Type))
	}
}

// params are the entries of a parameter list, or the fields of a struct.
func (g *goTree) params(l *ast.FieldList, kind string) *node {
	n := g.of("parameter_list", l)
	for _, f := range l.List {
		p, t := g.of(kind, f), f.Type
		if e, ok := t.(*ast.Ellipsis); ok && e.Elt != nil {
			p.kind, t = "variadic_parameter_declaration", e.Elt
		}
		for _, id := range f.Names {
			g.add(p, "name", g.of("identifier", id))
		}
		g.add(p, "type", g.expr(t))
		g.add(n, "", p)
	}
	return n
}

func (g *goTree) stmts(n *node, l []ast.Stmt) {
	for _, s := range l {
		g.add(n, "", g.stmt(s))
	}
}

func (g *goTree) stmt(s ast.Stmt) *node {
	other := func(s ast.Stmt, xs ...ast.Expr) *node {
		n := g.of("other", s)
		for _, x := range xs {
			g.add(n, "", g.expr(x))
		}
		return n
	}
	switch s := s.(type) {
	case nil:
		return nil
	case *ast.BlockStmt:
		if s == nil {
			return nil
		}
		n := g.of("block", s)
		g.stmts(n, s.List)
		return n
	case *ast.LabeledStmt:
		return g.stmt(s.Stmt)
	case *ast.ExprStmt:
		return other(s, s.X)
	case *ast.SendStmt:
		return other(s, s.Chan, s.Value)
	case *ast.IncDecStmt:
		return other(s, s.X)
	case *ast.GoStmt:
		return other(s, s.Call)
	case *ast.DeferStmt:
		return other(s, s.Call)
	case *ast.ReturnStmt:
		return other(s, s.Results...)
	case *ast.DeclStmt:
		return g.decl(s.Decl)
	case *ast.AssignStmt:
		n := g.of("assignment_statement", s)
		if s.Tok == token.DEFINE {
			n.kind = "short_var_declaration"
		}
		g.add(n, "left", g.list(s.Lhs))
		g.add(n, "right", g.list(s.Rhs))
		return n
	case *ast.IfStmt:
		n := g.of("if_statement", s)
		g.add(n, "initializer", g.stmt(s.Init))
		g.add(n, "condition", g.expr(s.Cond))
		g.add(n, "consequence", g.stmt(s.Body))
		g.add(n, "alternative", g.stmt(s.Else))
		return n
	case *ast.ForStmt:
		n := g.of("for_statement", s)
		g.add(n, "", g.stmt(s.Init))
		g.add(n, "", g.expr(s.Cond))
		g.add(n, "", g.stmt(s.Post))
		g.add(n, "body", g.stmt(s.Body))
		return n
	case *ast.RangeStmt:
		n, from := g.of("for_statement", s), s.X.Pos()
		if s.Key != nil {
			from = s.Key.Pos()
		}
		c := g.at("range_clause", from, s.X.End())
		if s.Tok == token.DEFINE {
			l := []ast.Expr{s.Key}
			if s.Value != nil {
				l = append(l, s.Value)
			}
			g.add(c, "left", g.list(l))
		}
		g.add(c, "right", g.expr(s.X))
		g.add(n, "", c)
		g.add(n, "body", g.stmt(s.Body))
		return n
	case *ast.SwitchStmt:
		n := g.of("expression_switch_statement", s)
		g.add(n, "initializer", g.stmt(s.Init))
		g.add(n, "value", g.expr(s.Tag))
		g.clauses(n, s.Body, "expression_case")
		return n
	case *ast.TypeSwitchStmt:
		n := g.of("type_switch_statement", s)
		g.add(n, "initializer", g.stmt(s.Init))
		x, _ := s.Assign.(*ast.ExprStmt)
		if a, ok := s.Assign.(*ast.AssignStmt); ok {
			g.add(n, "alias", g.list(a.Lhs))
			x = &ast.ExprStmt{X: a.Rhs[0]}
		}
		if x != nil {
			if t, ok := x.X.(*ast.TypeAssertExpr); ok {
				g.add(n, "value", g.expr(t.X))
			}
		}
		g.clauses(n, s.Body, "type_case")
		return n
	case *ast.SelectStmt:
		n := g.of("select_statement", s)
		g.clauses(n, s.Body, "")
		return n
	}
	return g.of("other", s)
}

// clauses adds the cases of a switch or select to n; the statements of a case
// are its own children.
func (g *goTree) clauses(n *node, b *ast.BlockStmt, kind string) {
	if b == nil {
		return
	}
	for _, s := range b.List {
		switch s := s.(type) {
		case *ast.CaseClause:
			c := g.of(kind, s)
			for _, x := range s.List {
				if kind == "type_case" {
					g.add(c, "type", g.expr(x))
				} else {
					g.add(c, "value", g.expr(x))
				}
			}
			g.stmts(c, s.Body)
			g.add(n, "", c)
		case *ast.CommClause:
			c := g.of("communication_case", s)
			g.add(c, "communication", g.stmt(s.Comm))
			g.stmts(c, s.Body)
			g.add(n, "", c)
		}
	}
}

var goLiterals = map[token.Token]string{token.INT: "int_literal", token.FLOAT: "float_literal", token.IMAG: "float_literal", token.CHAR: "rune_literal", token.STRING: "interpreted_string_literal"}

func (g *goTree) expr(x ast.Expr) *node {
	switch x := x.(type) {
	case nil:
		return nil
	case *ast.Ident:
		switch x.Name {
		case "nil", "true", "false", "iota":
			return g.of(x.Name, x)
		}
		return g.of("identifier", x)
	case *ast.BasicLit:
		return g.of(goLiterals[x.Kind], x)
	case *ast.ParenExpr:
		return g.with("parenthesized_expression", x, "", x.X)
	case *ast.SelectorExpr:
		n := g.with("selector_expression", x, "operand", x.X)
		g.add(n, "field", g.of("field_identifier", x.Sel))
		return n
	case *ast.StarExpr:
		return g.with("unary_expression", x, "operand", x.X)
	case *ast.UnaryExpr:
		return g.with("unary_expression", x, "operand", x.X)
	case *ast.BinaryExpr:
		n := g.with("binary_expression", x, "left", x.X)
		g.add(n, "right", g.expr(x.Y))
		return n
	case *ast.IndexExpr:
		n := g.with("index_expression", x, "operand", x.X)
		g.add(n, "index", g.expr(x.Index))
		return n
	case *ast.IndexListExpr:
		return g.with("other", x, "", x.X)
	case *ast.SliceExpr:
		n := g.with("slice_expression", x, "operand", x.X)
		g.add(n, "start", g.expr(x.Low))
		g.add(n, "end", g.expr(x.High))
		g.add(n, "capacity", g.expr(x.Max))
		return n
	case *ast.TypeAssertExpr:
		n := g.with("type_assertion_expression", x, "operand", x.X)
		g.add(n, "type", g.expr(x.Type))
		return n
	case *ast.CompositeLit:
		n := g.of("composite_literal", x)
		if x.Type == nil { // the inner {..} of a list
			n.kind = "literal_value"
		}
		g.add(n, "type", g.expr(x.Type))
		for _, e := range x.Elts {
			g.add(n, "", g.expr(e))
		}
		return n
	case *ast.KeyValueExpr:
		n := g.with("keyed_element", x, "key", x.Key)
		g.add(n, "value", g.expr(x.Value))
		return n
	case *ast.FuncLit:
		n := g.of("func_literal", x)
		g.signature(n, x.Type)
		g.add(n, "body", g.stmt(x.Body))
		return n
	case *ast.CallExpr:
		return g.call(x)
	case *ast.StructType:
		n := g.of("struct_type", x)
		if x.Fields != nil {
			for _, f := range g.params(x.Fields, "field_declaration").kids {
				g.add(n, "", f)
			}
		}
		return n
	case *ast.InterfaceType:
		n := g.of("interface_type", x)
		if x.Methods != nil {
			for _, f := range x.Methods.List {
				if t, ok := f.Type.(*ast.FuncType); ok && len(f.Names) == 1 {
					m := g.of("method_elem", f)
					g.add(m, "name", g.of("field_identifier", f.Names[0]))
					g.signature(m, t)
					g.add(n, "", m)
				}
			}
		}
		return n
	}
	return g.of("other", x) // a type: only its text is read
}

func (g *goTree) with(kind string, x ast.Node, name string, k ast.Expr) *node {
	n := g.of(kind, x)
	g.add(n, name, g.expr(k))
	return n
}

func (g *goTree) call(x *ast.CallExpr) *node {
	fun, targs := x.Fun, []ast.Expr(nil)
	switch f := fun.(type) {
	case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.InterfaceType, *ast.StructType:
		n := g.with("type_conversion_expression", x, "type", fun)
		if len(x.Args) == 1 {
			g.add(n, "operand", g.expr(x.Args[0]))
		}
		return n
	case *ast.IndexExpr:
		if len(x.Args) == 1 { // List[int](x) converts or calls, or calls an element of a list
			n := g.with("type_conversion_expression", x, "type", fun)
			g.add(n, "operand", g.expr(x.Args[0]))
			return n
		}
		fun, targs = f.X, []ast.Expr{f.Index}
	case *ast.IndexListExpr:
		fun, targs = f.X, f.Indices
	}
	n := g.with("call_expression", x, "function", fun)
	if len(targs) > 0 {
		l := g.list(targs)
		l.kind = "type_arguments"
		g.add(n, "type_arguments", l)
	}
	args := g.at("argument_list", x.Lparen, x.End())
	for _, a := range x.Args {
		g.add(args, "", g.expr(a))
	}
	g.add(n, "arguments", args)
	return n
}
