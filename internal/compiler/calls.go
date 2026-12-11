package compiler

import (
	"fmt"
	"go/ast"
	"go/types"
	"strings"
)

func (f *File) function(c *ast.CallExpr) *Function {
	x := c.Fun
	switch v := x.(type) {
	case *ast.IndexExpr:
		x = v.X
	case *ast.IndexListExpr:
		x = v.X
	}
	name, pkg := "", f.PackagePath
	switch x := x.(type) {
	case *ast.Ident:
		name = strings.TrimPrefix(x.Name, "Goo_")
	case *ast.SelectorExpr:
		name = strings.TrimPrefix(x.Sel.Name, "Goo_")
		if id, ok := x.X.(*ast.Ident); ok {
			if path := f.ImportNames[id.Name]; path != "" {
				pkg = path
			} else if t := f.typeOf(x.X); t != nil {
				name = receiverType(t) + "." + name
			}
		}
		if obj := f.Engine.Objects[f.key(x.Sel.Pos())]; obj != nil {
			// Methods of universe types (err.Error()) have no package.
			if sig, ok := obj.Type().(*types.Signature); ok && sig.Recv() != nil && obj.Pkg() != nil {
				pkg = obj.Pkg().Path()
				name = receiverType(sig.Recv().Type()) + "." + strings.TrimPrefix(obj.Name(), "Goo_")
			}
		}
	}
	return f.Engine.Functions[pkg+"."+name]
}
func receiverType(t types.Type) string {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}
func (f *File) signature(c *ast.CallExpr) *Signature {
	var sig *types.Signature
	if t := f.typeOf(c.Fun); t != nil {
		sig, _ = t.Underlying().(*types.Signature)
	}
	if cached := f.Engine.Signatures[f.exprKey(c)]; cached != nil {
		return cached
	}
	if sig == nil {
		return nil
	}
	out := &Signature{Results: sig.Results(), Variadic: sig.Variadic(), TypeParams: sig.TypeParams()}
	for v := range sig.Params().Variables() {
		out.Params = append(out.Params, Param{Name: v.Name(), Type: v.Type()})
	}
	return out
}
func (f *File) lowerCall(c *ast.CallExpr, fn *ast.FuncType) ([]ast.Stmt, ast.Expr) {
	source := f.function(c)
	sig := f.signature(c)
	var params []Param
	if source != nil {
		for _, field := range source.Decl.Type.Params.List {
			for _, name := range field.Names {
				value, named := source.File.Ext.Named[field]
				params = append(params, Param{Name: name.Name, TypeExpr: field.Type, Default: value, Named: named, File: source.File})
			}
		}
	}
	if len(params) == 0 && sig != nil {
		params = append(params, sig.Params...)
	}
	if sig != nil {
		for i := range params {
			if i < len(sig.Params) {
				params[i].Type = sig.Params[i].Type
			}
		}
	}
	named := false
	for _, v := range c.Args {
		if _, ok := v.(*ast.KeyValueExpr); ok {
			named = true
		}
	}
	hasDefaults := false
	for _, v := range params {
		if v.Named {
			hasDefaults = true
		}
	}
	trailing := f.Ext.Trailing[c]
	if !named && !hasDefaults && trailing == nil {
		return nil, c
	}
	if len(params) == 0 {
		if f.Engine.Round > 0 {
			f.err(c.Pos(), "cannot resolve signature for extended call")
		}
		for i, v := range c.Args {
			if kv, ok := v.(*ast.KeyValueExpr); ok {
				c.Args[i] = kv.Value
			}
		}
		if trailing != nil {
			f.lowerBlock(trailing.Body, trailing.Type)
			c.Args = append(c.Args, trailing)
		}
		return nil, c
	}
	// Pair actual arguments with declaration slots, retaining written order.
	type actual struct {
		expr ast.Expr
		slot int
	}
	var actuals []actual
	used := map[int]bool{}
	position := 0
	seenNamed := false
	for _, v := range c.Args {
		slot := -1
		if kv, ok := v.(*ast.KeyValueExpr); ok {
			seenNamed = true
			id, ok := kv.Key.(*ast.Ident)
			if !ok {
				f.err(kv.Pos(), "named argument requires a parameter name")
				continue
			}
			for i, p := range params {
				if p.Name == id.Name && p.Named {
					slot = i
					break
				}
			}
			if slot < 0 {
				f.err(kv.Pos(), "unknown named parameter %s", id.Name)
				continue
			}
			v = kv.Value
		} else {
			if seenNamed {
				f.err(v.Pos(), "positional arguments must precede named arguments")
			}
			for position < len(params) && params[position].Named {
				position++
			}
			slot = position
			position++
			if slot >= len(params) {
				if sig != nil && sig.Variadic {
					slot = len(params) - 1
				} else {
					f.err(v.Pos(), "too many positional arguments")
					continue
				}
			}
			if params[slot].Named {
				f.err(v.Pos(), "parameter %s must be passed by name", params[slot].Name)
			}
		}
		if used[slot] && (sig == nil || !sig.Variadic || slot != len(params)-1) {
			f.err(v.Pos(), "parameter %s supplied more than once", params[slot].Name)
		}
		used[slot] = true
		actuals = append(actuals, actual{v, slot})
	}
	if trailing != nil {
		slot := -1
		for i, p := range params {
			if !p.Named {
				slot = i
			}
		}
		if slot < 0 || used[slot] {
			f.err(c.Pos(), "trailing block needs an unfilled final positional callback parameter")
		} else {
			if t := params[slot].Type; t != nil {
				if s, ok := t.Underlying().(*types.Signature); ok {
					f.inferLambda(trailing, s)
				}
			}
			f.lowerBlock(trailing.Body, trailing.Type)
			used[slot] = true
			actuals = append(actuals, actual{trailing, slot})
		}
	}
	ordered := make([]ast.Expr, len(params))
	for _, a := range actuals {
		ordered[a.slot] = a.expr
	}
	for i, p := range params {
		if ordered[i] != nil {
			continue
		}
		if !p.Named {
			if sig != nil && sig.Variadic && i == len(params)-1 {
				continue
			}
			f.err(c.Pos(), "missing positional parameter %s", p.Name)
		}
		if p.Default != nil {
			ordered[i] = f.defaultExpr(p)
		} else if p.Type != nil {
			ordered[i] = zero(f.typeExpr(p.Type))
		} else if p.TypeExpr != nil {
			ordered[i] = zero(p.TypeExpr)
		} else {
			ordered[i] = ast.NewIdent("nil")
		}
	}
	if sig == nil || sig.Results == nil {
		c.Args = ordered
		return nil, c
	}
	// Parameterized wrapper preserves evaluation order for ordinary, go and defer calls.
	callable := f.typeOf(c.Fun)
	if callable == nil {
		c.Args = ordered
		return nil, c
	}
	vars := make([]*types.Var, len(sig.Params))
	for i, p := range sig.Params {
		vars[i] = types.NewVar(0, nil, p.Name, p.Type)
	}
	callable = types.NewSignatureType(nil, nil, nil, types.NewTuple(vars...), sig.Results, sig.Variadic)
	fnName := f.fresh(c.Pos(), "callee")
	fields := []*ast.Field{{Names: []*ast.Ident{ast.NewIdent(fnName)}, Type: f.typeExpr(callable)}}
	outerArgs := []ast.Expr{c.Fun}
	innerArgs := append([]ast.Expr{}, ordered...)
	for i, a := range actuals {
		name := f.fresh(c.Pos(), fmt.Sprintf("arg%d", i))
		typ := params[a.slot].Type
		if typ == nil {
			c.Args = ordered
			return nil, c
		}
		fields = append(fields, &ast.Field{Names: []*ast.Ident{ast.NewIdent(name)}, Type: f.typeExpr(typ)})
		outerArgs = append(outerArgs, a.expr)
		innerArgs[a.slot] = ast.NewIdent(name)
	}
	inner := call(ast.NewIdent(fnName), innerArgs...)
	inner.Ellipsis = c.Ellipsis
	var body ast.Stmt = &ast.ExprStmt{X: inner}
	if sig.Results.Len() > 0 {
		body = &ast.ReturnStmt{Results: []ast.Expr{inner}}
	}
	result := call(&ast.FuncLit{Type: &ast.FuncType{Params: &ast.FieldList{List: fields}, Results: f.results(sig.Results)}, Body: &ast.BlockStmt{List: []ast.Stmt{body}}}, outerArgs...)
	f.Captures[f.exprKey(c)] = result
	return nil, result
}
func (f *File) defaultExpr(p Param) ast.Expr {
	if value := f.Engine.Defaults[p.File.exprKey(p.Default)]; value != "" {
		return expr(value)
	}
	// Constants keep their declaration package scope instead of binding at the caller.
	if p.File == nil || p.File.PackagePath == f.PackagePath {
		return p.Default
	}
	var clone func(ast.Expr) ast.Expr
	clone = func(x ast.Expr) ast.Expr {
		switch x := x.(type) {
		case *ast.Ident:
			if x.Name == "nil" || x.Name == "true" || x.Name == "false" {
				return x
			}
			for name, pkg := range f.ImportNames {
				if pkg == p.File.PackagePath {
					return sel(ast.NewIdent(name), x.Name)
				}
			}
		case *ast.BinaryExpr:
			return &ast.BinaryExpr{X: clone(x.X), Op: x.Op, Y: clone(x.Y)}
		case *ast.UnaryExpr:
			return &ast.UnaryExpr{Op: x.Op, X: clone(x.X)}
		case *ast.ParenExpr:
			return &ast.ParenExpr{X: clone(x.X)}
		}
		return x
	}
	return clone(p.Default)
}
