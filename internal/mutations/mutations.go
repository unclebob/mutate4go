package mutations

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
)

type Site struct {
	Index       int
	File        string
	Line        int
	Column      int
	StartOffset int
	EndOffset   int
	Original    string
	Mutant      string
	Category    string
	Description string
	FunctionID  string
	// Schema says how the site can be switched on at run time inside one
	// shared build; nil means it can only be tested by compiling its own mutant.
	Schema *Schema
}

// Schema forms. Each one must evaluate every operand exactly as often, and in
// the same order, as the original expression, or the mutant would differ from
// the textual one in more than the mutated token.
const (
	FormBool    = "bool"    // true/false literal
	FormEqual   = "equal"   // == / != : XOR with the switch, works for any type
	FormLogic   = "logic"   // && / || : right operand stays lazy inside a closure
	FormOrdered = "ordered" // < <= > >= through a generic helper
	FormArith   = "arith"   // + - * through a generic helper
	FormLit     = "lit"     // 0/1 literal typed by default as int
	FormLitLike = "litlike" // 0/1 literal typed after a side-effect-free peer operand
	FormLitType = "littype" // 0/1 literal typed by an explicit declared type
)

type Schema struct {
	Form       string
	Generic    bool
	ExprStart  int
	ExprEnd    int
	LeftStart  int
	LeftEnd    int
	RightStart int
	RightEnd   int
	PeerStart  int
	PeerEnd    int
	TypeText   string
}

type Function struct {
	ID        string
	Name      string
	StartLine int
	EndLine   int
	Text      string
}

func Discover(path string) ([]Site, []Function, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return DiscoverSource(path, content)
}

// DiscoverSource analyzes content as if it were the file at path, so callers can
// work on an in-memory copy (manifest stripped) without rewriting the file.
func DiscoverSource(path string, content []byte) ([]Site, []Function, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, content, 0)
	if err != nil {
		return nil, nil, err
	}
	functions := extractFunctions(fset, content, file)
	w := &walker{fset: fset, path: path, content: content, functions: functions}
	w.walk(file)
	sites := w.sites
	sort.SliceStable(sites, func(i, j int) bool {
		if sites[i].Line == sites[j].Line {
			return sites[i].Column < sites[j].Column
		}
		return sites[i].Line < sites[j].Line
	})
	for i := range sites {
		sites[i].Index = i
	}
	return sites, functions, nil
}

// IsGenerated reports whether the file carries the standard
// "// Code generated ... DO NOT EDIT." header.
func IsGenerated(path string, content []byte) bool {
	file, err := parser.ParseFile(token.NewFileSet(), path, content, parser.PackageClauseOnly|parser.ParseComments)
	if err != nil {
		return false
	}
	return ast.IsGenerated(file)
}

func Apply(content string, site Site) string {
	return content[:site.StartOffset] + site.Mutant + content[site.EndOffset:]
}

type walker struct {
	fset      *token.FileSet
	path      string
	content   []byte
	functions []Function
	stack     []ast.Node
	sites     []Site
}

func (w *walker) walk(root ast.Node) {
	ast.Inspect(root, func(node ast.Node) bool {
		if node == nil {
			w.stack = w.stack[:len(w.stack)-1]
			return false
		}
		w.visit(node)
		w.stack = append(w.stack, node)
		return true
	})
}

func (w *walker) parent(depth int) ast.Node {
	i := len(w.stack) - 1 - depth
	if i < 0 {
		return nil
	}
	return w.stack[i]
}

func (w *walker) visit(node ast.Node) {
	switch n := node.(type) {
	case *ast.BasicLit:
		if n.Kind != token.INT || (n.Value != "0" && n.Value != "1") {
			return
		}
		mutant := "1"
		if n.Value == "1" {
			mutant = "0"
		}
		w.add(n, n.Pos(), n.End(), n.Value, mutant, "constant", w.literalSchema(n))
	case *ast.Ident:
		if n.Name == "true" || n.Name == "false" {
			w.add(n, n.Pos(), n.End(), n.Name, boolMutant(n.Name), "boolean", w.boolSchema(n))
		}
	case *ast.BinaryExpr:
		if mutant, category, ok := binaryMutant(n.Op); ok {
			pos := n.OpPos
			w.add(n, pos, pos+token.Pos(len(n.Op.String())), n.Op.String(), mutant, category, w.binarySchema(n))
		}
	}
}

