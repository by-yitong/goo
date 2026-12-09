package lsp

import (
	"go/ast"
	"go/token"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	syntax "goo/internal/syntax"
)

// Symbol extents come from the original declarations. Generated wrappers may
// reorder tokens, so mapping only their endpoints cannot preserve full spans.
func (s *Server) mapDocumentSymbols(value any, out *compiler.Output) {
	if out == nil {
		return
	}
	source := out.File.Source
	fs := token.NewFileSet()
	file, ext, _ := syntax.Parse(fs, out.Name, []byte(source))
	if file == nil {
		return
	}
	tf := fs.File(file.Pos())
	spans := map[int]sourcemap.Range{}
	record := func(id *ast.Ident, start, end token.Pos) {
		if id == nil || !start.IsValid() || !end.IsValid() {
			return
		}
		spans[tf.Offset(id.Pos())] = sourcemap.Range{Start: sourcemap.At(source, tf.Offset(start)), End: sourcemap.At(source, tf.Offset(end))}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			start := n.Pos()
			if pub, ok := ext.Public[n]; ok {
				start = pub
			}
			record(n.Name, start, n.End())
		case *ast.TypeSpec:
			start := n.Pos()
			if pub, ok := ext.PublicTypes[n]; ok {
				start = pub
			}
			record(n.Name, start, n.End())
		case *ast.ValueSpec:
			start := n.Pos()
			if pub, ok := ext.PublicVars[n]; ok {
				start = pub
			}
			for _, id := range n.Names {
				record(id, start, n.End())
			}
		case *ast.Field:
			start := n.Pos()
			if pub, ok := ext.PublicFields[n]; ok {
				start = pub
			}
			for _, id := range n.Names {
				record(id, start, n.End())
			}
		}
		return true
	})
	var visit func(any)
	visit = func(value any) {
		switch v := value.(type) {
		case []any:
			for _, child := range v {
				visit(child)
			}
		case map[string]any:
			if _, ok := v["selectionRange"]; !ok {
				return
			} // SymbolInformation uses Location instead.
			selection := decodeRange(v["selectionRange"])
			full := decodeRange(v["range"])
			if span, ok := spans[sourcemap.Offset(source, selection.Start)]; ok {
				full = span
			}
			// Keep the protocol invariant even when parsing an incomplete declaration.
			if beforePosition(full.End, full.Start) {
				full.End = full.Start
			}
			if beforePosition(selection.Start, full.Start) {
				full.Start = selection.Start
			}
			if beforePosition(full.End, selection.End) {
				full.End = selection.End
			}
			v["range"] = full
			visit(v["children"])
		}
	}
	visit(value)
}
func beforePosition(a, b sourcemap.Position) bool {
	return a.Line < b.Line || a.Line == b.Line && a.Character < b.Character
}
