package lsp

import (
	"bytes"
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type completionContext struct {
	Query string
	Range sourcemap.Range
	Items []any
	// Next is the byte right after the caret, so function
	// completions know whether a call paren is already there.
	Next byte
	// Incomplete asks the client to re-query on each keystroke
	// instead of filtering client-side (struct tags, where typing
	// happens inside a string and quick suggestions are off).
	Incomplete bool
}

func identifierStart(src string, end int) int {
	for end > 0 {
		r, n := utf8.DecodeLastRuneInString(src[:end])
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		end -= n
	}
	return end
}
func (s *Server) completions(uri string, position sourcemap.Position) *completionContext {
	f := s.completionFile(uri)
	if f == nil {
		return nil
	}
	source := s.Documents[Path(uri)]
	if source == "" {
		source = f.Source
	}
	end := sourcemap.Offset(source, position)
	start := identifierStart(source, end)
	ctx := &completionContext{Query: source[start:end], Range: sourcemap.Range{Start: sourcemap.At(source, start), End: position}}
	if end < len(source) {
		ctx.Next = source[end]
	}
	if f.Info == nil || f.Package == nil {
		return ctx
	}
	pos := f.Token.Pos(min(start, f.Token.Size()))
	objects := map[string]types.Object{}
	member := false
	if start > 0 && source[start-1] == '.' {
		member = true
		dot := start - 1
		recvStart := identifierStart(source, dot)
		recv := source[recvStart:dot]
		// Package selectors and value selectors both use the checked lexical scope.
		scope := f.Package.Scope().Innermost(pos)
		for _, sc := range f.Info.Scopes {
			if inner := sc.Innermost(pos); inner != nil && (scope == nil || inner.Pos() >= scope.Pos() && inner.End() <= scope.End()) {
				scope = inner
			}
		}
		if scope != nil {
			_, obj := scope.LookupParent(recv, pos)
			if pkg, ok := obj.(*types.PkgName); ok {
				for _, name := range pkg.Imported().Scope().Names() {
					o := pkg.Imported().Scope().Lookup(name)
					if o.Exported() {
						objects[name] = o
					}
				}
			} else if obj != nil {
				collectMembers(objects, obj.Type(), f.Package)
			}
		}
		// Expressions such as factory().member, indexing, and chained selectors.
		for x, tv := range f.Info.Types {
			if x.End() == f.Token.Pos(dot) && tv.Type != nil {
				collectMembers(objects, tv.Type, f.Package)
			}
		}
	} else {
		var scope *types.Scope
		for _, sc := range f.Info.Scopes {
			if inner := sc.Innermost(pos); inner != nil && (scope == nil || inner.Pos() >= scope.Pos() && inner.End() <= scope.End()) {
				scope = inner
			}
		}
		if scope == nil {
			scope = f.Package.Scope()
		}
		for sc := scope; sc != nil; sc = sc.Parent() {
			for _, name := range sc.Names() {
				if _, seen := objects[name]; seen {
					continue
				}
				_, o := scope.LookupParent(name, pos)
				if o != nil {
					objects[name] = o
				}
			}
		}
	}
	for name, o := range objects {
		original := sourceName(f, o, name)
		if !strings.HasPrefix(original, ctx.Query) && !(hasChinese(original) && MatchPinyin(original, ctx.Query)) && !strings.HasPrefix(name, ctx.Query) {
			continue
		}
		detail := types.ObjectString(o, func(p *types.Package) string { return p.Name() })
		detail = strings.ReplaceAll(detail, name, original)
		if fn := objectSource(f, o, original); fn != nil {
			detail = sourceSignature(fn)
		}
		kind := 6
		if _, ok := o.(*types.Func); ok {
			kind = 3
			if member {
				kind = 2
			}
		}
		ctx.Items = append(ctx.Items, completionItem(original, insertionName(uri, name, original), detail, kind, ctx))
	}
	if !member {
		// Named arguments are lexical labels, so they need their own candidate list.
		for _, x := range f.Original {
			c, ok := x.(*ast.CallExpr)
			if !ok || c.Pos() > pos || c.End() < pos {
				continue
			}
			fun := callSource(f, c)
			if fun == nil {
				continue
			}
			for _, field := range fun.Decl.Type.Params.List {
				if _, named := fun.File.Ext.Named[field]; !named {
					continue
				}
				for _, n := range field.Names {
					if hasChinese(n.Name) && MatchPinyin(n.Name, ctx.Query) {
						ctx.Items = append(ctx.Items, completionItem(n.Name, n.Name+": ", "命名参数", 5, ctx))
					}
				}
			}
		}
		// Struct literal fields: `Result{名` completes the field names.
		// Fields are not in any lexical scope, so they need their own
		// candidate list, just like named arguments. Take the innermost
		// literal enclosing the cursor, so nested literals complete the
		// inner struct's fields.
		var lit *ast.CompositeLit
		for _, x := range f.Original {
			c, ok := x.(*ast.CompositeLit)
			if !ok || c.Lbrace == token.NoPos || pos <= c.Lbrace || pos >= c.End() {
				continue
			}
			if lit == nil || (c.Pos() >= lit.Pos() && c.End() <= lit.End()) {
				lit = c
			}
		}
		if lit != nil {
			if st := compositeLitStruct(f, lit, pos); st != nil {
				used := map[string]bool{}
				inValue := false
				for _, elt := range lit.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if id, ok := kv.Key.(*ast.Ident); ok {
						used[id.Name] = true
					}
					if pos >= kv.Value.Pos() && pos <= kv.Value.End() {
						inValue = true
					}
				}
				// Inside a key's value the cursor wants a value, not a field.
				if !inValue {
					for i := 0; i < st.NumFields(); i++ {
						field := st.Field(i)
						if !field.Exported() && field.Pkg() != f.Package {
							continue
						}
						original := field.Name()
						if field.Pkg() != nil {
							if m := f.Engine.PublicFields[field.Pkg().Path()]; m != nil {
								if o, ok := m[field.Name()]; ok {
									original = o
								}
							}
						}
						if used[original] {
							continue
						}
						if !strings.HasPrefix(original, ctx.Query) && !(hasChinese(original) && MatchPinyin(original, ctx.Query)) {
							continue
						}
						detail := types.TypeString(field.Type(), func(p *types.Package) string { return p.Name() })
						ctx.Items = append(ctx.Items, completionItem(original, original+": ", detail, 5, ctx))
					}
				}
			}
		}
	}
	sort.SliceStable(ctx.Items, func(i, j int) bool { return text(obj(ctx.Items[i])["sortText"]) < text(obj(ctx.Items[j])["sortText"]) })
	return ctx
}

