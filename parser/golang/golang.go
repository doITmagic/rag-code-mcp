// Package golang is the Go analyzer: go/parser, one symbol per top-level
// declaration, relations resolved through the file's own import table and the
// types it declares.
package golang

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"go/ast"
	goparser "go/parser"
	"go/scanner"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
)

func init() { parser.Register(Analyzer{}) }

// Analyzer implements parser.Analyzer for Go. It is stateless.
type Analyzer struct{}

func (Analyzer) Language() string     { return "go" }
func (Analyzer) Extensions() []string { return []string{".go"} }

// builtins are identifiers a call may name without referring to a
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
	src      []byte
	pos      *token.File    // positions of src, without the //line directives go/parser follows
	comments []*ast.Comment // in source order
	module   string
	imports  map[string]string // local name → import path
	types    map[string]bool   // type names declared in this file
	values   map[string]bool   // var and const names declared at the top of this file
	fields   map[string]bool   // struct field names declared in this file, less its method names
	tparams  map[string]bool   // type parameters of the declaration being walked
	typ      map[ast.Expr]bool // expressions that stand where a type does
	tok      token.Token       // keyword of the group being walked: a ValueSpec does not say var or const
	test     bool              // a _test.go file: nothing in it is package API
	routers  []*framework      // HTTP routers this file imports
	// valueRels is each value relation by the position of the name it was
	// read from, so a route's handler finds its own (a.Handle vs b.Handle);
	// filled only in a file that imports a router.
	valueRels map[token.Pos]parser.Relation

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
	depth                    int               // of the router chain being followed, up to maxChain
}

// Analyze parses one Go file. Malformed input yields every declaration that is
// complete and what go/parser reads of the broken ones; an error means a break
// that left none of them.
func (Analyzer) Analyze(f parser.File) ([]parser.Symbol, error) {
	fc := &file{
		src:     f.Source,
		module:  modulePath(f.Root, filepath.Dir(f.Path)),
		imports: map[string]string{},
		types:   map[string]bool{},
		values:  map[string]bool{},
		fields:  map[string]bool{},
		typ:     map[ast.Expr]bool{},
		test:    strings.HasSuffix(f.Path, "_test.go"),
		fwPkgs:  map[string]*framework{}, routerVars: map[string]*framework{}, routerFields: map[string]*framework{},
		consts:     map[string]string{},
		valueRels:  map[token.Pos]parser.Relation{},
		fieldTypes: map[string]map[string]string{},
	}
	pkg, tops, broken, err := fc.parse()
	if err != nil {
		return nil, err
	}
	// An external test package (package flux_test) is another package than
	// flux, as go/types sees it.
	if fc.test && strings.HasSuffix(pkg, "_test") {
		fc.module += "_test"
	}
	// Pass 1: import table, locally declared type names, and the names a
	// value use cannot be a function or method of.
	methods := map[string]bool{}
	for _, d := range tops {
		fc.markTypes(d)
		if m, ok := d.(*ast.FuncDecl); ok && m.Recv != nil {
			methods[fc.name(m.Name)] = true
		}
		decl, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range decl.Specs {
			switch spec := spec.(type) {
			case *ast.ImportSpec:
				fc.addImport(spec)
			case *ast.TypeSpec:
				if name := fc.name(spec.Name); name != "" {
					fc.types[name] = true
					fc.addFieldTypes(name, spec)
				}
				ast.Inspect(spec, func(n ast.Node) bool {
					if st, ok := n.(*ast.StructType); ok {
						for _, f := range st.Fields.List {
							fc.addFields(f)
						}
					}
					return true
				})
			case *ast.ValueSpec:
				fw := fc.routerType(spec.Type)
				if fw == nil && len(spec.Values) == 1 {
					fw = fc.newRouter(spec.Values[0])
				}
				for _, id := range spec.Names {
					fc.values[fc.name(id)] = true
					if fw != nil {
						fc.routerVars[fc.name(id)] = fw
					}
				}
				if decl.Tok == token.CONST && len(spec.Names) == 1 && len(spec.Values) == 1 {
					if s, ok := stringLit(spec.Values[0]); ok {
						fc.consts[fc.name(spec.Names[0])] = s
					}
				}
			}
		}
	}
	for m := range methods {
		delete(fc.fields, m)
	}
	// Pass 2: symbols.
	var syms []parser.Symbol
	var decls []*ast.FuncDecl // functions and methods, syms[at[i]] is decls[i]
	var at []int
	for _, d := range tops {
		switch d := d.(type) {
		case *ast.FuncDecl:
			k := len(syms)
			if d.Recv == nil {
				syms = fc.appendFunc(syms, d, parser.KindFunction, "", "")
			} else if recv, owner := fc.receiver(d); owner != "" {
				syms = fc.appendFunc(syms, d, parser.KindMethod, recv, owner)
			}
			if len(syms) > k {
				decls, at = append(decls, d), append(at, k)
			}
		case *ast.GenDecl:
			fc.tok = d.Tok
			switch d.Tok {
			case token.TYPE:
				syms = fc.appendTypes(syms, d)
			case token.VAR:
				syms = fc.appendValues(syms, d, parser.KindVariable)
			case token.CONST:
				syms = fc.appendValues(syms, d, parser.KindConstant)
			}
		}
	}
	if len(syms) == 0 && broken {
		return nil, errors.New("parser: go: not parsed: syntax errors left no declaration")
	}
	if len(fc.routers) > 0 && !fc.test { // a test's router setup is no route of the app
		syms = append(syms, fc.routes(decls, at, syms)...)
	}
	return parser.Finalize(f, syms), nil
}

// What is put before a piece of a file to make it a file of its own.
const (
	chunkPkg   = "package p;"
	chunkFunc  = chunkPkg + "func _(){"
	chunkType  = chunkPkg + "type _ struct{"
	chunkIface = chunkPkg + "type _ interface{"
)