func (w *walker) add(node ast.Node, start, end token.Pos, original, mutant, category string, schema *Schema) {
	position := w.fset.Position(start)
	id := functionIDAtLine(w.functions, position.Line)
	// Package-level initializers run before the test binary starts recording
	// environment reads, so a switched site there could be served a stale
	// cached test result.
	if id == "" || w.inConstantContext(node) {
		schema = nil
	}
	w.sites = append(w.sites, Site{
		File:        w.path,
		Line:        position.Line,
		Column:      position.Column,
		StartOffset: position.Offset,
		EndOffset:   w.fset.Position(end).Offset,
		Original:    original,
		Mutant:      mutant,
		Category:    category,
		Description: original + " -> " + mutant,
		FunctionID:  id,
		Schema:      schema,
	})
}

func (w *walker) off(pos token.Pos) int {
	return w.fset.Position(pos).Offset
}

// inConstantContext reports positions where Go demands a constant expression,
// which a run-time switch can never satisfy.
func (w *walker) inConstantContext(node ast.Node) bool {
	child := node
	for i := len(w.stack) - 1; i >= 0; i-- {
		switch n := w.stack[i].(type) {
		case *ast.GenDecl:
			if n.Tok == token.CONST {
				return true
			}
		case *ast.ArrayType:
			if n.Len != nil && child == ast.Node(n.Len) {
				return true
			}
		case *ast.KeyValueExpr:
			// Array and slice literal keys must be constants.
			if child == ast.Node(n.Key) {
				return true
			}
		case *ast.CaseClause:
			// A constant case value can collide with another one once
			// mutated, so its mutant may not compile; a switched case
			// value never collides and would hide that.
			switch node.(type) {
			case *ast.BasicLit, *ast.Ident:
				for _, e := range n.List {
					if ast.Node(e) == child {
						return true
					}
				}
			}
		}
		child = w.stack[i]
	}
	return false
}

func (w *walker) boolSchema(n *ast.Ident) *Schema {
	if _, ok := w.parent(0).(*ast.SelectorExpr); ok {
		return nil
	}
	return &Schema{Form: FormBool, ExprStart: w.off(n.Pos()), ExprEnd: w.off(n.End())}
}

func (w *walker) binarySchema(n *ast.BinaryExpr) *Schema {
	s := &Schema{
		ExprStart:  w.off(n.Pos()),
		ExprEnd:    w.off(n.End()),
		LeftStart:  w.off(n.X.Pos()),
		LeftEnd:    w.off(n.X.End()),
		RightStart: w.off(n.Y.Pos()),
		RightEnd:   w.off(n.Y.End()),
	}
	switch n.Op {
	case token.EQL, token.NEQ:
		s.Form = FormEqual
	case token.LAND, token.LOR:
		s.Form = FormLogic
	case token.LSS, token.LEQ, token.GTR, token.GEQ:
		s.Form, s.Generic = FormOrdered, true
	case token.ADD, token.SUB, token.MUL:
		// Untyped constant arithmetic is exact; the run-time helper would
		// overflow or round where the original never did.
		if constantLike(n.X) && constantLike(n.Y) {
			return nil
		}
		// "x * 0" mutates to a constant division by zero, which does not
		// compile; at run time it would panic or yield Inf instead.
		if n.Op == token.MUL && constantLike(n.Y) {
			return nil
		}
		s.Form, s.Generic = FormArith, true
	default:
		return nil
	}
	return s
}

func (w *walker) literalSchema(n *ast.BasicLit) *Schema {
	s := &Schema{ExprStart: w.off(n.Pos()), ExprEnd: w.off(n.End()), Generic: true}
	if w.literalChecksAtCompileTime(n) {
		return nil
	}
	switch p := w.parent(0).(type) {
	case *ast.BinaryExpr:
		if p.Op == token.SHL || p.Op == token.SHR || p.Op == token.LAND || p.Op == token.LOR {
			break
		}
		peer := p.X
		if peer == ast.Expr(n) {
			peer = p.Y
		}
		if sideEffectFree(peer) {
			s.Form, s.PeerStart, s.PeerEnd = FormLitLike, w.off(peer.Pos()), w.off(peer.End())
			return s
		}
	case *ast.AssignStmt:
		if p.Tok != token.DEFINE && len(p.Lhs) == len(p.Rhs) {
			for i, rhs := range p.Rhs {
				if rhs == ast.Expr(n) && sideEffectFree(p.Lhs[i]) {
					s.Form, s.PeerStart, s.PeerEnd = FormLitLike, w.off(p.Lhs[i].Pos()), w.off(p.Lhs[i].End())
					return s
				}
			}
		}
	case *ast.ValueSpec:
		if p.Type != nil {
			s.Form, s.TypeText = FormLitType, string(w.content[w.off(p.Type.Pos()):w.off(p.Type.End())])
			return s
		}
	}
	// A bare helper call is typed int. That is only safe when no untyped
	// float, complex or rune constant shares the constant expression, where
	// forcing int would silently change the value or type instead of failing
	// to compile.
	if w.mixesNonIntConstants() {
		return nil
	}
	s.Form = FormLit
	return s
}

