// Native document symbols: computed straight from the .goo AST plus
// Ext.Public, instead of asking gopls and then fixing the ranges up
// (symbols.go mapDocumentSymbols). A range starts at the pub keyword
// when the declaration is public; struct/interface children are the
// fields and methods, methods nested under their receiver type.
package lsp

import (
	"go/ast"
	"go/token"
	"strings"

	"goo/internal/sourcemap"
	syntax "goo/internal/syntax"
)

func init() {
	registerNative("textDocument/documentSymbol", nativeDocumentSymbol)
}

func nativeDocumentSymbol(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	source := s.source(uri)
	if source == "" {
		return false, nil
	}
	fs := token.NewFileSet()
	file, ext, _ := syntax.Parse(fs, Path(uri), []byte(source))
	if file == nil || ext == nil {
		return false, nil
	}
	tf := fs.File(file.Pos())
	span := func(start, end token.Pos) sourcemap.Range {
		return sourcemap.Range{Start: sourcemap.At(source, tf.Offset(start)), End: sourcemap.At(source, tf.Offset(end))}
	}
	identRange := func(id *ast.Ident) sourcemap.Range { return span(id.Pos(), id.End()) }
	symbols := []any{}
	typesByName := map[string]map[string]any{}
	addChild := func(parent map[string]any, child map[string]any) {
		children, _ := parent["children"].([]any)
		parent["children"] = append(children, child)
	}
	// First pass: build every named type before attaching methods, so
	// a method declared before its receiver type still nests under it.
	// A single pass only knew the types seen so far and dropped earlier
	// methods to the top level.
	builtTypes := map[*ast.TypeSpec]map[string]any{}
	for _, decl := range file.Decls {
		d, ok := decl.(*ast.GenDecl)
		if !ok || d.Tok != token.TYPE {
			continue
		}
		for _, spec := range d.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			start := ts.Pos()
			if pub, ok := ext.PublicTypes[ts]; ok {
				start = pub
			}
			sym := map[string]any{"name": ts.Name.Name, "kind": typeKind(ts.Type), "range": span(start, ts.End()), "selectionRange": identRange(ts.Name)}
			switch t := ts.Type.(type) {
			case *ast.StructType:
				for _, field := range t.Fields.List {
					for _, child := range fieldSymbols(field, ext, span, source, tf) {
						addChild(sym, child)
					}
				}
			case *ast.InterfaceType:
				for _, field := range t.Methods.List {
					for _, child := range fieldSymbols(field, ext, span, source, tf) {
						addChild(sym, child)
					}
				}
			}
			builtTypes[ts] = sym
			if _, seen := typesByName[ts.Name.Name]; !seen {
				typesByName[ts.Name.Name] = sym
			}
		}
	}
	// Second pass: emit top-level symbols in declaration order,
	// nesting each method under its receiver type when one exists.
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			start := d.Pos()
			if pub, ok := ext.Public[d]; ok {
				start = pub
			}
			kind := 12 // Function
			if d.Recv != nil {
				kind = 6 // Method
			}
			sym := map[string]any{"name": d.Name.Name, "kind": kind, "range": span(start, d.End()), "selectionRange": identRange(d.Name)}
			if d.Recv == nil {
				symbols = append(symbols, sym)
			} else if parent, ok := typesByName[recvTypeName(d.Recv)]; ok {
				addChild(parent, sym)
			} else {
				symbols = append(symbols, sym)
			}
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					symbols = append(symbols, builtTypes[ts])
				}
			case token.VAR, token.CONST:
				kind := 13 // Variable
				if d.Tok == token.CONST {
					kind = 14 // Constant
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					start := vs.Pos()
					if pub, ok := ext.PublicVars[vs]; ok {
						start = pub
					}
					for _, id := range vs.Names {
						symbols = append(symbols, map[string]any{"name": id.Name, "kind": kind, "range": span(start, vs.End()), "selectionRange": identRange(id)})
					}
				}
			}
		}
	}
	if symbols == nil {
		symbols = []any{}
	}
	err := s.replyResult(m, symbols)
	return true, err
}

// typeKind mirrors what gopls reports for a named type: struct, interface,
// anything else a class.
func typeKind(t ast.Expr) int {
	switch t.(type) {
	case *ast.StructType:
		return 23 // Struct
	case *ast.InterfaceType:
		return 11 // Interface
	default:
		return 5 // Class
	}
}

// fieldSymbols makes one symbol per name of a struct field or interface
// method. An unnamed (embedded) field is named by its type expression.
func fieldSymbols(field *ast.Field, ext *syntax.Extensions, span func(token.Pos, token.Pos) sourcemap.Range, source string, tf *token.File) []map[string]any {
	start := field.Pos()
	if pub, ok := ext.PublicFields[field]; ok {
		start = pub
	}
	rng := span(start, field.End())
	if len(field.Names) == 0 {
		name := strings.TrimSpace(source[tf.Offset(field.Type.Pos()):tf.Offset(field.Type.End())])
		return []map[string]any{{"name": name, "kind": 8, "range": rng, "selectionRange": span(field.Type.Pos(), field.Type.End())}}
	}
	kind := 8 // Field
	if len(field.Names) > 0 {
		// Interface method lists carry FuncType fields; struct fields do
		// not. A named field with a FuncType is a method.
		if _, ok := field.Type.(*ast.FuncType); ok {
			kind = 6 // Method
		}
	}
	out := []map[string]any{}
	for _, id := range field.Names {
		out = append(out, map[string]any{"name": id.Name, "kind": kind, "range": rng, "selectionRange": span(id.Pos(), id.End())})
	}
	return out
}

func recvTypeName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	t := recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}