// srcBase is the token.Pos of the first byte of the file. A piece at offset o is
// parsed at srcBase+o less the length of what is put before it, and 2 is the
// lowest base a token.FileSet gives after another file.
const srcBase = len(chunkIface) + 2

// parseAt parses src so that the positions of its nodes are srcBase + at.
func parseAt(src []byte, at int, mode goparser.Mode) (*ast.File, error) {
	fset := token.NewFileSet()
	fset.AddFile("", 1, srcBase+at-2) // the next file starts one past the end of this one
	return goparser.ParseFile(fset, "", src, mode|goparser.SkipObjectResolution)
}

// conflict is a line git leaves in a file with a merge conflict.
var conflict = regexp.MustCompile(`(?m)^(<{7}|\|{7}|={7}|>{7})([ \r].*)?$`)

// rawDecl is a declaration at the start of a line of a raw string.
var rawDecl = regexp.MustCompile("\n(import|const|type|var|func)[ (]")

// closeRaw takes out a backquote when the file has an odd one, as while a struct
// tag is being typed: from there on it reads as code what stands in raw strings and
// the other way round, and the declarations are gone.
// shortcut: it takes the start of the first raw string with a declaration in it, so
// one with Go code above the odd backquote is mistaken for it.
func closeRaw(src []byte) {
	var s scanner.Scanner
	odd, at := false, -1
	pos := token.NewFileSet().AddFile("", -1, len(src))
	s.Init(pos, src, func(_ token.Position, msg string) { odd = odd || strings.HasPrefix(msg, "raw string") }, 0)
	for {
		p, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if at < 0 && tok == token.STRING && lit[0] == '`' && rawDecl.MatchString(lit) {
			at = pos.Offset(p)
		}
	}
	if odd && at >= 0 {
		src[at] = ' '
	}
}

// parse returns the package name and the top-level declarations of the file and
// fills fc.pos and fc.comments. broken says that the file has syntax errors and a
// declaration keyword, so having no symbol is a failure.
//
// go/parser gives up on a file whose package clause is broken, and an unclosed
// bracket takes the declarations after it along. A file with errors is
// therefore cut before each declaration keyword at the start of a line, where
// gofmt puts all top-level ones and nothing else, and each piece is parsed alone:
// what is complete comes out as in a file without errors. mend does the same
// inside the piece with the error.
// shortcut: in a broken file that is not formatted, declarations that do not
// start a line depend on what go/parser recovers; fine while it is mid-edit.
func (fc *file) parse() (pkg string, decls []ast.Decl, broken bool, err error) {
	fset := token.NewFileSet()
	fc.pos = fset.AddFile("", srcBase, len(fc.src))
	fc.pos.SetLinesForContent(fc.src)
	src := fc.src
	if bytes.IndexByte(src, 0) >= 0 { // an error to go/scanner, also in a string
		src = bytes.ReplaceAll(src, []byte{0}, []byte{' '})
	}
	f, err := parseAt(src, 0, goparser.ParseComments)
	if err == nil {
		for _, g := range f.Comments {
			fc.comments = append(fc.comments, g.List...)
		}
		return f.Name.Name, f.Decls, false, nil
	}
	if err := parser.CheckNesting("go", src); err != nil {
		return "", nil, true, err
	}
	src = bytes.Clone(src) // both sides of a conflict are read
	for _, m := range conflict.FindAllIndex(src, -1) {
		copy(src[m[0]:m[1]], bytes.Repeat([]byte{' '}, m[1]-m[0]))
	}
	closeRaw(src)
	var s scanner.Scanner // tells a keyword from the same word in a raw string or a comment
	s.Init(token.NewFileSet().AddFile("", srcBase, len(src)), src, nil, scanner.ScanComments)
	start, end, hasPkg := 0, 0, false // start of the open piece, end of its last token
	var leads []lead                  // of the open piece
	cut := func() {
		if start == end {
			return
		}
		if bytes.HasPrefix(src[start:end], []byte("package")) {
			f, _ := parseAt(src[start:end], start, goparser.AllErrors)
			decls = append(decls, f.Decls...)
			return
		}
		ds, err := parsePiece(src, chunkPkg, start, end)
		if err != nil && len(ds) > 0 { // what follows the first one is the rest of it, read as something else
			ds = ds[:1]
			fc.mend(src, ds[0], leads, end)
		}
		decls = append(decls, ds...)
	}
	open := true // no comment since the last token
	prev, prevAt := token.ILLEGAL, 0
	for {
		pos, tok, lit := s.Scan()
		at := fc.off(pos)
		if open { // what precedes this token is the previous one, its line break and blanks
			end = len(bytes.TrimRight(src[:at], " \t\r\n"))
		}
		open = tok != token.COMMENT
		switch tok {
		case token.EOF:
			cut()
			return pkg, decls, broken, nil
		case token.COMMENT:
			fc.comments = append(fc.comments, &ast.Comment{Slash: pos, Text: lit})
			continue
		case token.PACKAGE, token.IMPORT, token.CONST, token.TYPE, token.VAR, token.FUNC:
			lineStart := tok == token.PACKAGE || at == 0 || src[at-1] == '\n' || at == 3 && src[0] == 0xEF // after a byte order mark
			if lineStart {
				cut()
				start, leads = at, leads[:0]
			}
			hasPkg = hasPkg || tok == token.PACKAGE
			broken = broken || (hasPkg || lineStart) && tok != token.PACKAGE && tok != token.IMPORT
		case token.IDENT:
			if hasPkg && pkg == "" {
				pkg = lit
			}
		}
		if prev == token.PERIOD && tok.IsKeyword() { // "x." typed above an if: go/parser takes the if for the name
			src[prevAt] = ' '
		}
		if tok != token.SEMICOLON || lit == ";" {
			if col := at - 1 - bytes.LastIndexByte(src[:at], '\n'); at == start || len(bytes.TrimLeft(src[at-col:at], " \t")) == 0 {
				leads = append(leads, lead{at, col, tok, prevAt, end})
			}
			prev, prevAt = tok, at
		}
	}
}

