package lsp

import (
	"go/ast"
	"go/token"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	syntax "goo/internal/syntax"
	"testing"
)

func TestDocumentSymbolSourceExtents(t *testing.T) {
	source := "package demo\n\npub func 中文函数() { println(\"🦊\") }\n\ntype 工具 struct { 字段 string }\nfunc (t 工具) 执行() {}\nconst (常量 = 1; 另一个 = 2)\nvar 全局 int\n"
	fs := token.NewFileSet()
	file, ext, err := syntax.Parse(fs, "demo.goo", []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	tf := fs.File(file.Pos())
	type expected struct {
		name            string
		selection, full sourcemap.Range
	}
	cases := []expected{}
	add := func(id *ast.Ident, start, end token.Pos) {
		cases = append(cases, expected{id.Name, sourcemap.Range{Start: sourcemap.At(source, tf.Offset(id.Pos())), End: sourcemap.At(source, tf.Offset(id.End()))}, sourcemap.Range{Start: sourcemap.At(source, tf.Offset(start)), End: sourcemap.At(source, tf.Offset(end))}})
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			start := n.Pos()
			if p, ok := ext.Public[n]; ok {
				start = p
			}
			add(n.Name, start, n.End())
		case *ast.TypeSpec:
			add(n.Name, n.Pos(), n.End())
		case *ast.ValueSpec:
			for _, id := range n.Names {
				add(id, n.Pos(), n.End())
			}
		case *ast.Field:
			for _, id := range n.Names {
				add(id, n.Pos(), n.End())
			}
		}
		return true
	})
	out := &compiler.Output{Name: "demo.goo", File: &compiler.File{Input: compiler.Input{Source: source}}}
	server := New(nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			symbol := map[string]any{"name": tc.name, "range": sourcemap.Range{}, "selectionRange": tc.selection}
			parent := map[string]any{"name": "parent", "range": sourcemap.Range{}, "selectionRange": sourcemap.Range{}, "children": []any{symbol}}
			server.mapDocumentSymbols([]any{parent}, out)
			if got := decodeRange(symbol["range"]); got != tc.full {
				t.Fatalf("range %#v; want %#v", got, tc.full)
			}
			if got := decodeRange(symbol["selectionRange"]); got != tc.selection {
				t.Fatalf("selection moved: %#v", got)
			}
		})
	}
}

func TestSelectionRangeMapping(t *testing.T) {
	source := "pub func 中文() {}\n"
	generated := "// generated\nfunc Goo_中文() {}\n"
	m := compiler.Align(source, generated)
	s := New(nil)
	uri := URI("demo_goo_gen.go")
	s.Outputs[uri] = &compiler.Output{Map: m, Generated: generated}
	symbol := map[string]any{"selectionRange": sourcemap.Range{Start: sourcemap.Position{Line: 1, Character: 5}, End: sourcemap.Position{Line: 1, Character: 11}}}
	s.mapValue(symbol, uri, false)
	want := sourcemap.Range{Start: sourcemap.Position{Line: 0, Character: 9}, End: sourcemap.Position{Line: 0, Character: 11}}
	if got := decodeRange(symbol["selectionRange"]); got != want {
		t.Fatalf("selection %#v; want %#v", got, want)
	}
}