// compositeLitStruct resolves the struct type of a composite literal.
// TypeOf on the literal itself is the primary path: it still records a
// type when an element key is invalid. When that misses, resolve the
// literal's type expression instead (bare name, package selector, or an
// anonymous struct type).
func compositeLitStruct(f *compiler.File, lit *ast.CompositeLit, pos token.Pos) *types.Struct {
	underlying := func(t types.Type) *types.Struct {
		if t == nil {
			return nil
		}
		if p, ok := types.Unalias(t).(*types.Pointer); ok {
			t = p.Elem()
		}
		if st, ok := types.Unalias(t).Underlying().(*types.Struct); ok {
			return st
		}
		return nil
	}
	if f.Info != nil {
		if st := underlying(f.Info.TypeOf(lit)); st != nil {
			return st
		}
		if lit.Type != nil {
			if st := underlying(f.Info.TypeOf(lit.Type)); st != nil {
				return st
			}
			switch typ := lit.Type.(type) {
			case *ast.Ident:
				if obj := f.Info.ObjectOf(typ); obj != nil {
					if tn, ok := obj.(*types.TypeName); ok {
						if st := underlying(tn.Type()); st != nil {
							return st
						}
					}
				}
			case *ast.SelectorExpr:
				if id, ok := typ.X.(*ast.Ident); ok {
					if obj := f.Info.ObjectOf(id); obj != nil {
						if pn, ok := obj.(*types.PkgName); ok {
							if o := pn.Imported().Scope().Lookup(typ.Sel.Name); o != nil {
								if tn, ok := o.(*types.TypeName); ok {
									if st := underlying(tn.Type()); st != nil {
										return st
									}
								}
							}
						}
					}
				}
			}
		}
	}
	// Last resort: look the bare type name up in the lexical scope.
	if id, ok := lit.Type.(*ast.Ident); ok && f.Package != nil {
		if scope := f.Package.Scope().Innermost(pos); scope != nil {
			if _, obj := scope.LookupParent(id.Name, pos); obj != nil {
				if tn, ok := obj.(*types.TypeName); ok {
					return underlying(tn.Type())
				}
			}
		}
	}
	return nil
}
func collectMembers(dst map[string]types.Object, t types.Type, pkg *types.Package) {
	for _, typ := range []types.Type{t, types.NewPointer(t)} {
		ms := types.NewMethodSet(typ)
		for i := 0; i < ms.Len(); i++ {
			o := ms.At(i).Obj()
			if o.Exported() || o.Pkg() == pkg {
				dst[o.Name()] = o
			}
		}
	}
	base := t
	if p, ok := base.(*types.Pointer); ok {
		base = p.Elem()
	}
	if st, ok := base.Underlying().(*types.Struct); ok {
		for i := 0; i < st.NumFields(); i++ {
			o := st.Field(i)
			if o.Exported() || o.Pkg() == pkg {
				dst[o.Name()] = o
			}
		}
	}
}
func sourceName(f *compiler.File, o types.Object, name string) string {
	if o.Pkg() == nil {
		return name
	}
	// A field of a public struct type was renamed to its generated name;
	// map it back so completions show the source name.
	if v, ok := o.(*types.Var); ok && v.IsField() {
		if original, ok := f.Engine.PublicFields[o.Pkg().Path()][name]; ok {
			return original
		}
	}
	for original, generated := range f.Engine.Public[o.Pkg().Path()] {
		if generated == name {
			return original
		}
	}
	if fn, ok := o.(*types.Func); ok {
		if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
			for _, fun := range f.Engine.Functions {
				if fun.File.PackagePath == o.Pkg().Path() && compiler.ExportName(fun.Decl.Name.Name) == name {
					return fun.Decl.Name.Name
				}
			}
		}
	}
	return name
}
func callSource(f *compiler.File, c *ast.CallExpr) *compiler.Function {
	name := ""
	pkg := f.PackagePath
	var recv ast.Expr
	switch x := c.Fun.(type) {
	case *ast.Ident:
		name = x.Name
	case *ast.SelectorExpr:
		name = x.Sel.Name
		recv = x.X
		if id, ok := x.X.(*ast.Ident); ok {
			if p := f.ImportNames[id.Name]; p != "" {
				pkg = p
			}
		}
	}
	name = strings.TrimPrefix(name, "Goo_")
	if recv != nil {
		// Method calls are keyed by receiver type in the engine table, so
		// resolve the receiver's checked type instead of guessing the
		// package from the selector.
		if f.Engine.Functions[pkg+"."+name] == nil && f.Info != nil {
			if t := f.Info.TypeOf(recv); t != nil {
				if p, ok := t.(*types.Pointer); ok {
					t = p.Elem()
				}
				if n, ok := types.Unalias(t).(*types.Named); ok {
					if obj := n.Obj(); obj != nil && obj.Pkg() != nil {
						if fn := f.Engine.Functions[obj.Pkg().Path()+"."+obj.Name()+"."+name]; fn != nil {
							return fn
						}
					}
				}
			}
		}
	}
	return f.Engine.Functions[pkg+"."+name]
}
func completionItem(name, insert, detail string, kind int, ctx *completionContext) any {
	priority := "1"
	if strings.HasPrefix(name, ctx.Query) {
		priority = "0"
	}
	item := map[string]any{"label": name, "kind": kind, "detail": detail, "filterText": ctx.Query + " " + name, "sortText": priority + name, "textEdit": map[string]any{"range": ctx.Range, "newText": insert}, "insertTextFormat": 1}
	// Function and method completions bring their call parentheses,
	// caret inside, unless one is already typed after the caret.
	if (kind == 2 || kind == 3) && ctx.Next != '(' {
		item["textEdit"] = map[string]any{"range": ctx.Range, "newText": insert + "($0)"}
		item["insertTextFormat"] = 2
		item["command"] = map[string]any{"title": "triggerParameterHints", "command": "editor.action.triggerParameterHints"}
	}
	return item
}
func mergeCompletion(result any, ctx *completionContext) any {
	if ctx == nil || len(ctx.Items) == 0 {
		return result
	}
	var list []any
	container, ok := result.(map[string]any)
	if ok {
		list, _ = container["items"].([]any)
	} else {
		list, _ = result.([]any)
	}
	// Pinyin matches need the source replacement range: keep the local
	// item when it carries the query's replacement range.
	pinyin := map[string]any{}
	for _, item := range ctx.Items {
		label := text(obj(item)["label"])
		if hasChinese(label) && !strings.HasPrefix(label, ctx.Query) && MatchPinyin(label, ctx.Query) {
			pinyin[label] = item
		}
	}
	seen := map[string]bool{}
	merged := []any{}
	for _, item := range append(list, ctx.Items...) {
		label := text(obj(item)["label"])
		if !seen[label] {
			if local := pinyin[label]; local != nil {
				item = local
			}
			merged = append(merged, item)
			seen[label] = true
		}
	}
	if ok {
		container["items"] = merged
		return container
	}
	return map[string]any{"isIncomplete": false, "items": merged}
}

