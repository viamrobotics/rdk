// Package main is a linter that requires the context-aware logger methods wherever a context is
// available, so that logs carry the trace ID of the request they were written under.
package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/singlechecker"
)

const (
	loggingPkgPath  = "go.viam.com/rdk/logging"
	nolintDirective = "nolint:ctxlog"
)

var contextAwareMethods = map[string]string{
	"Debug": "CDebug", "Debugf": "CDebugf", "Debugw": "CDebugw",
	"Info": "CInfo", "Infof": "CInfof", "Infow": "CInfow",
	"Warn": "CWarn", "Warnf": "CWarnf", "Warnw": "CWarnw",
	"Error": "CError", "Errorf": "CErrorf", "Errorw": "CErrorw",
}

// Analyzer reports calls to a logger method that drops the context when the calling function has
// one. Run with -fix to rewrite them.
var Analyzer = &analysis.Analyzer{
	Name: "ctxlog",
	Doc:  "require context-aware logger methods (CInfof, CErrorw, ...) where a context.Context is in scope",
	Run:  run,
}

func main() {
	singlechecker.Main(Analyzer)
}

func run(pass *analysis.Pass) (any, error) {
	facts := collectFacts(pass)

	for _, file := range pass.Files {
		if strings.HasSuffix(pass.Fset.Position(file.Pos()).Filename, "_test.go") {
			continue
		}

		suppressedLines := map[int]bool{}
		for _, group := range file.Comments {
			for _, comment := range group.List {
				if strings.Contains(comment.Text, nolintDirective) {
					suppressedLines[pass.Fset.Position(comment.Pos()).Line] = true
				}
			}
		}

		var ancestors []ast.Node
		ast.Inspect(file, func(node ast.Node) bool {
			if node == nil {
				ancestors = ancestors[:len(ancestors)-1]
				return true
			}
			ancestors = append(ancestors, node)

			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			contextAware, ok := contextAwareMethods[sel.Sel.Name]
			if !ok || !isLoggingMethod(pass, sel, contextAware) {
				return true
			}
			ctxName := contextInScope(pass, facts, ancestors, call.Pos())
			if ctxName == "" || suppressedLines[pass.Fset.Position(call.End()).Line] {
				return true
			}

			ctxArg := ctxName
			if len(call.Args) > 0 {
				ctxArg += ", "
			}
			pass.Report(analysis.Diagnostic{
				Pos:     sel.Sel.Pos(),
				End:     sel.Sel.End(),
				Message: fmt.Sprintf("use %s(%s, ...) so the log carries the trace ID from %s", contextAware, ctxName, ctxName),
				SuggestedFixes: []analysis.SuggestedFix{{
					Message: fmt.Sprintf("call %s with %s", contextAware, ctxName),
					TextEdits: []analysis.TextEdit{
						{Pos: sel.Sel.Pos(), End: sel.Sel.End(), NewText: []byte(contextAware)},
						{Pos: call.Lparen + 1, End: call.Lparen + 1, NewText: []byte(ctxArg)},
					},
				}},
			})
			return true
		})
	}
	return nil, nil
}

func isLoggingMethod(pass *analysis.Pass, sel *ast.SelectorExpr, contextAware string) bool {
	method, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	if !ok || method.Pkg() == nil || method.Pkg().Path() != loggingPkgPath {
		return false
	}
	receiver := pass.TypesInfo.TypeOf(sel.X)
	if receiver == nil {
		return false
	}
	counterpart, _, _ := types.LookupFieldOrMethod(receiver, true, pass.Pkg, contextAware)
	return counterpart != nil
}

// facts holds what the linter needs to know about a package's local variables before it can judge
// a single log call.
type facts struct {
	// background holds contexts built from context.Background or context.TODO, which can never
	// carry a trace.
	background map[*types.Var]bool
	// escaping holds local variables that hold a func literal and are used for anything other than
	// being called on the spot, so the literal may run after the function that declared it returns.
	escaping map[*types.Var]bool
}

func collectFacts(pass *analysis.Pass) *facts {
	f := &facts{background: map[*types.Var]bool{}, escaping: map[*types.Var]bool{}}
	params := map[*types.Var]bool{}

	localVar := func(expr ast.Expr) *types.Var {
		ident, ok := expr.(*ast.Ident)
		if !ok {
			return nil
		}
		v, _ := pass.TypesInfo.ObjectOf(ident).(*types.Var)
		return v
	}
	markBackground := func(lhs, rhs []ast.Expr) {
		if len(rhs) != 1 || !f.rootedInBackground(pass, rhs[0]) {
			return
		}
		for _, target := range lhs {
			if v := localVar(target); v != nil && isContext(v.Type()) && !params[v] {
				f.background[v] = true
			}
		}
	}

	for _, file := range pass.Files {
		var ancestors []ast.Node
		ast.Inspect(file, func(node ast.Node) bool {
			if node == nil {
				ancestors = ancestors[:len(ancestors)-1]
				return true
			}
			ancestors = append(ancestors, node)

			switch n := node.(type) {
			case *ast.FuncType:
				for _, field := range n.Params.List {
					for _, name := range field.Names {
						if v, ok := pass.TypesInfo.Defs[name].(*types.Var); ok {
							params[v] = true
						}
					}
				}
			case *ast.AssignStmt:
				markBackground(n.Lhs, n.Rhs)
			case *ast.ValueSpec:
				lhs := make([]ast.Expr, len(n.Names))
				for i, name := range n.Names {
					lhs[i] = name
				}
				markBackground(lhs, n.Values)
			case *ast.Ident:
				v, ok := pass.TypesInfo.Uses[n].(*types.Var)
				if !ok || v.IsField() {
					return true
				}
				if _, isFunc := v.Type().Underlying().(*types.Signature); !isFunc {
					return true
				}
				if !calledInPlace(ancestors, v) {
					f.escaping[v] = true
				}
			}
			return true
		})
	}
	return f
}

