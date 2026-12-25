package golang

import (
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
)

// framework is the route vocabulary of one HTTP router, used only in a file
// that imports it: a method named GET on another type is no route elsewhere.
type framework struct {
	name     string
	module   string          // import path without a /vN suffix
	methods  map[string]int  // registration method -> index of its path argument
	group    string          // method returning a sub-router prefixed by its path argument
	last     bool            // the handler is the last argument (after middleware), not the one after the path
	inline   map[string]bool // methods returning a router with the receiver's prefix (chi With, Group)
	pattern  bool            // the path may be a Go 1.22 pattern: "GET /items/{id}", "host.com/x"
	relative bool            // a path without the leading "/" is served: gin joins it to "/", echo adds the "/"
	types    map[string]bool // router types: a parameter, var or field of one is a router
	vars     map[string]bool // package-level routers: http.DefaultServeMux
	ctors    map[string]bool // package functions returning a router
}

var frameworks = []framework{
	{name: "echo", module: "github.com/labstack/echo", group: "Group", relative: true, methods: map[string]int{
		"GET": 0, "POST": 0, "PUT": 0, "DELETE": 0, "PATCH": 0, "OPTIONS": 0, "HEAD": 0, "CONNECT": 0, "TRACE": 0,
		"Any": 0, "Match": 1, "Add": 1, "Static": 0, "File": 0,
	}, types: map[string]bool{"Echo": true, "Group": true}, ctors: map[string]bool{"New": true}},
	{name: "gin", module: "github.com/gin-gonic/gin", group: "Group", last: true, relative: true, inline: map[string]bool{"Use": true}, methods: map[string]int{
		"GET": 0, "POST": 0, "PUT": 0, "DELETE": 0, "PATCH": 0, "OPTIONS": 0, "HEAD": 0,
		"Any": 0, "Match": 1, "Handle": 1, "Static": 0, "StaticFile": 0, "StaticFS": 0,
	}, types: map[string]bool{"Engine": true, "RouterGroup": true, "IRouter": true, "IRoutes": true}, ctors: map[string]bool{"New": true, "Default": true}},
	{name: "chi", module: "github.com/go-chi/chi", group: "Route", inline: map[string]bool{"With": true, "Group": true}, methods: map[string]int{
		"Get": 0, "Post": 0, "Put": 0, "Delete": 0, "Patch": 0, "Options": 0, "Head": 0, "Connect": 0, "Trace": 0,
		"Handle": 0, "HandleFunc": 0, "Method": 1, "MethodFunc": 1, "Mount": 0,
	}, types: map[string]bool{"Router": true, "Mux": true}, ctors: map[string]bool{"NewRouter": true, "NewMux": true}},
	{name: "net/http", module: "net/http", pattern: true, methods: map[string]int{"Handle": 0, "HandleFunc": 0},
		types: map[string]bool{"ServeMux": true}, ctors: map[string]bool{"NewServeMux": true}, vars: map[string]bool{"DefaultServeMux": true}},
}

