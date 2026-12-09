package compiler

import (
	"go/ast"
	"go/token"
	"go/types"
	"golang.org/x/tools/go/ast/astutil"
	"strconv"
	"strings"
)

func (f *File) Lower() {
	f.lowerStructLiteralKeys()
	f.lowerNames()
	for _, d := range f.Declarations {
		if _, pub := f.Ext.Public[d]; pub {
			d.Name.Name = ExportName(d.Name.Name)
		}
	}
	// lowerNames already renames a type declaration's name through the
	// object guard; do it explicitly too so the declaration is renamed even
	// if the walk is skipped for it. ExportName is idempotent (Goo_ starts
	// with an uppercase G), so a second rename is a no-op.
	for _, decl := range f.AST.Decls {
		g, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range g.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				if _, pub := f.Ext.PublicTypes[spec]; pub {
					spec.Name.Name = ExportName(spec.Name.Name)
				}
			case *ast.ValueSpec:
				if _, pub := f.Ext.PublicVars[spec]; pub {
					for _, name := range spec.Names {
						name.Name = ExportName(name.Name)
					}
				}
			}
		}
	}
	// A field is exported only when it is marked pub in the struct. An
	// unmarked field keeps its Chinese name and stays private, even in a
	// public type.
	for field := range f.Ext.PublicFields {
		for _, name := range field.Names {
			name.Name = ExportName(name.Name)
		}
	}
	for field := range f.Ext.Named {
		if field.Type == nil {
			field.Type = ast.NewIdent("any")
		}
	}
	// Normalize JSON values and lambdas before call lowering.
	for _, fn := range f.Ext.Lambdas {
		f.inferLambda(fn, nil)
	}
	f.AST = f.apply(nil, func(c *astutil.Cursor) bool {
		switch x := c.Node().(type) {
		case *ast.CompositeLit:
			array, marked := f.Ext.JSON[x]
			if !marked && x.Type != nil {
				return true
			}

			if !marked {
				return true
			}
			f.addImport(f.runtimeAlias(), f.Engine.RuntimePath)
			if array {
				for i, v := range x.Elts {
					x.Elts[i] = call(f.rt("Value"), v)
				}
				x.Type = &ast.ArrayType{Elt: f.rt("Json")}
				replacement := call(f.rt("Array"), x)
				f.Captures[f.exprKey(x)] = replacement
				c.Replace(replacement)
			} else {
				for _, v := range x.Elts {
					if kv, ok := v.(*ast.KeyValueExpr); ok {
						kv.Value = call(f.rt("Value"), kv.Value)
					} else {
						f.err(v.Pos(), "JSON object entries require string keys")
					}
				}
				x.Type = &ast.MapType{Key: ast.NewIdent("string"), Value: f.rt("Json")}
				replacement := call(f.rt("Object"), x)
				f.Captures[f.exprKey(x)] = replacement
				c.Replace(replacement)
			}
		case *ast.Ident:
			if x.Obj != nil {
				return true
			}
			if !x.NamePos.IsValid() {
				return true
			}
			if s, ok := c.Parent().(*ast.SelectorExpr); ok && s.Sel == x {
				return true
			}
			if x.Name == "Json" && f.Engine.Objects[f.key(x.Pos())] == nil {
				f.addImport(f.runtimeAlias(), f.Engine.RuntimePath)
				c.Replace(f.rt("Json"))
			}
			if x.Name == "null" && f.Engine.Objects[f.key(x.Pos())] == nil {
				f.addImport(f.runtimeAlias(), f.Engine.RuntimePath)
				c.Replace(call(f.rt("Null")))
			}
		case *ast.IndexExpr:
			if isJSON(f.typeOf(x.X)) {
				replacement := call(sel(x.X, "Get"), x.Index)
				f.SyntheticTypes[replacement] = f.typeOf(x.X)
				f.Captures[f.exprKey(x)] = replacement
				c.Replace(replacement)
			}
		}
		return true
	})
	for _, d := range f.Declarations {
		if d.Body != nil {
			f.lowerBlock(d.Body, d.Type)
		}
	}
	defer func() {
		for _, im := range f.PendingImports {
			f.AST.Decls = append([]ast.Decl{&ast.GenDecl{Tok: token.IMPORT, Specs: []ast.Spec{im}}}, f.AST.Decls...)
		}
		f.PendingImports = nil
	}()
	// Package initializers may contain Catch and ordinary extended calls.
	for _, decl := range f.AST.Decls {
		if g, ok := decl.(*ast.GenDecl); ok && g.Tok != token.IMPORT {
			for _, spec := range g.Specs {
				if v, ok := spec.(*ast.ValueSpec); ok {
					for i, x := range v.Values {
						pre, y := f.lowerExpr(x, nil)
						if len(pre) > 0 {
							f.err(x.Pos(), "? requires a function body")
						}
						v.Values[i] = y
					}
				}
			}
		}
	}
}
func isJSON(t types.Type) bool {
	if t == nil {
		return false
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Name() == "Json" && n.Obj().Pkg() != nil && strings.HasSuffix(n.Obj().Pkg().Path(), "/gooruntime")
}

// originalTypeName maps a generated type name back to its source name. A
// type that is not public keeps its source name, so it maps to itself.
func (f *File) originalTypeName(pkg, genName string) string {
	for orig, gen := range f.Engine.Public[pkg] {
		if gen == genName {
			return orig
		}
	}
	return genName
}

// isPublicFieldOn reports whether the field is marked pub on this type, or
// on an embedded type that promotes the field into it. A promoted field
// belongs to the embedded type, so its public status comes from there.
func (f *File) isPublicFieldOn(n *types.Named, fieldName string, seen map[*types.Named]bool) bool {
	if n == nil || n.Obj() == nil || n.Obj().Pkg() == nil || seen[n] {
		return false
	}
	seen[n] = true
	pkg := n.Obj().Pkg().Path()
	origType := f.originalTypeName(pkg, n.Obj().Name())
	if f.Engine.PublicTypeFields[pkg][origType][fieldName] {
		return true
	}
	st, ok := n.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := 0; i < st.NumFields(); i++ {
		field := st.Field(i)
		if !field.Embedded() {
			continue
		}
		et := field.Type()
		if p, ok := et.(*types.Pointer); ok {
			et = p.Elem()
		}
		if en, ok := types.Unalias(et).(*types.Named); ok {
			if f.isPublicFieldOn(en, fieldName, seen) {
				return true
			}
		}
	}
	return false
}
// lowerStructLiteralKeys renames the field keys of composite literals whose
// (type, field) is marked pub. It runs before lowerNames, while the type
// name is still the original, so the public status can be read off the
// PublicTypeFields map directly. Map and slice literals are skipped: their
// type is a MapType or ArrayType, never a named type.
func (f *File) lowerStructLiteralKeys() {
	dots := []string{}
	for _, im := range f.AST.Imports {
		if im.Name != nil && im.Name.Name == "." {
			if p, err := strconv.Unquote(im.Path.Value); err == nil {
				dots = append(dots, p)
			}
		}
	}
	isPublicField := func(pkgPath, typeName, fieldName string) bool {
		if pkgPath == "" {
			if f.Engine.PublicTypeFields[f.PackagePath][typeName][fieldName] {
				return true
			}
			for _, dot := range dots {
				if f.Engine.PublicTypeFields[dot][typeName][fieldName] {
					return true
				}
			}
			return false
		}
		return f.Engine.PublicTypeFields[pkgPath][typeName][fieldName]
	}
	// publicTypeName returns the generated name of a public type, or "".
	// It is used for an embedded field's key, which is the embedded
	// type's name.
	publicTypeName := func(pkgPath, typeName string) string {
		if pkgPath != "" {
			return f.Engine.Public[pkgPath][typeName]
		}
		if gen := f.Public[typeName]; gen != "" {
			return gen
		}
		for _, dot := range dots {
			if gen := f.Engine.Public[dot][typeName]; gen != "" {
				return gen
			}
		}
		return ""
	}
	ast.Inspect(f.AST, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || lit.Type == nil {
			return true
		}
		typ := lit.Type
		var pkgPath, typeName string
		for {
			switch t := typ.(type) {
			case *ast.Ident:
				typeName = t.Name
			case *ast.SelectorExpr:
				if id, ok := t.X.(*ast.Ident); ok {
					pkgPath = f.ImportNames[id.Name]
				}
				typeName = t.Sel.Name
			case *ast.IndexExpr:
				typ = t.X
				continue
			case *ast.IndexListExpr:
				typ = t.X
				continue
			}
			break
		}
		if typeName == "" {
			return true
		}
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok {
					if isPublicField(pkgPath, typeName, id.Name) {
						id.Name = ExportName(id.Name)
					} else if gen := publicTypeName(pkgPath, id.Name); gen != "" {
						// An embedded field's key is the embedded type's
						// name. A named field and an embedded type cannot
						// share a name in one struct, so reaching here
						// means the key is the embedded type.
						id.Name = gen
					}
				}
			}
		}
		return true
	})
}