func (f *facts) rootedInBackground(pass *analysis.Pass, expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		v, ok := pass.TypesInfo.Uses[e].(*types.Var)
		return ok && f.background[v]
	case *ast.CallExpr:
		sel, ok := e.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
		if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "context" {
			return false
		}
		if fn.Name() == "Background" || fn.Name() == "TODO" {
			return true
		}
		return len(e.Args) > 0 && f.rootedInBackground(pass, e.Args[0])
	}
	return false
}

// calledInPlace reports whether the use of v at the end of ancestors is a direct call that runs
// before the function declaring v returns: not started with go, and not inside another closure
// that could itself run later.
func calledInPlace(ancestors []ast.Node, v *types.Var) bool {
	use := len(ancestors) - 1
	if use < 1 {
		return false
	}
	call, ok := ancestors[use-1].(*ast.CallExpr)
	if !ok || call.Fun != ancestors[use] {
		return false
	}
	if use >= 2 {
		if _, spawned := ancestors[use-2].(*ast.GoStmt); spawned {
			return false
		}
	}
	for i := use - 1; i >= 0; i-- {
		lit, ok := ancestors[i].(*ast.FuncLit)
		if !ok {
			continue
		}
		if lit.Pos() <= v.Pos() && v.Pos() < lit.End() {
			return true
		}
		if !immediatelyInvoked(ancestors, i) {
			return false
		}
	}
	return true
}

// contextInScope returns the name of the most recently declared context.Context variable that
// belongs to the function containing the log call at pos, or "" if there is none. A context
// captured by a closure is not used, because the closure may run after the request that owned the
// context has finished; the exception is a closure that runs before its enclosing function
// returns, such as a deferred func literal. A context built from context.Background is never used.
func contextInScope(pass *analysis.Pass, facts *facts, ancestors []ast.Node, pos token.Pos) string {
	scope := pass.Pkg.Scope().Innermost(pos)

	for i := len(ancestors) - 1; i >= 0; i-- {
		var funcType *ast.FuncType
		switch fn := ancestors[i].(type) {
		case *ast.FuncDecl:
			funcType = fn.Type
		case *ast.FuncLit:
			funcType = fn.Type
		default:
			continue
		}

		funcScope := pass.TypesInfo.Scopes[funcType]
		for ; scope != nil; scope = scope.Parent() {
			if name := latestContext(scope, facts, pos); name != "" {
				return name
			}
			if scope == funcScope {
				break
			}
		}

		if !invokedInPlace(pass, facts, ancestors, i) {
			return ""
		}
		scope = funcScope.Parent()
	}
	return ""
}

func latestContext(scope *types.Scope, facts *facts, before token.Pos) string {
	var latest *types.Var
	for _, name := range scope.Names() {
		v, ok := scope.Lookup(name).(*types.Var)
		if !ok || name == "_" || v.Pos() >= before || !isContext(v.Type()) || facts.background[v] {
			continue
		}
		if latest == nil || v.Pos() > latest.Pos() {
			latest = v
		}
	}
	if latest == nil {
		return ""
	}
	return latest.Name()
}

func isContext(t types.Type) bool {
	named, ok := t.(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context" && named.Obj().Name() == "Context"
}

// invokedInPlace reports whether the func literal at ancestors[funcIdx] runs before its enclosing
// function returns: either it is called where it is written, or it is stored in a local variable
// that is only ever called directly.
func invokedInPlace(pass *analysis.Pass, facts *facts, ancestors []ast.Node, funcIdx int) bool {
	if immediatelyInvoked(ancestors, funcIdx) {
		return true
	}
	lit, ok := ancestors[funcIdx].(*ast.FuncLit)
	if !ok || funcIdx == 0 {
		return false
	}

	var holder *ast.Ident
	switch parent := ancestors[funcIdx-1].(type) {
	case *ast.AssignStmt:
		if len(parent.Lhs) == 1 && len(parent.Rhs) == 1 && parent.Rhs[0] == lit {
			holder, _ = parent.Lhs[0].(*ast.Ident)
		}
	case *ast.ValueSpec:
		if len(parent.Names) == 1 && len(parent.Values) == 1 && parent.Values[0] == lit {
			holder = parent.Names[0]
		}
	}
	if holder == nil {
		return false
	}
	// Only a variable declared by this statement: one assigned here but declared elsewhere may
	// hold a different func literal by the time it is called.
	v, ok := pass.TypesInfo.Defs[holder].(*types.Var)
	return ok && !facts.escaping[v]
}

func immediatelyInvoked(ancestors []ast.Node, funcIdx int) bool {
	lit, ok := ancestors[funcIdx].(*ast.FuncLit)
	if !ok || funcIdx == 0 {
		return false
	}
	call, ok := ancestors[funcIdx-1].(*ast.CallExpr)
	if !ok || call.Fun != lit {
		return false
	}
	if funcIdx >= 2 {
		if _, spawned := ancestors[funcIdx-2].(*ast.GoStmt); spawned {
			return false
		}
	}
	return true
}
