package compiler

import (
	"go/ast"
	"go/token"
	"go/types"
	syntax "goo/internal/syntax"
)

type yieldTarget struct {
	Names []ast.Expr
	Label string
}

func (f *File) errorResults(x ast.Expr) (*types.Tuple, bool) {
	t := f.typeOf(x)
	tuple, ok := t.(*types.Tuple)
	if !ok {
		if t != nil {
			tuple = types.NewTuple(types.NewVar(token.NoPos, nil, "", t))
		} else {
			return nil, false
		}
	}
	if tuple.Len() == 0 {
		return tuple, false
	}
	last := tuple.At(tuple.Len() - 1).Type()
	return tuple, types.Identical(last, types.Universe.Lookup("error").Type())
}
func (f *File) bindResult(x ast.Expr, pos token.Pos) ([]ast.Stmt, []ast.Expr, ast.Expr, bool) {
	tuple, ok := f.errorResults(x)
	if !ok {
		if f.Engine.Round > 0 {
			f.err(pos, "error handling requires a call whose final result is error")
		}
		return nil, nil, nil, false
	}
	names := make([]ast.Expr, tuple.Len())
	for i := range names {
		names[i] = ast.NewIdent(f.fresh(pos, "result"+string(rune('a'+i))))
	}
	assignment := &ast.AssignStmt{Lhs: names, Tok: token.DEFINE, Rhs: []ast.Expr{x}}
	return []ast.Stmt{assignment}, names[:len(names)-1], names[len(names)-1], true
}
func (f *File) lowerTry(tr *ast.ParenExpr, fn *ast.FuncType) ([]ast.Stmt, ast.Expr) {
	key := f.exprKey(tr)
	p, x := f.lowerExpr(tr.X, fn)
	f.Captures[f.exprKey(tr.X)] = x
	binding, values, errValue, ok := f.bindResult(tr.X, tr.Pos())
	if !ok {
		return p, x
	}
	binding[0].(*ast.AssignStmt).Rhs[0] = x
	p = append(p, binding...)
	if fn == nil || fn.Results == nil || len(fn.Results.List) == 0 {
		f.err(tr.Pos(), "? requires an enclosing function ending in error")
		return p, f.valueExpr(values, tr.X)
	}
	var fields []ast.Expr
	for _, field := range fn.Results.List {
		count := max(1, len(field.Names))
		for range count {
			fields = append(fields, field.Type)
		}
	}
	last := fields[len(fields)-1]
	valid := types.Identical(f.typeOf(last), types.Universe.Lookup("error").Type())
	if id, ok := last.(*ast.Ident); ok && id.Name == "error" {
		valid = true
	}
	if !valid {
		f.err(tr.Pos(), "? requires an enclosing function ending in error")
	}
	result := make([]ast.Expr, len(fields))
	for i, t := range fields {
		if i == len(fields)-1 {
			result[i] = errValue
		} else {
			result[i] = zero(t)
		}
	}
	p = append(p, &ast.IfStmt{Cond: &ast.BinaryExpr{X: errValue, Op: token.NEQ, Y: ast.NewIdent("nil")}, Body: &ast.BlockStmt{List: []ast.Stmt{&ast.ReturnStmt{Results: result}}}})
	y := f.valueExpr(values, tr.X)
	if len(values) > 0 {
		f.Captures[key] = y
	}
	return p, y
}
func zero(t ast.Expr) ast.Expr { return &ast.StarExpr{X: call(ast.NewIdent("new"), t)} }
func (f *File) valueExpr(values []ast.Expr, source ast.Expr) ast.Expr {
	if len(values) == 1 {
		return values[0]
	}
	tuple, _ := f.errorResults(source)
	var results *ast.FieldList
	if tuple != nil && len(values) > 0 {
		vars := make([]*types.Var, len(values))
		for i := range vars {
			vars[i] = tuple.At(i)
		}
		results = f.results(types.NewTuple(vars...))
	}
	return call(&ast.FuncLit{Type: &ast.FuncType{Params: &ast.FieldList{}, Results: results}, Body: &ast.BlockStmt{List: []ast.Stmt{&ast.ReturnStmt{Results: values}}}})
}
func (f *File) lowerCatch(tr *ast.ParenExpr, c syntax.Catch, fn *ast.FuncType) ([]ast.Stmt, ast.Expr) {
	p, x := f.lowerExpr(tr.X, fn)
	f.Captures[f.exprKey(tr.X)] = x
	binding, values, errValue, ok := f.bindResult(tr.X, tr.Pos())
	if !ok {
		f.lowerBlock(c.Body, fn)
		return p, x
	}
	binding[0].(*ast.AssignStmt).Rhs[0] = x
	p = append(p, binding...)
	label := f.fresh(c.Pos, "recovered")
	f.YieldTargets = append(f.YieldTargets, yieldTarget{values, label})
	if !terminates(c.Body.List, f.Ext.Yield) {
		f.err(c.Pos, "every catch path must yield results or terminate with return, panic, continue or break")
	}
	f.lowerBlock(c.Body, fn)
	f.YieldTargets = f.YieldTargets[:len(f.YieldTargets)-1]
	c.Body.List = append([]ast.Stmt{&ast.AssignStmt{Lhs: []ast.Expr{c.Name}, Tok: token.DEFINE, Rhs: []ast.Expr{errValue}}, &ast.AssignStmt{Lhs: []ast.Expr{ast.NewIdent("_")}, Tok: token.ASSIGN, Rhs: []ast.Expr{c.Name}}}, c.Body.List...)
	p = append(p, &ast.IfStmt{Cond: &ast.BinaryExpr{X: errValue, Op: token.NEQ, Y: ast.NewIdent("nil")}, Body: c.Body})
	// A label is needed only when a yield targets this block.
	if labelUsed(c.Body, label) {
		p = append(p, &ast.LabeledStmt{Label: ast.NewIdent(label), Stmt: &ast.EmptyStmt{Implicit: true}})
	}
	return p, f.valueExpr(values, tr.X)
}
func labelUsed(body *ast.BlockStmt, label string) bool {
	used := false
	ast.Inspect(body, func(n ast.Node) bool {
		if b, ok := n.(*ast.BranchStmt); ok && b.Label != nil && b.Label.Name == label {
			used = true
		}
		return true
	})
	return used
}
func (f *File) lowerYield(s *ast.ReturnStmt, fn *ast.FuncType) []ast.Stmt {
	if len(f.YieldTargets) == 0 {
		f.err(s.Pos(), "yield is only valid inside catch")
		return []ast.Stmt{s}
	}
	target := f.YieldTargets[len(f.YieldTargets)-1]
	var pre []ast.Stmt
	var values []ast.Expr
	for _, v := range s.Results {
		p, x := f.lowerExpr(v, fn)
		pre = append(pre, p...)
		values = append(values, x)
	}
	if len(values) != len(target.Names) {
		if len(values) != 1 {
			f.err(s.Pos(), "yield needs %d values", len(target.Names))
		}
	}
	if len(target.Names) > 0 {
		pre = append(pre, &ast.AssignStmt{Lhs: target.Names, Tok: token.ASSIGN, Rhs: values})
	} else if len(values) > 0 {
		f.err(s.Pos(), "yield must not return values for an error-only call")
	}
	return append(pre, &ast.BranchStmt{Tok: token.GOTO, Label: ast.NewIdent(target.Label)})
}
func terminates(stmts []ast.Stmt, yields map[*ast.ReturnStmt]bool) bool {
	if len(stmts) == 0 {
		return false
	}
	switch s := stmts[len(stmts)-1].(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return s.Tok != token.FALLTHROUGH
	case *ast.BlockStmt:
		return terminates(s.List, yields)
	case *ast.IfStmt:
		if s.Else == nil {
			return false
		}
		return terminates(s.Body.List, yields) && terminates([]ast.Stmt{s.Else}, yields)
	case *ast.ExprStmt:
		if c, ok := s.X.(*ast.CallExpr); ok {
			if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "panic" {
				return true
			}
		}
	case *ast.SwitchStmt:
		foundDefault := false
		for _, cl := range s.Body.List {
			c := cl.(*ast.CaseClause)
			if c.List == nil {
				foundDefault = true
			}
			if !terminates(c.Body, yields) {
				return false
			}
			for _, stmt := range c.Body {
				if b, ok := stmt.(*ast.BranchStmt); ok && b.Tok == token.BREAK {
					return false
				}
			}
		}
		return foundDefault
	case *ast.ForStmt:
		if s.Cond != nil {
			return false
		}
		escaped := false
		ast.Inspect(s.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				return false
			case *ast.BranchStmt:
				if x.Tok == token.BREAK {
					escaped = true
				}
			}
			return true
		})
		return !escaped
	}
	return false
}