// literalChecksAtCompileTime reports literals the compiler checks against
// their neighbours: constant divisors, constant indices into arrays, constant
// slice bounds and make sizes. Their textual mutant may fail to compile where
// a switched one would only panic at run time.
func (w *walker) literalChecksAtCompileTime(n *ast.BasicLit) bool {
	switch p := w.parent(0).(type) {
	case *ast.BinaryExpr:
		return (p.Op == token.QUO || p.Op == token.REM) && p.Y == ast.Expr(n)
	case *ast.AssignStmt:
		return p.Tok == token.QUO_ASSIGN || p.Tok == token.REM_ASSIGN
	case *ast.IndexExpr, *ast.SliceExpr:
		return true
	case *ast.CallExpr:
		fn, ok := p.Fun.(*ast.Ident)
		return ok && fn.Name == "make"
	}
	return false
}

func (w *walker) mixesNonIntConstants() bool {
	var root ast.Node
	for i := len(w.stack) - 1; i >= 0; i-- {
		switch w.stack[i].(type) {
		case *ast.BinaryExpr, *ast.ParenExpr, *ast.UnaryExpr:
			root = w.stack[i]
			continue
		}
		break
	}
	if root == nil {
		return false
	}
	found := false
	ast.Inspect(root, func(node ast.Node) bool {
		if lit, ok := node.(*ast.BasicLit); ok && lit.Kind != token.INT && lit.Kind != token.STRING {
			found = true
		}
		return !found
	})
	return found
}

func sideEffectFree(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name != "_" && e.Name != "true" && e.Name != "false" && e.Name != "nil" && e.Name != "iota"
	case *ast.SelectorExpr:
		return sideEffectFree(e.X)
	case *ast.ParenExpr:
		return sideEffectFree(e.X)
	default:
		return false
	}
}

func constantLike(expr ast.Expr) bool {
	ok := true
	ast.Inspect(expr, func(node ast.Node) bool {
		switch node.(type) {
		case nil, *ast.BasicLit, *ast.BinaryExpr, *ast.UnaryExpr, *ast.ParenExpr:
			return ok
		default:
			ok = false
			return false
		}
	})
	return ok
}

func binaryMutant(op token.Token) (string, string, bool) {
	switch op {
	case token.ADD:
		return "-", "arithmetic", true
	case token.SUB:
		return "+", "arithmetic", true
	case token.MUL:
		return "/", "arithmetic", true
	case token.GTR:
		return ">=", "comparison", true
	case token.GEQ:
		return ">", "comparison", true
	case token.LSS:
		return "<=", "comparison", true
	case token.LEQ:
		return "<", "comparison", true
	case token.EQL:
		return "!=", "equality", true
	case token.NEQ:
		return "==", "equality", true
	case token.LAND:
		return "||", "logical", true
	case token.LOR:
		return "&&", "logical", true
	default:
		return "", "", false
	}
}

func boolMutant(value string) string {
	if value == "true" {
		return "false"
	}
	return "true"
}

func extractFunctions(fset *token.FileSet, content []byte, file *ast.File) []Function {
	var functions []Function
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		start := fset.Position(fn.Pos())
		end := fset.Position(fn.End())
		functions = append(functions, Function{
			ID:        functionID(fn),
			Name:      functionName(fn),
			StartLine: start.Line,
			EndLine:   end.Line,
			Text:      string(content[start.Offset:end.Offset]),
		})
	}
	return functions
}

func functionID(fn *ast.FuncDecl) string {
	return "func/" + functionName(fn)
}

func functionName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return receiverName(fn.Recv.List[0].Type) + "." + fn.Name.Name
}

func receiverName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return receiverName(t.X)
	case *ast.IndexExpr:
		return receiverName(t.X)
	case *ast.IndexListExpr:
		return receiverName(t.X)
	default:
		return "receiver"
	}
}

func functionIDAtLine(functions []Function, line int) string {
	for _, fn := range functions {
		if line >= fn.StartLine && line <= fn.EndLine {
			return fn.ID
		}
	}
	return ""
}