// join is the path of rel registered on a group at prefix: gin cleans the
// joined path as path.Join does from its base path "/" and keeps a trailing
// slash (its joinPaths), so Group("/") + GET("/x") is /x and GET("x") is /x;
// echo concatenates and adds a missing leading slash (its normalizePathSlash),
// so Group("/api") + GET("ping") is /apiping; the others concatenate.
func (fw *framework) join(prefix, rel string) string {
	if fw.name == "echo" && prefix+rel != "" && !strings.HasPrefix(prefix+rel, "/") {
		return "/" + prefix + rel
	}
	if fw.name == "chi" { // Mount and Route serve the sub-router under the prefix less its trailing "/"
		return strings.TrimSuffix(prefix, "/") + rel
	}
	if fw.name != "gin" || rel == "" {
		return prefix + rel
	}
	p := path.Join("/", prefix, rel)
	if strings.HasSuffix(rel, "/") && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

// noHandler are registration methods whose argument after the path is not a
// handler (a directory or file name).
var noHandler = map[string]bool{"Static": true, "File": true, "StaticFile": true, "StaticFS": true}

// addFramework records the router an import path belongs to and returns it,
// nil for any other path.
func (fc *file) addFramework(path string) *framework {
	if i := strings.LastIndexByte(path, '/'); i > 0 && len(path) > i+2 && path[i+1] == 'v' && strings.Trim(path[i+2:], "0123456789") == "" {
		path = path[:i]
	}
	for i := range frameworks {
		switch {
		case frameworks[i].module != path:
		case frameworks[i].pattern: // net/http last: a chi or gin Handle in a file importing both is theirs
			fc.routers = append(fc.routers, &frameworks[i])
			return &frameworks[i]
		default:
			fc.routers = append([]*framework{&frameworks[i]}, fc.routers...)
			return &frameworks[i]
		}
	}
	return nil
}

// routerType returns the framework of a type naming a router type of an
// imported framework (*echo.Group, chi.Router), nil for any other type.
func (fc *file) routerType(t ast.Expr) *framework {
	if t, ok := bare(t).(*ast.SelectorExpr); ok {
		if fw := fc.fwPkgs[identName(t.X)]; fw != nil && fw.types[t.Sel.Name] {
			return fw
		}
	}
	return nil
}

// newRouter returns the framework of a call of its router constructor
// (echo.New(), chi.NewRouter(), http.NewServeMux()), nil for any other call.
func (fc *file) newRouter(e ast.Expr) *framework {
	if _, fn := methodCall(e); fn != nil {
		if fw := fc.fwPkgs[identName(fn.X)]; fw != nil && fw.ctors[fn.Sel.Name] {
			return fw
		}
	}
	return nil
}

// methodCall splits "x.f(...)" into the call and x.f; both are nil for any
// other expression.
func methodCall(e ast.Expr) (*ast.CallExpr, *ast.SelectorExpr) {
	if call, ok := e.(*ast.CallExpr); ok {
		if fn, ok := call.Fun.(*ast.SelectorExpr); ok {
			return call, fn
		}
	}
	return nil, nil
}

// grp is a router expression: its path prefix and its framework, nil when the
// file does not show it (a field name two structs give different routers).
type grp struct {
	prefix string
	fw     *framework
}

// frameworks returns the imported frameworks a router of g's framework may
// use: only its own when known.
func (fc *file) frameworksOf(g grp) []*framework {
	if g.fw != nil {
		return []*framework{g.fw}
	}
	return fc.routers
}

// routes returns one route symbol per registration call in the function and
// method declarations decls; syms[at[i]] is the symbol of decls[i]. A group
// variable passed to a function of this file gives that function's parameter
// its prefix when every call agrees; each round follows such chains one call
// further, until nothing changes.
func (fc *file) routes(decls []*ast.FuncDecl, at []int, syms []parser.Symbol) []parser.Symbol {
	var out []parser.Symbol
	params := map[string]map[int]string{}
	const last = 16 // a function calling itself with a longer prefix never settles
	for round := 0; ; round++ {
		out = out[:0]
		seen := map[string]map[int]string{}
		for i, d := range decls {
			var p map[int]string
			if d.Recv == nil {
				p = params[syms[at[i]].Name]
			}
			out = fc.declRoutes(d, &syms[at[i]], p, seen, out)
		}
		if round == last || fmt.Sprint(seen) == fmt.Sprint(params) { // fmt prints maps sorted
			break
		}
		if round == last-1 { // what still changes stays as written
			for name, p := range seen {
				for j, prefix := range p {
					if params[name][j] != prefix {
						p[j] = ""
					}
				}
			}
		}
		params = seen
	}
	return out
}

// declRoutes walks one declaration in source order, tracking the prefix of
// each group variable (by its text, so s.api works too).
func (fc *file) declRoutes(decl *ast.FuncDecl, sym *parser.Symbol, params map[int]string, seen map[string]map[int]string, out []parser.Symbol) []parser.Symbol {
	if decl.Body == nil {
		return out
	}
	groups := map[string]grp{}
	fc.declLocals, _ = fc.locals(decl)
	mounts := fc.mounts(decl)
	i := 0
	for _, pd := range decl.Type.Params.List {
		fw := fc.routerType(pd.Type)
		for _, id := range pd.Names {
			if fw != nil {
				groups[id.Name] = grp{params[i], fw} // "" when no call in the file shows its prefix
			}
			i++
		}
	}
	// declared holds the names declared with := in the scope n opens, so an
	// inner api := r.Group("/x") ends with its block.
	var walk func(n ast.Node, groups map[string]grp, declared map[string]bool)
	walk = func(n ast.Node, groups map[string]grp, declared map[string]bool) {
		ast.Inspect(n, func(c ast.Node) bool {
			if blockScope(c) {
				if c == n {
					return true
				}
				inner, innerDeclared := maps.Clone(groups), map[string]bool{}
				walk(c, inner, innerDeclared)
				for k, v := range inner { // an assignment to an outer variable outlives the block
					if !innerDeclared[k] {
						groups[k] = v
					}
				}
				return false
			}
			switch c := c.(type) {
			case *ast.GenDecl:
				return c.Tok == token.VAR
			case *ast.AssignStmt, *ast.ValueSpec:
				l, r, short := assigned(c)
				var p grp
				ok := false
				if len(l) == 1 && len(r) == 1 {
					p, ok = fc.router(r[0], groups)
					// r := chi.NewRouter() mounted below at one path: its routes are served under it
					if m := mounts[c.Pos()]; ok && m != nil && fc.newRouter(r[0]) != nil && p.fw.name == "chi" {
						if at, ok := fc.mountedOn(m, mounts, groups, 0); ok {
							p.prefix = p.fw.join(at.prefix, m.path)
						}
					}
				}
				for _, v := range l {
					switch name := fc.text(v); {
					case ok:
						groups[name] = p
					case short: // a new variable that is no group shadows an outer one
						delete(groups, name)
					}
					if short {
						declared[fc.text(v)] = true
					}
				}
			case *ast.CallExpr:
				switch fn := c.Fun.(type) {
				case *ast.Ident: // f(g): g's prefix reaches f's parameter
					name := fn.Name
					for j, a := range c.Args {
						p := fc.prefix(a, groups) // "" for anything that is no group
						if seen[name] == nil {
							seen[name] = map[int]string{}
						}
						if q, dup := seen[name][j]; dup && q != p {
							p = "" // calls disagree: the path stays as written
						}
						seen[name][j] = p
					}
				case *ast.SelectorExpr:
					if body, param, p, ok := fc.scope(c, fn, groups); ok {
						inner := maps.Clone(groups) // the closure's parameter shadows an outer router
						inner[param] = p
						walk(body, inner, map[string]bool{})
						return false
					}
					if s, ok := fc.route(c, fn, groups, sym); ok {
						out = append(out, s)
					}
				}
			}
			return true
		})
	}
	walk(decl.Body, groups, map[string]bool{})
	return out
}

// mountedOn is the router m mounts on. One this function creates, also below
// the mounted router, takes its prefix from its own mount.
func (fc *file) mountedOn(m *mount, mounts map[token.Pos]*mount, groups map[string]grp, depth int) (grp, bool) {
	if m.made == token.NoPos {
		return fc.router(m.recv, groups)
	}
	if up := mounts[m.made]; up != nil && depth < 16 { // two routers mounted on each other end somewhere
		if at, ok := fc.mountedOn(up, mounts, groups, depth+1); ok {
			return grp{prefix: strings.TrimSuffix(at.prefix, "/") + up.path}, true
		}
	}
	return grp{}, true
}

// scope matches chi's r.Route("/x", func(r chi.Router) {...}) and
// r.Group(func(r chi.Router) {...}): the closure body, its router
// parameter's name and that router's prefix.
func (fc *file) scope(call *ast.CallExpr, fn *ast.SelectorExpr, groups map[string]grp) (*ast.BlockStmt, string, grp, bool) {
	if len(call.Args) == 0 {
		return nil, "", grp{}, false
	}
	lit, ok := call.Args[len(call.Args)-1].(*ast.FuncLit)
	if !ok {
		return nil, "", grp{}, false
	}
	var param string
	if pds := lit.Type.Params.List; len(pds) > 0 && len(pds[0].Names) > 0 {
		param = pds[0].Names[0].Name
	}
	if param == "" || !slices.ContainsFunc(fc.routers, func(fw *framework) bool { return fw.inline != nil }) {
		return nil, "", grp{}, false
	}
	p, ok := fc.router(fn.X, groups)
	if ok && !fc.inline(fn.Sel.Name) {
		p, ok = fc.groupPrefix(call, fn.Sel.Name, p)
	}
	return lit.Body, param, p, ok
}

// route builds the symbol of "recv.Method(path, handler, ...)" when recv is
// a router the file shows, Method is a registration method of a router the
// file imports and path is a string literal that looks like one.
func (fc *file) route(call *ast.CallExpr, fn *ast.SelectorExpr, groups map[string]grp, sym *parser.Symbol) (parser.Symbol, bool) {
	recv, ok := fc.router(fn.X, groups)
	if !ok { // c.File(path) on an echo.Context, cache.Get(key, v)
		return parser.Symbol{}, false
	}
	method, args := fn.Sel.Name, call.Args
	for _, fw := range fc.frameworksOf(recv) {
		idx, ok := fw.methods[method]
		if !ok || idx >= len(args) {
			continue
		}
		path, ok := fc.pathLiteral(args[idx], fw, recv.fw != nil)
		if !ok {
			continue
		}
		verb := method
		if fw.pattern {
			var v string
			if v, path = splitMethod(path); v != "" {
				verb = v
			}
		}
		var handler ast.Expr
		// gin takes any number of handlers: g.OPTIONS("/*any") is served by the group's middleware
		if !noHandler[method] && (idx+1 < len(args) || !fw.last) {
			if idx+1 >= len(args) {
				continue
			}
			handler = args[idx+1]
			if _, ok := stringLit(handler); ok {
				continue // Header().Add("k", "v")
			}
			if fw.last {
				handler = args[len(args)-1]
			}
		}
		name := fw.join(recv.prefix, path)
		if name == "" {
			name = "/"
		}
		s := fc.base(call, name, parser.KindRoute, sym.Name)
		s.Doc = "" // a comment above a call is not about the route alone
		s.Exported = !fc.test
		s.Metadata = map[string]string{"framework": fw.name, "method": verb}
		if r, ok := fc.handlerRelation(handler); ok {
			s.Relations = []parser.Relation{r}
		}
		return s, true
	}
	return parser.Symbol{}, false
}

// handlerRelation is the value relation the enclosing declaration already
// has for the handler argument (a function, method value or package
// function); an inline func literal or an operand of unknown type has none.
func (fc *file) handlerRelation(h ast.Expr) (parser.Relation, bool) {
	if s, ok := h.(*ast.SelectorExpr); ok {
		h = s.Sel
	}
	id, ok := h.(*ast.Ident)
	if !ok {
		return parser.Relation{}, false
	}
	r, ok := fc.valueRels[id.Pos()]
	return r, ok
}

// inline reports a method that returns a router with the prefix of its receiver.
func (fc *file) inline(method string) bool {
	return slices.ContainsFunc(fc.routers, func(fw *framework) bool { return fw.inline[method] })
}

// groupPrefix returns the router of "recv.Group(path, ...)" on the router recv:
// the full prefix, and the framework whose group method it is.
func (fc *file) groupPrefix(call *ast.CallExpr, method string, recv grp) (grp, bool) {
	if len(call.Args) == 0 {
		return grp{}, false
	}
	for _, fw := range fc.frameworksOf(recv) {
		if fw.group != method {
			continue
		}
		if path, ok := fc.pathLiteral(call.Args[0], fw, recv.fw != nil); ok {
			return grp{fw.join(recv.prefix, path), fw}, true
		}
	}
	return grp{}, false
}

// maxChain is how many calls of r.Group("/a").Group("/b")... are followed: each
// call of a chain resolves the ones before it, so the time grows with the square
// of their number.
const maxChain = 64

// router returns the path prefix of a router expression and whether the
// file shows it is a router of an imported framework: a tracked group or
// router variable, a Group(...) or With(...) call on one, a constructor call,
// a top-level var or a struct field of a router type, the net/http package.
// The prefix is "" for the root or a router whose prefix the file does not
// show (a parameter, a field set elsewhere).
// A local that is none of these hides the top-level var or the http import of
// its name.
func (fc *file) router(e ast.Expr, groups map[string]grp) (grp, bool) {
	if fc.depth++; fc.depth > maxChain {
		fc.depth--
		return grp{}, false
	}
	defer func() { fc.depth-- }()
	switch e := e.(type) {
	case *ast.CallExpr:
		if fw := fc.newRouter(e); fw != nil {
			return grp{fw: fw}, true
		}
		_, fn := methodCall(e)
		if fn == nil {
			break
		}
		inline := fc.inline(fn.Sel.Name)
		if !inline && !slices.ContainsFunc(fc.routers, func(fw *framework) bool { return fw.group == fn.Sel.Name }) {
			break
		}
		recv, ok := fc.router(fn.X, groups) // once: a second time here doubles the work at each call of a chain
		if !ok {
			break
		}
		if g, ok := fc.groupPrefix(e, fn.Sel.Name, recv); ok {
			return g, true
		}
		if inline { // r.With(mw).Get(...)
			return recv, true
		}
	case *ast.SelectorExpr:
		if g, ok := groups[fc.text(e)]; ok {
			return g, true
		}
		field := e.Sel.Name
		if fw := fc.fwPkgs[identName(e.X)]; fw != nil && fw.vars[field] {
			return grp{fw: fw}, true
		}
		fw, ok := fc.routerFields[field]
		return grp{fw: fw}, ok
	case *ast.Ident:
		name := e.Name
		if g, ok := groups[name]; ok {
			return g, true
		}
		if fc.declLocals[name] {
			return grp{}, false
		}
		if fw := fc.fwPkgs[name]; fw != nil && fw.pattern { // http.HandleFunc
			return grp{fw: fw}, true
		}
		fw, ok := fc.routerVars[name]
		return grp{fw: fw}, ok
	}
	return grp{}, false
}

// prefix is the path prefix of a router expression, "" for anything else.
func (fc *file) prefix(recv ast.Expr, groups map[string]grp) string {
	g, _ := fc.router(recv, groups)
	return g.prefix
}

// pathLiteral unquotes a string literal that is "" or starts with "/"; a
// pattern may also be "[METHOD ][host]/path" (net/http since Go 1.22), and a
// gin or echo path any string (gin joins it to "/", echo adds the "/"). tied
// says the receiver's framework is known to be fw.
func (fc *file) pathLiteral(n ast.Expr, fw *framework, tied bool) (string, bool) {
	s, ok := fc.static(n)
	if !ok {
		return "", false
	}
	p := s
	if fw.pattern {
		_, p = splitMethod(s)
		if i := strings.IndexByte(p, '/'); i > 0 {
			p = p[i:] // a host pattern: example.com/x, localhost/x
		}
	}
	// A receiver of unknown framework (a top-level var, a struct field) needs
	// every router the file imports (net/http aside) to serve a path without
	// the "/" (chi panics on it).
	relative := fw.relative && (tied || !slices.ContainsFunc(fc.routers, func(o *framework) bool { return !o.relative && !o.pattern }))
	if s != "" && !relative && (p == "" || p[0] != '/') {
		return "", false
	}
	return s, true
}

// splitMethod splits a net/http pattern as ServeMux does: the method is the
// text before the first space or tab, case kept ("get" is a method of its own).
func splitMethod(s string) (method, rest string) {
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i], strings.TrimLeft(s[i+1:], " \t")
	}
	return "", s
}