// lead is the first token of a line. gofmt indents what brackets hold one deeper
// than the line that opens them, so in a broken declaration the column of a line
// tells what it belongs to where the brackets do not.
type lead struct {
	at, col int
	tok     token.Token
	prev    int // offset of the token before it
	end     int // where that token ends
}

// parsePiece parses src[from:to] behind before.
func parsePiece(src []byte, before string, from, to int) ([]ast.Decl, error) {
	f, err := parseAt(append([]byte(before), src[from:to]...), from-len(before), goparser.AllErrors)
	return f.Decls, err
}

// mend reads again what the brackets of a declaration with a syntax error hold,
// each statement, spec, field or method alone, so that the error costs only the
// one it is in, and gives the declaration the end its text shows. ls are the
// lines of the declaration and end is where it ends at the latest.
func (fc *file) mend(src []byte, d ast.Decl, ls []lead, end int) {
	switch d := d.(type) {
	case *ast.FuncDecl:
		if d.Body == nil { // an error in the signature
			i := slices.IndexFunc(ls, func(l lead) bool { return l.at > ls[0].at && src[l.prev] == '{' })
			if i < 0 {
				return
			}
			d.Body = &ast.BlockStmt{Lbrace: fc.pos.Pos(ls[i].prev)}
		}
		if in, to, ok := fc.held(src, ls, d.Body.Lbrace, &d.Body.Rbrace, end); ok {
			d.Body.List = nil
			parts(in, ls[0].col, to, func(ls []lead, to int) {
				if ds, _ := parsePiece(src, chunkFunc, ls[0].at, to); len(ds) > 0 {
					d.Body.List = append(d.Body.List, ds[0].(*ast.FuncDecl).Body.List...)
				}
			})
		}
	case *ast.GenDecl:
		if !d.Lparen.IsValid() && len(ls) > 1 && ls[1].prev == ls[0].at { // a group that lost its "("
			d.Lparen = d.TokPos
		}
		in, to, ok := fc.held(src, ls, d.Lparen, &d.Rparen, end)
		if !ok {
			if len(d.Specs) > 0 {
				fc.mendType(src, d.Specs[0], ls, end)
			}
			return
		}
		d.Specs = nil
		parts(in, ls[0].col, to, func(ls []lead, to int) {
			ds, err := parsePiece(src, chunkPkg+d.Tok.String()+" ", ls[0].at, to)
			if len(ds) == 0 {
				return
			}
			if g, ok := ds[0].(*ast.GenDecl); ok && len(g.Specs) > 0 {
				if err != nil {
					fc.mendType(src, g.Specs[0], ls, to)
				}
				d.Specs = append(d.Specs, g.Specs[0])
			}
		})
	}
}

// mendType is mend for the fields of a struct and the methods of an interface.
func (fc *file) mendType(src []byte, s ast.Spec, ls []lead, end int) {
	t, ok := s.(*ast.TypeSpec)
	if !ok {
		return
	}
	var l *ast.FieldList
	before := chunkType
	switch t := t.Type.(type) {
	case *ast.StructType:
		l = t.Fields
	case *ast.InterfaceType:
		l, before = t.Methods, chunkIface
	default:
		return
	}
	in, to, ok := fc.held(src, ls, l.Opening, &l.Closing, end)
	if !ok {
		return
	}
	l.List = nil
	parts(in, ls[0].col, to, func(ls []lead, to int) {
		ds, _ := parsePiece(src, before, ls[0].at, to)
		if len(ds) == 0 {
			return
		}
		switch t := ds[0].(*ast.GenDecl).Specs[0].(*ast.TypeSpec).Type.(type) {
		case *ast.StructType:
			l.List = append(l.List, t.Fields.List...)
		case *ast.InterfaceType:
			l.List = append(l.List, t.Methods.List...)
		}
	})
}

// held returns the lines between the bracket at open, the last of its line, and
// the one that closes it, and where the last of them ends. The closing one starts a
// line that is no deeper than the first of ls; shut is moved there when go/parser
// took an earlier one for it, or to the end when there is none.
func (fc *file) held(src []byte, ls []lead, open token.Pos, shut *token.Pos, end int) (in []lead, to int, ok bool) {
	i := slices.IndexFunc(ls, func(l lead) bool { return open.IsValid() && l.at > fc.off(open) })
	if i < 1 || ls[i].prev != fc.off(open) {
		if open.IsValid() && !shut.IsValid() {
			*shut = fc.pos.Pos(end - 1)
		}
		return nil, 0, false
	}
	closer, c := token.RPAREN, byte(')')
	if src[ls[i].prev] == '{' {
		closer, c = token.RBRACE, '}'
	}
	if shut.IsValid() && (fc.off(*shut) >= end || src[fc.off(*shut)] != c) { // where go/parser missed it
		*shut = token.NoPos
	}
	if n := slices.IndexFunc(ls[i:], func(l lead) bool { return l.tok == closer && l.col <= ls[0].col }); n >= 0 {
		*shut = max(*shut, fc.pos.Pos(ls[i+n].at))
	} else if !shut.IsValid() {
		*shut = fc.pos.Pos(end - 1)
	}
	in = ls[i:]
	if n := slices.IndexFunc(in, func(l lead) bool { return l.at >= fc.off(*shut) }); n >= 0 {
		in, end = in[:n], in[n].end
	}
	return in, end, true
}