func objectSource(f *compiler.File, o types.Object, name string) *compiler.Function {
	if o == nil || o.Pkg() == nil {
		return nil
	}
	key := o.Pkg().Path() + "."
	if fn, ok := o.(*types.Func); ok {
		if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
			t := sig.Recv().Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			if n, ok := types.Unalias(t).(*types.Named); ok {
				key += n.Obj().Name() + "."
			}
		}
	}
	return f.Engine.Functions[key+name]
}
func sourceSignature(fn *compiler.Function) string {
	render := func(x any) string { var b bytes.Buffer; printer.Fprint(&b, token.NewFileSet(), x); return b.String() }
	ordinary, named := []string{}, []string{}
	for _, field := range fn.Decl.Type.Params.List {
		names := []string{}
		for _, n := range field.Names {
			names = append(names, n.Name)
		}
		part := strings.TrimSpace(strings.Join(names, ", ") + " " + render(field.Type))
		value, optional := fn.File.Ext.Named[field]
		if optional {
			if value != nil {
				part += " = " + render(value)
			}
			named = append(named, part)
		} else {
			ordinary = append(ordinary, part)
		}
	}
	if len(named) > 0 {
		ordinary = append(ordinary, "{"+strings.Join(named, ", ")+"}")
	}
	result := "func " + fn.Decl.Name.Name + "(" + strings.Join(ordinary, ", ") + ")"
	if fn.Decl.Type.Results != nil {
		parts := []string{}
		for _, field := range fn.Decl.Type.Results.List {
			names := []string{}
			for _, n := range field.Names {
				names = append(names, n.Name)
			}
			parts = append(parts, strings.TrimSpace(strings.Join(names, ", ")+" "+render(field.Type)))
		}
		if len(parts) == 1 && len(fn.Decl.Type.Results.List[0].Names) == 0 {
			result += " " + parts[0]
		} else {
			result += " (" + strings.Join(parts, ", ") + ")"
		}
	}
	return result
}

func (s *Server) completionFile(uri string) *compiler.File {
	if out := s.output(uri); out != nil {
		return out.File
	}
	name := Path(uri)
	for _, out := range s.Outputs {
		if file := out.File.Engine.CheckedFiles[name]; file != nil {
			return file
		}
	}
	for _, out := range s.Outputs {
		for n, file := range out.File.Engine.CheckedFiles {
			if samePath(n, name) {
				return file
			}
		}
		break
	}
	return nil
}
func insertionName(uri, generated, original string) string {
	if strings.HasSuffix(uri, ".go") {
		return generated
	}
	return original
}