// stringLit unquotes e when it is a string literal.
func stringLit(e ast.Expr) (string, bool) {
	l, ok := e.(*ast.BasicLit)
	if !ok || l.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(l.Value)
	return s, err == nil
}

// static is the value of a path the file spells out: a string literal, a
// string const declared at the top of this file, or path.Join of those
// (listmonk's path.Join(uriAdmin, "/lists")); a local of the name shadows it.
func (fc *file) static(n ast.Expr) (string, bool) {
	switch n := n.(type) {
	case *ast.Ident:
		s, ok := fc.consts[n.Name]
		return s, ok && !fc.declLocals[n.Name]
	case *ast.CallExpr:
		_, fn := methodCall(n)
		if fn == nil || fn.Sel.Name != "Join" {
			return "", false
		}
		if pkg := identName(fn.X); fc.imports[pkg] != "path" || fc.declLocals[pkg] {
			return "", false
		}
		var parts []string
		for _, a := range n.Args {
			s, ok := fc.static(a)
			if !ok {
				return "", false
			}
			parts = append(parts, s)
		}
		return path.Join(parts...), true
	}
	return stringLit(n)
}

// blockScope reports the statements that open a scope: a name declared in one
// ends with it.
func blockScope(n ast.Node) bool {
	switch n.(type) {
	case *ast.BlockStmt, *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		return true
	}
	return false
}