func (f *File) lowerNames() {
	// Resolve ordinary Go lexical bindings before applying public-name translation.
	// Original declaration objects from the previous round also identify method values.
	imports := map[string]string{}
	dots := []string{}
	for _, im := range f.AST.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		name := ""
		for n, path := range f.ImportNames {
			if path == p {
				name = n
				break
			}
		}
		if im.Name != nil && im.Name.Name == "." {
			dots = append(dots, p)
			im.Name = ast.NewIdent(name)
		}
		imports[name] = p
	}
	f.AST = f.apply(func(c *astutil.Cursor) bool {
		id, ok := c.Node().(*ast.Ident)
		if !ok {
			return true
		}
		parent := c.Parent()
		if s, ok := parent.(*ast.SelectorExpr); ok && s.Sel == id {
			if recv, ok := s.X.(*ast.Ident); ok {
				if pkg := imports[recv.Name]; pkg != "" {
					if gen := f.Engine.Public[pkg][id.Name]; gen != "" {
						id.Name = gen
					}
					return true
				}
			}
			if typ := f.typeOf(s.X); typ != nil {
				base := typ
				if p, ok := base.(*types.Pointer); ok {
					base = p.Elem()
				}
				if n, ok := types.Unalias(base).(*types.Named); ok && n.Obj().Pkg() != nil {
					key := n.Obj().Pkg().Path() + "." + n.Obj().Name() + "." + id.Name
					if method := f.Engine.Functions[key]; method != nil {
						if _, public := method.File.Ext.Public[method.Decl]; public {
							id.Name = ExportName(id.Name)
							return true
						}
					}
					// Field marked pub on this (type, field). The field was
					// renamed in the declaration, so rename the access too.
					// A promoted field belongs to the embedded type that
					// declares it, so embedded types are walked for it.
					if f.isPublicFieldOn(n, id.Name, map[*types.Named]bool{}) {
						id.Name = ExportName(id.Name)
						return true
					}
				}
			}
			if obj := f.Engine.Objects[f.key(id.Pos())]; obj != nil && obj.Pkg() != nil {
				if gen := f.Engine.Public[obj.Pkg().Path()][id.Name]; gen != "" {
					id.Name = gen
				}
			}
			return true
		}
		switch parent.(type) {
		case *ast.ImportSpec:
			return true
		case *ast.KeyValueExpr:
			if kv := parent.(*ast.KeyValueExpr); kv.Key == id {
				return true
			}
		}
		if d, ok := parent.(*ast.FuncDecl); ok && d.Name == id {
			return true
		}
		if id.Obj != nil {
			// Only rename an identifier that actually resolves to the
			// public declaration. A local variable shadowing a public type
			// (or a type parameter with the same name) has a different
			// object kind or declaration node and is left alone. The same
			// applies to a local var shadowing a public variable: its
			// ValueSpec is not the public one, so it is skipped. A
			// reference from another file has no object here at all and
			// falls through to the package-wide Public lookup below.
			switch id.Obj.Kind {
			case ast.Fun:
				if _, ok := id.Obj.Decl.(*ast.FuncDecl); !ok {
					return true
				}
			case ast.Typ:
				if _, ok := id.Obj.Decl.(*ast.TypeSpec); !ok {
					return true
				}
			case ast.Var, ast.Con:
				vs, ok := id.Obj.Decl.(*ast.ValueSpec)
				if !ok {
					return true
				}
				if _, pub := f.Ext.PublicVars[vs]; !pub {
					return true
				}
			default:
				return true
			}
		}
		if gen := f.Public[id.Name]; gen != "" {
			id.Name = gen
			return true
		}
		if len(dots) > 0 {
			var found types.Object
			var pkgPath string
			for _, dp := range dots {
				if pkg := f.Engine.Imported[dp]; pkg != nil {
					obj := pkg.Scope().Lookup(id.Name)
					if obj == nil {
						obj = pkg.Scope().Lookup(f.Engine.Public[dp][id.Name])
					}
					if obj != nil && obj.Exported() {
						if found != nil {
							f.err(id.Pos(), "ambiguous dot-imported name %s; use package qualification", id.Name)
							return true
						}
						found = obj
						pkgPath = dp
					}
				}
			}
			if found != nil {
				name := ""
				for n, p := range imports {
					if p == pkgPath {
						name = n
					}
				}
				c.Replace(&ast.SelectorExpr{X: ast.NewIdent(name), Sel: &ast.Ident{NamePos: id.NamePos, Name: found.Name()}})
			}
		}
		return true
	}, nil)
}
func (f *File) inferLambda(fn *ast.FuncLit, signature *types.Signature) {
	for _, field := range fn.Type.Params.List {
		if len(field.Names) == 0 {
			if id, ok := field.Type.(*ast.Ident); ok {
				field.Names = []*ast.Ident{id}
				field.Type = ast.NewIdent("error")
			}
		}
	}
	if signature != nil {
		params := signature.Params()
		i := 0
		for _, field := range fn.Type.Params.List {
			if i >= params.Len() {
				f.err(fn.Pos(), "callback has too many parameters")
				break
			}
			field.Type = f.typeExpr(params.At(i).Type())
			i += len(field.Names)
		}
		fn.Type.Results = f.results(signature.Results())
	}
}
func (f *File) results(tuple *types.Tuple) *ast.FieldList {
	if tuple == nil || tuple.Len() == 0 {
		return nil
	}
	out := &ast.FieldList{}
	for v := range tuple.Variables() {
		out.List = append(out.List, &ast.Field{Type: f.typeExpr(v.Type())})
	}
	return out
}
func (f *File) lowerBlock(block *ast.BlockStmt, fn *ast.FuncType) {
	var out []ast.Stmt
	for _, s := range block.List {
		out = append(out, f.lowerStmt(s, fn)...)
	}
	block.List = out
}
func (f *File) lowerStmt(s ast.Stmt, fn *ast.FuncType) []ast.Stmt {
	var pre []ast.Stmt
	lower := func(x ast.Expr) ast.Expr { p, y := f.lowerExpr(x, fn); pre = append(pre, p...); return y }
	switch s := s.(type) {
	case *ast.BlockStmt:
		f.lowerBlock(s, fn)
	case *ast.AssignStmt:
		p, values := f.lowerSequence(s.Rhs, fn)
		if len(p) > 0 {
			for i, x := range s.Lhs {
				s.Lhs[i] = f.freezeLHS(x, &pre)
			}
		}
		pre = append(pre, p...)
		s.Rhs = values
	case *ast.ExprStmt:
		s.X = lower(s.X)
	case *ast.ReturnStmt:
		if f.Ext.Yield[s] {
			return f.lowerYield(s, fn)
		}
		p, values := f.lowerSequence(s.Results, fn)
		pre = append(pre, p...)
		s.Results = values
	case *ast.DeclStmt:
		if g, ok := s.Decl.(*ast.GenDecl); ok {
			for _, sp := range g.Specs {
				if v, ok := sp.(*ast.ValueSpec); ok {
					for i, x := range v.Values {
						v.Values[i] = lower(x)
					}
				}
			}
		}
	case *ast.IfStmt:
		if s.Init != nil {
			items := f.lowerStmt(s.Init, fn)
			if len(items) == 1 {
				s.Init = items[0]
			} else {
				pre = append(pre, items...)
				s.Init = nil
			}
		}
		p, condition := f.lowerExpr(s.Cond, fn)
		s.Cond = condition
		if len(p) > 0 && s.Init != nil {
			pre = append(pre, s.Init)
			s.Init = nil
		}
		pre = append(pre, p...)
		f.lowerBlock(s.Body, fn)
		if s.Else != nil {
			items := f.lowerStmt(s.Else, fn)
			if len(items) == 1 {
				s.Else = items[0]
			} else {
				s.Else = &ast.BlockStmt{List: items}
			}
		}
	case *ast.ForStmt:
		if s.Init != nil {
			items := f.lowerStmt(s.Init, fn)
			if len(items) == 1 {
				s.Init = items[0]
			} else {
				pre = append(pre, items...)
				s.Init = nil
			}
		}
		if s.Cond != nil {
			p, x := f.lowerExpr(s.Cond, fn)
			s.Cond = x
			if len(p) > 0 {
				s.Cond = nil
				s.Body.List = append(append(p, &ast.IfStmt{Cond: &ast.UnaryExpr{Op: token.NOT, X: x}, Body: &ast.BlockStmt{List: []ast.Stmt{&ast.BranchStmt{Tok: token.BREAK}}}}), s.Body.List...)
			}
		}
		if s.Post != nil {
			items := f.lowerStmt(s.Post, fn)
			if len(items) == 1 {
				s.Post = items[0]
			} else {
				f.err(s.Post.Pos(), "? in for post clause is not valid")
			}
		}
		f.lowerBlock(s.Body, fn)
	case *ast.RangeStmt:
		s.X = lower(s.X)
		f.lowerBlock(s.Body, fn)
	case *ast.GoStmt:
		p, x := f.lowerExpr(s.Call, fn)
		pre = append(pre, p...)
		if c, ok := x.(*ast.CallExpr); ok {
			s.Call = c
		}
	case *ast.DeferStmt:
		p, x := f.lowerExpr(s.Call, fn)
		pre = append(pre, p...)
		if c, ok := x.(*ast.CallExpr); ok {
			s.Call = c
		}
	case *ast.SendStmt:
		s.Chan = lower(s.Chan)
		s.Value = lower(s.Value)
	case *ast.IncDecStmt:
		s.X = lower(s.X)
	case *ast.LabeledStmt:
		items := f.lowerStmt(s.Stmt, fn)
		if len(items) == 1 {
			s.Stmt = items[0]
		} else {
			s.Stmt = &ast.BlockStmt{List: items}
		}
	case *ast.SwitchStmt:
		if s.Init != nil {
			items := f.lowerStmt(s.Init, fn)
			if len(items) == 1 {
				s.Init = items[0]
			} else {
				pre = append(pre, items...)
				s.Init = nil
			}
		}
		s.Tag = lower(s.Tag)
		for _, cl := range s.Body.List {
			c := cl.(*ast.CaseClause)
			for i, x := range c.List {
				c.List[i] = lower(x)
			}
			b := &ast.BlockStmt{List: c.Body}
			f.lowerBlock(b, fn)
			c.Body = b.List
		}
	case *ast.TypeSwitchStmt:
		if s.Init != nil {
			v := f.lowerStmt(s.Init, fn)
			if len(v) == 1 {
				s.Init = v[0]
			} else {
				pre = append(pre, v...)
				s.Init = nil
			}
		}
		for _, cl := range s.Body.List {
			c := cl.(*ast.CaseClause)
			b := &ast.BlockStmt{List: c.Body}
			f.lowerBlock(b, fn)
			c.Body = b.List
		}
	case *ast.SelectStmt:
		for _, cl := range s.Body.List {
			c := cl.(*ast.CommClause)
			if c.Comm != nil {
				v := f.lowerStmt(c.Comm, fn)
				if len(v) == 1 {
					c.Comm = v[0]
				} else {
					pre = append(pre, v[:len(v)-1]...)
					c.Comm = v[len(v)-1]
				}
			}
			b := &ast.BlockStmt{List: c.Body}
			f.lowerBlock(b, fn)
			c.Body = b.List
		}
	}
	if len(pre) > 0 {
		switch s.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt:
			return []ast.Stmt{&ast.BlockStmt{List: append(pre, s)}}
		}
	}
	return append(pre, s)
}
func (f *File) lowerExpr(x ast.Expr, fn *ast.FuncType) ([]ast.Stmt, ast.Expr) {
	if x == nil {
		return nil, nil
	}
	if tr, ok := x.(*ast.ParenExpr); ok {
		if _, yes := f.Ext.Try[tr]; yes {
			return f.lowerTry(tr, fn)
		}
	}
	if tr, ok := x.(*ast.ParenExpr); ok {
		if c, yes := f.Ext.Catch[tr]; yes {
			return f.lowerCatch(tr, c, fn)
		}
	}
	var pre []ast.Stmt
	child := func(v ast.Expr) ast.Expr { p, y := f.lowerExpr(v, fn); pre = append(pre, p...); return y }
	switch x := x.(type) {
	case *ast.FuncLit:
		old := f.YieldTargets
		f.YieldTargets = nil
		f.lowerBlock(x.Body, x.Type)
		f.YieldTargets = old
	case *ast.CallExpr:
		values := []ast.Expr{x.Fun}
		for _, v := range x.Args {
			if kv, ok := v.(*ast.KeyValueExpr); ok {
				values = append(values, kv.Value)
			} else {
				values = append(values, v)
			}
		}
		p0, values := f.lowerSequence(values, fn)
		pre = append(pre, p0...)
		x.Fun = values[0]
		for i, v := range x.Args {
			if kv, ok := v.(*ast.KeyValueExpr); ok {
				kv.Value = values[i+1]
			} else {
				x.Args[i] = values[i+1]
			}
		}
		p, y := f.lowerCall(x, fn)
		pre = append(pre, p...)
		return pre, y
	case *ast.SelectorExpr:
		x.X = child(x.X)
	case *ast.IndexExpr:
		p, values := f.lowerSequence([]ast.Expr{x.X, x.Index}, fn)
		pre = append(pre, p...)
		x.X, x.Index = values[0], values[1]
	case *ast.IndexListExpr:
		x.X = child(x.X)
		for i, v := range x.Indices {
			x.Indices[i] = child(v)
		}
	case *ast.SliceExpr:
		p, values := f.lowerSequence([]ast.Expr{x.X, x.Low, x.High, x.Max}, fn)
		pre = append(pre, p...)
		x.X, x.Low, x.High, x.Max = values[0], values[1], values[2], values[3]
	case *ast.ParenExpr:
		x.X = child(x.X)
	case *ast.UnaryExpr:
		x.X = child(x.X)
	case *ast.StarExpr:
		x.X = child(x.X)
	case *ast.BinaryExpr:
		x.X = child(x.X)
		p, y := f.lowerExpr(x.Y, fn)
		x.Y = y
		if len(p) > 0 && (x.Op == token.LAND || x.Op == token.LOR) {
			temp := f.fresh(x.Pos(), "condition")
			pre = append(pre, assign(temp, x.X))
			cond := ast.Expr(ast.NewIdent(temp))
			if x.Op == token.LOR {
				cond = &ast.UnaryExpr{Op: token.NOT, X: cond}
			}
			p = append(p, &ast.AssignStmt{Lhs: []ast.Expr{ast.NewIdent(temp)}, Tok: token.ASSIGN, Rhs: []ast.Expr{y}})
			pre = append(pre, &ast.IfStmt{Cond: cond, Body: &ast.BlockStmt{List: p}})
			return pre, ast.NewIdent(temp)
		}
		if len(p) > 0 {
			x.X = f.freeze(x.X, &pre)
		}
		pre = append(pre, p...)
	case *ast.CompositeLit:
		values := []ast.Expr{}
		keys := false
		if t := f.typeOf(x); t != nil {
			_, keys = t.Underlying().(*types.Map)
		}
		for _, v := range x.Elts {
			if kv, ok := v.(*ast.KeyValueExpr); ok {
				if keys {
					values = append(values, kv.Key)
				}
				values = append(values, kv.Value)
			} else {
				values = append(values, v)
			}
		}
		p, values := f.lowerSequence(values, fn)
		pre = append(pre, p...)
		i := 0
		for j, v := range x.Elts {
			if kv, ok := v.(*ast.KeyValueExpr); ok {
				if keys {
					kv.Key = values[i]
					i++
				}
				kv.Value = values[i]
				i++
			} else {
				x.Elts[j] = values[i]
				i++
			}
		}
	case *ast.TypeAssertExpr:
		x.X = child(x.X)
	}
	return pre, x
}
func assign(name string, value ast.Expr) ast.Stmt {
	return &ast.AssignStmt{Lhs: []ast.Expr{ast.NewIdent(name)}, Tok: token.DEFINE, Rhs: []ast.Expr{value}}
}