// parts calls f with the lines of each statement, spec, field or method of ls and
// where it ends: one starts at each line that is no deeper than the others and does
// not go on with the one above, as a closing bracket or a case does. Lines as far
// out as the opening one, a label or what is being typed, do not count for that.
func parts(ls []lead, outer, end int, f func(ls []lead, end int)) {
	col := math.MaxInt
	for _, l := range ls {
		if l.col > outer {
			col = min(col, l.col)
		}
	}
	for i := 0; i < len(ls); {
		j := i + 1
		for j < len(ls) && (ls[j].col > col || goesOn[ls[j].tok]) {
			j++
		}
		to := end
		if j < len(ls) {
			to = ls[j].end
		}
		f(ls[i:j], to)
		i = j
	}
}

// goesOn are the tokens that start a line in the middle of a statement as deep as
// its first line.
var goesOn = map[token.Token]bool{token.RPAREN: true, token.RBRACK: true, token.RBRACE: true, token.CASE: true, token.DEFAULT: true}

// off is the offset of p in the source.
func (fc *file) off(p token.Pos) int { return fc.pos.Offset(p) }

func (fc *file) line(p token.Pos) int { return fc.pos.Line(fc.pos.Pos(fc.off(p))) }

// text is the source of n, "" for nil and for a node without its end.
func (fc *file) text(n ast.Node) string {
	if n == nil {
		return ""
	}
	start, end := fc.off(n.Pos()), fc.off(n.End())
	return string(fc.src[start:max(start, end)])
}

// name is the name of id, "" for the "_" go/parser puts where one is missing.
func (fc *file) name(id *ast.Ident) string {
	if at := fc.off(id.Pos()); id.Name == "_" && (at >= len(fc.src) || fc.src[at] != '_') {
		return ""
	}
	return id.Name
}

// identName is the name of e when it is an identifier, else "".
func identName(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// markTypes fills fc.typ: go/ast has one node for a name, a pointer or an
// index, whether it stands for a type or for a value.
func (fc *file) markTypes(root ast.Node) {
	mark := func(es ...ast.Expr) {
		for _, e := range es {
			if e != nil {
				fc.typ[e] = true
			}
		}
	}
	var callee ast.Expr
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field:
			mark(n.Type)
		case *ast.TypeSpec:
			mark(n.Type)
		case *ast.ValueSpec:
			mark(n.Type)
		case *ast.CompositeLit:
			mark(n.Type)
		case *ast.TypeAssertExpr:
			mark(n.Type)
		case *ast.Ellipsis:
			mark(n.Elt)
		case *ast.ArrayType:
			mark(n.Elt)
		case *ast.MapType:
			mark(n.Key, n.Value)
		case *ast.ChanType:
			mark(n.Value)
		case *ast.TypeSwitchStmt:
			for _, c := range n.Body.List {
				if c, ok := c.(*ast.CaseClause); ok {
					mark(c.List...)
				}
			}
		case *ast.StarExpr:
			if fc.typ[n] {
				mark(n.X)
			}
		case *ast.ParenExpr:
			if fc.typ[n] {
				mark(n.X)
			}
		case *ast.UnaryExpr: // ~T
			if fc.typ[n] {
				mark(n.X)
			}
		case *ast.BinaryExpr: // A | B
			if fc.typ[n] {
				mark(n.X, n.Y)
			}
		case *ast.CallExpr:
			callee = n.Fun
			if typeLit(n.Fun) {
				mark(n.Fun)
			}
			if _, args := typeArgs(n.Fun); args != nil {
				mark(args...)
			} else if name := identName(n.Fun); (name == "new" || name == "make") && len(n.Args) > 0 && typeLike(n.Args[0]) {
				mark(n.Args[0])
			}
		case *ast.IndexExpr:
			if fc.typ[n] || n != callee && typeLit(n.Index) {
				mark(n.X, n.Index)
			}
		case *ast.IndexListExpr:
			if fc.typ[n] || n != callee {
				mark(n.X)
				mark(n.Indices...)
			}
		}
		return true
	})
}

// typeArgs splits F[A, B] into F and its type arguments; args is nil when an
// index cannot be a type. m[k] reads as F[A]: only type information tells.
func typeArgs(e ast.Expr) (fn ast.Expr, args []ast.Expr) {
	switch x := e.(type) {
	case *ast.IndexListExpr:
		return x.X, x.Indices
	case *ast.IndexExpr:
		if typeLike(x.Index) {
			return x.X, []ast.Expr{x.Index}
		}
	}
	return e, nil
}

// typeLike reports an expression that could be a type.
func typeLike(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return !constants[e.Name]
	case *ast.SelectorExpr:
		return identName(e.X) != ""
	case *ast.StarExpr:
		return typeLike(e.X)
	case *ast.ParenExpr:
		return typeLike(e.X)
	case *ast.IndexListExpr:
		return true
	case *ast.IndexExpr:
		_, nested := e.X.(*ast.IndexExpr) // a[i][j] is no type
		return !nested && typeLike(e.X) && typeLike(e.Index)
	}
	return typeLit(e)
}

// typeLit reports a type written out, such as []T or func(): never a value.
func typeLit(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.StructType, *ast.InterfaceType:
		return true
	case *ast.ParenExpr:
		if p, ok := e.X.(*ast.StarExpr); ok { // (*[]T)(x), (*T[int])(x); (*T)(x) may be a call through a pointer
			_, args := typeArgs(p.X)
			return typeLit(p.X) || args != nil && typeLike(p.X)
		}
		return typeLit(e.X)
	}
	return false
}

// constants are the predeclared identifiers that name no function and no type.
var constants = map[string]bool{"nil": true, "true": true, "false": true, "iota": true}