// mount is where a router variable is mounted: recv.Mount(path, name).
type mount struct {
	recv ast.Expr
	path string
	made token.Pos // position of the assignment that created recv in this function, NoPos when none did
}

// assigned gives the two sides of x := v, x = v or var x = v, and whether it
// declares x.
func assigned(n ast.Node) (l, r []ast.Expr, declares bool) {
	switch n := n.(type) {
	case *ast.AssignStmt:
		return n.Lhs, n.Rhs, n.Tok == token.DEFINE
	case *ast.ValueSpec:
		for _, id := range n.Names {
			l = append(l, id)
		}
		r = n.Values
	}
	return l, r, true
}

// mounts maps a router assignment (x := chi.NewRouter(), by its position) to
// the X.Mount(path, x) that serves it: the last router assigned to that name
// before the Mount, in the same function body or closure. Another closure's x,
// an x declared in an inner block that has ended and an x assigned after the
// Mount are other routers; a router mounted at
// two paths maps to nil, so its paths stay as written.
func (fc *file) mounts(decl *ast.FuncDecl) map[token.Pos]*mount {
	out := map[token.Pos]*mount{}
	// declared holds the names the scope n opens declares: they end with it.
	var walk func(n ast.Node, last map[string]token.Pos, declared map[string]bool)
	walk = func(n ast.Node, last map[string]token.Pos, declared map[string]bool) {
		ast.Inspect(n, func(c ast.Node) bool {
			if blockScope(c) && c != n {
				inner, innerDeclared := maps.Clone(last), map[string]bool{}
				walk(c, inner, innerDeclared)
				for k := range innerDeclared { // the block's own name ends with it
					if v, ok := last[k]; ok {
						inner[k] = v
					} else {
						delete(inner, k)
					}
				}
				clear(last) // an assignment to an outer variable outlives the block
				maps.Copy(last, inner)
				return false
			}
			switch c := c.(type) {
			case *ast.GenDecl:
				return c.Tok == token.VAR
			case *ast.FuncLit:
				if c != n {
					walk(c, map[string]token.Pos{}, map[string]bool{})
					return false
				}
			case *ast.AssignStmt, *ast.ValueSpec:
				l, r, declares := assigned(c)
				for _, v := range l {
					if declares {
						declared[fc.text(v)] = true
					}
				}
				if len(l) == 1 && len(r) == 1 {
					if delete(last, fc.text(l[0])); fc.newRouter(r[0]) != nil {
						last[fc.text(l[0])] = c.Pos()
					}
				}
			case *ast.CallExpr:
				_, fn := methodCall(c)
				if fn == nil || fn.Sel.Name != "Mount" || len(c.Args) != 2 {
					return true
				}
				at, known := last[fc.text(c.Args[1])]
				if !known {
					return true
				}
				p, ok := fc.static(c.Args[0])
				if m, dup := out[at]; !ok || dup && (m == nil || m.path != p) {
					out[at] = nil
				} else {
					out[at] = &mount{fn.X, p, last[fc.text(fn.X)]}
				}
			}
			return true
		})
	}
	walk(decl.Body, map[string]token.Pos{}, map[string]bool{})
	return out
}