// apply also visits detached syntax held by extension metadata.
func (f *File) apply(pre, post astutil.ApplyFunc) *ast.File {
	a := astutil.Apply(f.AST, pre, post).(*ast.File)
	for node, c := range f.Ext.Catch {
		c.Body = astutil.Apply(c.Body, pre, post).(*ast.BlockStmt)
		f.Ext.Catch[node] = c
	}
	for _, fn := range f.Ext.Trailing {
		fn.Body = astutil.Apply(fn.Body, pre, post).(*ast.BlockStmt)
	}
	return a
}

// Hoisting a later error check must first evaluate all preceding operands.
func (f *File) lowerSequence(values []ast.Expr, fn *ast.FuncType) ([]ast.Stmt, []ast.Expr) {
	var pre []ast.Stmt
	out := make([]ast.Expr, len(values))
	frozen := 0
	for i, v := range values {
		p, y := f.lowerExpr(v, fn)
		if len(p) > 0 {
			for j := frozen; j < i; j++ {
				out[j] = f.freeze(out[j], &pre)
			}
			frozen = i
		}
		pre = append(pre, p...)
		out[i] = y
	}
	return pre, out
}
func (f *File) freeze(x ast.Expr, pre *[]ast.Stmt) ast.Expr {
	if x == nil {
		return x
	}
	t := f.typeOf(x)
	if t == nil {
		return x
	}
	if b, ok := t.(*types.Basic); ok && b.Info()&types.IsUntyped != 0 {
		return x
	}
	if sig, ok := t.(*types.Signature); ok && sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
		return x
	}
	if id, ok := x.(*ast.Ident); ok {
		switch f.Engine.Objects[f.key(id.Pos())].(type) {
		case *types.TypeName, *types.Builtin, *types.PkgName:
			return x
		}
	}
	if _, ok := t.(*types.Tuple); ok {
		return x
	}
	name := f.fresh(x.Pos(), "eval")
	id := ast.NewIdent(name)
	f.SyntheticTypes[id] = t
	*pre = append(*pre, assign(name, x))
	return id
}

func (f *File) freezeLHS(x ast.Expr, pre *[]ast.Stmt) ast.Expr {
	switch x := x.(type) {
	case *ast.IndexExpr:
		if t := f.typeOf(x.X); t != nil {
			if _, array := t.Underlying().(*types.Array); array {
				name := f.fresh(x.X.Pos(), "address")
				*pre = append(*pre, assign(name, &ast.UnaryExpr{Op: token.AND, X: x.X}))
				x.X = &ast.StarExpr{X: ast.NewIdent(name)}
			} else {
				x.X = f.freeze(x.X, pre)
			}
		}
		x.Index = f.freeze(x.Index, pre)
	case *ast.SelectorExpr:
		if t := f.typeOf(x.X); t != nil {
			if _, structure := t.Underlying().(*types.Struct); structure {
				name := f.fresh(x.X.Pos(), "address")
				*pre = append(*pre, assign(name, &ast.UnaryExpr{Op: token.AND, X: x.X}))
				x.X = ast.NewIdent(name)
			} else {
				x.X = f.freeze(x.X, pre)
			}
		}
	case *ast.StarExpr:
		x.X = f.freeze(x.X, pre)
	case *ast.ParenExpr:
		x.X = f.freezeLHS(x.X, pre)
	}
	return x
}