func (fc *file) addImport(spec *ast.ImportSpec) {
	path := spec.Path.Value
	if p, err := strconv.Unquote(path); err == nil {
		path = p
	}
	if path == "" {
		return
	}
	fw := fc.addFramework(path)
	name := assumedName(path)
	if spec.Name != nil {
		if name = spec.Name.Name; name == "." || name == "_" {
			return
		}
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

// base builds the symbol shared fields from the node that holds the whole
// declaration text.
func (fc *file) base(n ast.Node, name string, kind parser.Kind, owner string) parser.Symbol {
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
		StartLine:     fc.line(n.Pos()),
		EndLine:       fc.line(n.End()),
		Exported:      !fc.test && upper(name) && (owner == "" || upper(owner)),
	}
}

// upper reports a Go exported identifier: the first rune is upper case.
func upper(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return unicode.IsUpper(r)
}

func (fc *file) appendFunc(syms []parser.Symbol, d *ast.FuncDecl, kind parser.Kind, recv, owner string) []parser.Symbol {
	name := fc.name(d.Name)
	if name == "" {
		return syms
	}
	s := fc.base(d, name, kind, owner)
	if d.Body != nil {
		s.Signature = strings.TrimSpace(string(fc.src[fc.off(d.Pos()):fc.off(d.Body.Pos())]))
	}
	s.Relations, _ = fc.relations(d, recv, owner)
	return append(syms, s)
}

// receiver returns the receiver variable name and base type of a method.
func (fc *file) receiver(d *ast.FuncDecl) (recv, owner string) {
	if len(d.Recv.List) == 0 {
		return "", ""
	}
	r := d.Recv.List[0]
	if len(r.Names) > 0 && r.Names[0].Name != "_" {
		recv = r.Names[0].Name
	}
	owner, _ = fc.resolveType(r.Type)
	return recv, owner
}

func (fc *file) appendTypes(syms []parser.Symbol, decl *ast.GenDecl) []parser.Symbol {
	for _, sp := range decl.Specs {
		spec := sp.(*ast.TypeSpec)
		name := fc.name(spec.Name)
		if name == "" {
			continue
		}
		kind := parser.KindType
		switch spec.Type.(type) {
		case *ast.StructType:
			kind = parser.KindClass
		case *ast.InterfaceType:
			kind = parser.KindInterface
		}
		s := fc.specBase(decl, spec, name, kind)
		rels, elems := fc.relations(spec, "", "")
		s.Relations = rels
		var methods []parser.Symbol // no relations: the interface symbol holds its type uses once
		for _, e := range elems {
			m := fc.base(e, fc.name(e.Names[0]), parser.KindMethod, name)
			m.Metadata = map[string]string{"interface": "true"}
			methods = append(methods, m)
			s.Metadata = map[string]string{"methods": strings.TrimPrefix(s.Metadata["methods"]+","+m.Name, ",")}
		}
		syms = append(append(syms, s), methods...)
	}
	return syms
}

// specBase is base for one spec of a type, var or const declaration: the node
// is the whole declaration, or the spec when it stands in parentheses.
func (fc *file) specBase(decl *ast.GenDecl, spec ast.Spec, name string, kind parser.Kind) parser.Symbol {
	if !decl.Lparen.IsValid() {
		return fc.base(decl, name, kind, "")
	}
	s := fc.base(spec, name, kind, "")
	if s.Doc == "" && len(decl.Specs) == 1 { // the comment above a group of one is about it
		s.Doc = fc.docAbove(decl)
	}
	return s
}

func (fc *file) appendValues(syms []parser.Symbol, decl *ast.GenDecl, kind parser.Kind) []parser.Symbol {
	for _, sp := range decl.Specs {
		spec := sp.(*ast.ValueSpec)
		rels, _ := fc.relations(spec, "", "")
		for _, id := range spec.Names {
			name := fc.name(id)
			if name == "" || name == "_" && len(rels) == 0 { // var _ = Describe(...) keeps its calls
				continue
			}
			s := fc.specBase(decl, spec, name, kind)
			s.Relations = rels
			syms = append(syms, s)
		}
	}
	return syms
}

// addFields records the names of a struct field and its router type.
func (fc *file) addFields(f *ast.Field) {
	fw := fc.routerType(f.Type)
	for _, id := range f.Names {
		name := id.Name
		fc.fields[name] = true
		if old, dup := fc.routerFields[name]; dup && fw != nil && old != fw {
			fc.routerFields[name] = nil
		} else if fw != nil {
			fc.routerFields[name] = fw
		}
	}
}

// addFieldTypes records the field types of struct type spec name. A generic
// struct is skipped: its field typed T would read as <module>.T.
func (fc *file) addFieldTypes(name string, spec *ast.TypeSpec) {
	st, ok := spec.Type.(*ast.StructType)
	if !ok || spec.TypeParams != nil {
		return
	}
	fc.fieldTypes[name] = map[string]string{}
	for _, f := range st.Fields.List {
		_, tqn := fc.resolveType(f.Type)
		for _, id := range f.Names {
			fc.fieldTypes[name][id.Name] = tqn
		}
	}
}

// locals returns the parameter and variable names declared inside n, and the
// qualified type of those declared with one type only (s *T, var s T,
// s := &T{...}, never reassigned to something else), "" for the others.
// The parameters of a func type (fn func(s *T)) are no locals; a name only
// closures declare that is also used outside them has no type, since there
// it is a package-level name.
// shortcut: one set for the whole declaration, so a local shadows a package
// function or an import of the same name everywhere in it, not only after its
// declaration.
func (fc *file) locals(n ast.Node) (map[string]bool, map[string]string) {
	out, types := map[string]bool{}, map[string]string{}
	decls, uses := map[token.Pos]string{}, map[string][]token.Pos{} // by position, by name
	var closures []*ast.FuncLit
	declare := func(id *ast.Ident, tqn string) {
		decls[id.Pos()] = id.Name
		if t, ok := types[id.Name]; ok && t != tqn {
			tqn = ""
		}
		out[id.Name], types[id.Name] = true, tqn
	}
	idents := func(es []ast.Expr, typ ast.Expr) {
		_, tqn := fc.resolveType(typ)
		for _, e := range es {
			if id, ok := e.(*ast.Ident); ok {
				declare(id, tqn)
			}
		}
	}
	// literal is the type of the only value of a declaration, nil when it has several.
	literal := func(values []ast.Expr) ast.Expr {
		if len(values) != 1 {
			return nil
		}
		return literalType(values[0])
	}
	var sig *ast.FuncType // the signature of the function being entered: any other func type declares nothing
	var visit func(c ast.Node) bool
	visit = func(c ast.Node) bool {
		switch c := c.(type) {
		case *ast.FuncDecl:
			sig = c.Type
			if c.Recv == nil {
				uses[c.Name.Name] = append(uses[c.Name.Name], c.Name.Pos())
			}
			ast.Inspect(c.Type, visit) // the receiver is no local: a local of its name shadows it
			if c.Body != nil {
				ast.Inspect(c.Body, visit)
			}
			return false
		case *ast.FuncLit:
			sig = c.Type
			closures = append(closures, c)
		case *ast.FuncType:
			if c != sig {
				return false
			}
			for _, l := range []*ast.FieldList{c.Params, c.Results} {
				if l == nil {
					continue
				}
				for _, f := range l.List {
					_, tqn := fc.resolveType(f.Type)
					for _, id := range f.Names {
						declare(id, tqn)
					}
				}
			}
		case *ast.InterfaceType:
			return false
		case *ast.StructType: // a field name is no use of a variable
			for _, f := range c.Fields.List {
				ast.Inspect(f.Type, visit)
			}
			return false
		case *ast.TypeSpec:
			ast.Inspect(c.Type, visit)
			return false
		case *ast.SelectorExpr:
			if !fc.typ[c] {
				ast.Inspect(c.X, visit)
			}
			return false
		case *ast.LabeledStmt:
			ast.Inspect(c.Stmt, visit)
			return false
		case *ast.BranchStmt:
			return false
		case *ast.Ident:
			if !fc.typ[c] {
				uses[c.Name] = append(uses[c.Name], c.Pos())
			}
		case *ast.GenDecl:
			fc.tok = c.Tok
		case *ast.ValueSpec:
			var typ ast.Expr
			if fc.tok == token.VAR {
				typ = cmp.Or(c.Type, literal(c.Values))
			}
			_, tqn := fc.resolveType(typ)
			for _, id := range c.Names {
				declare(id, tqn)
			}
		case *ast.AssignStmt:
			if c.Tok == token.DEFINE {
				idents(c.Lhs, literal(c.Rhs))
				break
			}
			for i, l := range c.Lhs { // s = &Other{} or s = f(): s has no single type any more
				if name := identName(l); out[name] {
					var tqn string
					if len(c.Lhs) == len(c.Rhs) {
						_, tqn = fc.resolveType(literalType(c.Rhs[i]))
					}
					if tqn != types[name] {
						types[name] = ""
					}
				}
			}
		case *ast.RangeStmt:
			idents([]ast.Expr{c.Key, c.Value}, nil)
		case *ast.CommClause:
			if a, ok := c.Comm.(*ast.AssignStmt); ok {
				idents(a.Lhs, nil)
			}
		}
		return true
	}
	ast.Inspect(n, visit)
	own, scopes := map[string]bool{}, map[string][]*ast.FuncLit{} // declared in the function itself, closures declaring it
	for p, name := range decls {
		if l := innermost(closures, p); l == nil {
			own[name] = true
		} else {
			scopes[name] = append(scopes[name], l)
		}
	}
	for name, ls := range scopes {
		slices.SortFunc(ls, func(a, b *ast.FuncLit) int { return cmp.Compare(a.Pos(), b.Pos()) })
		if !own[name] && slices.ContainsFunc(uses[name], func(u token.Pos) bool { return innermost(ls, u) == nil }) {
			types[name] = "" // used where no closure declares it: a package-level name
		}
	}
	return out, types
}

// innermost is the last closure of ls, sorted by position, that holds p; nil
// when none does.
func innermost(ls []*ast.FuncLit, p token.Pos) *ast.FuncLit {
	i, _ := slices.BinarySearchFunc(ls, p+1, func(l *ast.FuncLit, p token.Pos) int { return cmp.Compare(l.Pos(), p) })
	for i--; i >= 0; i-- {
		if p < ls[i].End() {
			return ls[i]
		}
	}
	return nil
}

// literalType is the type of T{...} or &T{...}, nil for anything else.
func literalType(e ast.Expr) ast.Expr {
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = u.X
	}
	if c, ok := e.(*ast.CompositeLit); ok {
		return c.Type
	}
	return nil
}

// relations collects calls, type uses and embeddings under n. recv is the
// enclosing method's receiver variable (calls on it resolve to owner), and
// the returned fields are its methods when n is an interface.
func (fc *file) relations(n ast.Node, recv, owner string) (rels []parser.Relation, methods []*ast.Field) {
	tok := fc.tok
	add := func(kind parser.RelationKind, name, tqn string, at ast.Node) {
		if name == "" {
			return
		}
		rels = append(rels, parser.Relation{Kind: kind, TargetName: name, TargetQualifiedName: tqn, Line: fc.line(at.Pos())})
	}
	fc.tparams = map[string]bool{}
	var recvList *ast.FieldList // the owner, not a use of it
	var own ast.Expr            // of a type spec: an inline interface inside it lists another type's methods
	switch n := n.(type) {
	case *ast.FuncDecl:
		if recvList = n.Recv; recvList != nil {
			ast.Inspect(recvList, func(c ast.Node) bool {
				if id, ok := c.(*ast.Ident); ok && fc.typ[id] && id.Name != owner { // T of (s *Stack[T])
					fc.tparams[id.Name] = true
				}
				return true
			})
		}
	case *ast.TypeSpec:
		own = n.Type
	}
	ast.Inspect(n, func(c ast.Node) bool {
		var l *ast.FieldList
		switch c := c.(type) {
		case *ast.FuncType:
			l = c.TypeParams
		case *ast.TypeSpec:
			l = c.TypeParams
		}
		if l != nil {
			for _, f := range l.List {
				for _, id := range f.Names {
					fc.tparams[id.Name] = true
				}
			}
		}
		return true
	})
	locals, localTypes := fc.locals(n)
	// target is callTarget, then the single declared type of a local or
	// parameter operand (s *T, var s T, s := &T{...}): s.M is <module of T>.T.M,
	// then the field type of a struct this file declares, on the receiver or
	// on such a local: s.f.M is <type of f>.M.
	target := func(op ast.Expr, name string) string {
		if tqn := fc.callTarget(op, name, recv, owner, locals); tqn != "" {
			return tqn
		}
		switch op := op.(type) {
		case *ast.Ident:
			if t := localTypes[op.Name]; t != "" {
				return t + "." + name
			}
		case *ast.SelectorExpr:
			x := identName(op.X)
			if x == "" {
				return ""
			}
			st, t := "", localTypes[x]
			if s := t[strings.LastIndex(t, ".")+1:]; x == recv && !locals[recv] {
				st = owner
			} else if x != recv && t != "" && parser.Qualify(fc.module, "", s) == t { // not the shadow's struct for the receiver's field
				st = s
			}
			if ft := fc.fieldTypes[st][op.Sel.Name]; ft != "" {
				return ft + "." + name
			}
		}
		return ""
	}
	// values records each function or method named as a value (passed,
	// assigned, returned, put in a literal: mux.HandleFunc(p, s.h)) with the
	// target a call on it would get, marked Value: only the index sees the
	// whole package, so it tells a function from a var, const or field
	// declared in another file. What it could never link exactly (an operand
	// of unknown type) and what this file shows is no function are skipped.
	values := func(es []ast.Expr) {
		for _, e := range es {
			if kv, ok := e.(*ast.KeyValueExpr); ok { // not the field name or map key
				e = kv.Value
			}
			if fc.typ[e] { // new(T)
				continue
			}
			var id *ast.Ident
			var tqn string
			switch e := e.(type) {
			case *ast.Ident:
				if id = e; !builtins[id.Name] && !constants[id.Name] && !locals[id.Name] && id.Name != recv && !fc.types[id.Name] && !fc.values[id.Name] {
					tqn = parser.Qualify(fc.module, "", id.Name)
				}
			case *ast.SelectorExpr:
				if id = e.Sel; !fc.fields[id.Name] {
					tqn = target(e.X, id.Name) // s := &server{}; HandleFunc(p, s.h)
				}
			}
			if tqn == "" || fc.name(id) == "" {
				continue
			}
			r := parser.Relation{Kind: parser.RelCall, TargetName: id.Name, TargetQualifiedName: tqn, Line: fc.line(id.Pos()), Value: true}
			rels = append(rels, r)
			if len(fc.routers) > 0 {
				fc.valueRels[id.Pos()] = r
			}
		}
	}
	var visit func(c ast.Node) bool
	all := func(es []ast.Expr) {
		for _, e := range es {
			ast.Inspect(e, visit)
		}
	}
	visit = func(c ast.Node) bool {
		switch c := c.(type) {
		case *ast.FieldList:
			return c != recvList
		case *ast.ReturnStmt:
			values(c.Results)
		case *ast.AssignStmt:
			values(c.Rhs) // never the left side (x.f = ...)
		case *ast.GenDecl:
			fc.tok = c.Tok
		case *ast.ValueSpec:
			if fc.tok == token.VAR {
				values(c.Values)
			}
		case *ast.Ident:
			if fc.typ[c] {
				if name, tqn := fc.resolveType(c); tqn != "" {
					add(parser.RelUsesType, name, tqn, c)
				}
			}
		case *ast.SelectorExpr:
			if fc.typ[c] {
				name, tqn := fc.resolveType(c)
				add(parser.RelUsesType, name, tqn, c)
				return false
			}
		case *ast.CallExpr:
			if len(c.Args) == 1 && typeLit(c.Fun) { // []T(x)
				return true
			}
			fn, targs := typeArgs(c.Fun)
			if targs != nil && len(c.Args) == 1 && !c.Ellipsis.IsValid() && typeLike(fn) {
				// "F[int](x)" may be a conversion; without type info it is a
				// generic call unless F is a type declared here.
				kind, name, tqn := fc.genericCall(fn)
				add(kind, name, tqn, c)
				if len(targs) > 1 || typeLit(targs[0]) { // one name may be the index k of m[k](x)
					ast.Inspect(c.Fun, visit)
				}
				ast.Inspect(c.Args[0], visit)
				return false
			}
			switch fn := fn.(type) {
			case *ast.Ident:
				switch name := fc.name(fn); {
				case builtins[name], locals[name], name == recv: // a local or receiver func value is no package symbol
				case fc.types[name]: // conversion to a local type
					add(parser.RelUsesType, name, parser.Qualify(fc.module, "", name), c)
				default:
					add(parser.RelCall, name, parser.Qualify(fc.module, "", name), c)
				}
			case *ast.SelectorExpr:
				// at the field: a chain split over lines is on the method name's line
				name := fc.name(fn.Sel)
				add(parser.RelCall, name, target(fn.X, name), fn.Sel)
			}
			ast.Inspect(c.Fun, visit)
			if c.Ellipsis.IsValid() { // f(xs...) passes a slice
				values(c.Args[:len(c.Args)-1])
			} else {
				values(c.Args)
			}
			all(c.Args)
			return false
		case *ast.CompositeLit:
			if c.Type != nil {
				ast.Inspect(c.Type, visit)
			}
			values(c.Elts)
			all(c.Elts)
			return false
		case *ast.StructType:
			for _, f := range c.Fields.List {
				if len(f.Names) == 0 { // embedded
					name, tqn := fc.resolveType(f.Type)
					add(parser.RelExtends, name, tqn, f)
					continue
				}
				ast.Inspect(f.Type, visit)
			}
			return false
		case *ast.InterfaceType:
			for _, f := range c.Methods.List {
				if len(f.Names) == 0 {
					t := f.Type
					for b, ok := t.(*ast.BinaryExpr); ok; b, ok = t.(*ast.BinaryExpr) { // the first of A | B
						t = b.X
					}
					name, tqn := fc.resolveType(t)
					add(parser.RelExtends, name, tqn, f)
					continue
				}
				if c == own {
					methods = append(methods, f)
				}
				ast.Inspect(f.Type, visit)
			}
			return false
		}
		return true
	}
	fc.tok = tok // locals walked over the groups inside n
	ast.Inspect(n, visit)
	fc.tok = tok
	return rels, methods
}

// callTarget resolves the qualified name of "operand.name(...)": the
// receiver variable, a type declared here (T.M, (*T).M, T{}.M), or an
// import; "" when the operand's type is unknown, as for a parameter or local
// that shadows an import.
func (fc *file) callTarget(operand ast.Expr, name, recv, owner string, locals map[string]bool) string {
	switch op := operand.(type) {
	case *ast.Ident:
		switch id := op.Name; {
		case locals[id]:
			return ""
		case recv != "" && id == recv:
			return parser.Qualify(fc.module, owner, name)
		case fc.types[id]:
			return parser.Qualify(fc.module, id, name)
		case fc.imports[id] != "":
			return fc.imports[id] + "." + name
		}
	case *ast.ParenExpr:
		switch x := op.X.(type) {
		case *ast.StarExpr:
			return fc.callTarget(x.X, name, "", "", locals)
		case *ast.UnaryExpr:
			return fc.callTarget(x.X, name, "", "", locals)
		}
	case *ast.CompositeLit:
		if _, tqn := fc.resolveType(op.Type); tqn != "" {
			return tqn + "." + name
		}
	}
	return ""
}

// genericCall classifies "F[T](x)" / "pkg.F[T](x)", given F: a conversion to a
// type declared in this file, otherwise a call resolved like an identifier or
// an import selector.
func (fc *file) genericCall(fn ast.Expr) (parser.RelationKind, string, string) {
	name, tqn := fc.resolveType(fn)
	switch {
	case builtins[name]:
		return parser.RelUsesType, "", ""
	case identName(bare(fn)) == "":
		return parser.RelCall, name, tqn
	case fc.types[name]:
		return parser.RelUsesType, name, tqn
	}
	return parser.RelCall, name, parser.Qualify(fc.module, "", name)
}

// bare strips pointers, generics and parentheses off a type.
func bare(t ast.Expr) ast.Expr {
	for {
		switch x := t.(type) {
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		case *ast.StarExpr:
			t = x.X
		case *ast.ParenExpr:
			t = x.X
		default:
			return t
		}
	}
}

// resolveType returns the short name of a type and its qualified name:
// an import for pkg.T, this module for a type declared in the file, "" when
// unknown. Pointers, generics and parentheses are stripped.
func (fc *file) resolveType(t ast.Expr) (name, tqn string) {
	switch t := bare(t).(type) {
	case *ast.Ident:
		// Not predeclared, not a type parameter: declared in this package,
		// in this file or another one.
		if name = fc.name(t); name != "" && !builtins[name] && !constants[name] && !fc.tparams[name] {
			tqn = parser.Qualify(fc.module, "", name)
		}
	case *ast.SelectorExpr:
		if name = fc.name(t.Sel); fc.imports[identName(t.X)] != "" {
			tqn = fc.imports[identName(t.X)] + "." + name
		}
	}
	return name, tqn
}

// docAbove returns the comment block that ends on the line right above n,
// without comment markers; "//go:" directives are dropped.
func (fc *file) docAbove(n ast.Node) string {
	i, _ := slices.BinarySearchFunc(fc.comments, n.Pos(), func(c *ast.Comment, p token.Pos) int { return cmp.Compare(c.Pos(), p) })
	first, next := i, fc.off(n.Pos())
	for ; first > 0; first-- {
		start := fc.off(fc.comments[first-1].Pos())
		end := start + commentLen(fc.src[start:])
		// only a line break between them: no code, no blank line
		if gap := fc.src[end:max(end, next)]; len(bytes.TrimSpace(gap)) > 0 || bytes.Count(gap, []byte{'\n'}) != 1 {
			break
		}
		next = start
	}
	var out []string
	for _, c := range fc.comments[first:i] {
		if strings.HasPrefix(c.Text, "/*") {
			for _, l := range strings.Split(strings.TrimSuffix(c.Text[2:], "*/"), "\n") {
				out = append(out, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "*")))
			}
			continue
		}
		if !strings.HasPrefix(c.Text, "//go:") {
			out = append(out, strings.TrimSpace(c.Text[2:]))
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// commentLen is the length of the comment src starts with. Comment.End is
// short of it in a file with CRLF line ends: the text has no carriage returns.
func commentLen(src []byte) int {
	mark, n := []byte("\n"), 0
	if bytes.HasPrefix(src, []byte("/*")) {
		mark, n = []byte("*/"), 2
	}
	if i := bytes.Index(src[n:], mark); i >= 0 {
		return i + 2*n
	}
	return len(src)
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
