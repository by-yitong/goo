package lsp

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/scanner"
	"go/token"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"sort"
	"strconv"
	"strings"
)

func unsafeEdits(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			if unsafeEdits(child) {
				return true
			}
		}
	case map[string]any:
		if v["gooUnsafeEdit"] == true {
			return true
		}
		for _, child := range v {
			if unsafeEdits(child) {
				return true
			}
		}
	}
	return false
}

// Import edits can cover generated whitespace and runtime imports. Rebuild only
// the original source import declarations and preserve Goo's dot-import spelling.
func (s *Server) prepareImportEdits(value any, uri string) {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			s.prepareImportEdits(child, uri)
		}
	case map[string]any:
		if doc := obj(v["textDocument"]); text(doc["uri"]) != "" {
			uri = text(doc["uri"])
		}
		for key, child := range v {
			switch key {
			case "changes":
				for u, edits := range obj(child) {
					obj(child)[u] = s.rebuildImports(edits, u)
				}
			case "edits", "additionalTextEdits":
				v[key] = s.rebuildImports(child, uri)
			default:
				s.prepareImportEdits(child, uri)
			}
		}
	}
}
func (s *Server) rebuildImports(value any, uri string) any {
	edits, ok := value.([]any)
	if !ok {
		return value
	}
	out := s.generatedOutput(uri)
	if out == nil {
		return value
	}
	fs := token.NewFileSet()
	generated, err := parser.ParseFile(fs, "generated.go", out.Generated, parser.ImportsOnly)
	if err != nil {
		return value
	}
	tf := fs.File(generated.Pos())
	limit := len(out.Generated)
	full, _ := parser.ParseFile(fs, "full.go", out.Generated, 0)
	if full != nil {
		ff := fs.File(full.Pos())
		for _, decl := range full.Decls {
			if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
				continue
			}
			limit = ff.Offset(decl.Pos())
			break
		}
	}
	type change struct {
		a, b int
		text string
	}
	changes := []change{}
	other := []any{}
	for _, v := range edits {
		e := obj(v)
		r := decodeRange(e["range"])
		a, b := sourcemap.Offset(out.Generated, r.Start), sourcemap.Offset(out.Generated, r.End)
		if a >= tf.Offset(generated.Name.End()) && b <= limit {
			changes = append(changes, change{a, b, text(e["newText"])})
		} else {
			other = append(other, v)
		}
	}
	if len(changes) == 0 {
		return value
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].a > changes[j].a })
	updated := out.Generated
	for _, c := range changes {
		updated = updated[:c.a] + c.text + updated[c.b:]
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), "imports.go", updated, parser.ImportsOnly)
	if err != nil {
		return value
	}
	original := out.File
	dots := map[string]bool{}
	if a, _, _ := syntaxImports(original.Source); a != nil {
		for _, im := range a.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if im.Name != nil && im.Name.Name == "." {
				dots[p] = true
			}
		}
	}
	specs := []ast.Spec{}
	for _, im := range parsed.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		if p == original.Engine.RuntimePath {
			continue
		}
		copy := &ast.ImportSpec{Path: &ast.BasicLit{Kind: token.STRING, Value: im.Path.Value}}
		if im.Name != nil {
			copy.Name = ast.NewIdent(im.Name.Name)
		}
		if dots[p] {
			copy.Name = ast.NewIdent(".")
		}
		specs = append(specs, copy)
	}
	var b bytes.Buffer
	if len(specs) > 0 {
		decl := &ast.GenDecl{Tok: token.IMPORT, Specs: specs}
		if len(specs) > 1 {
			decl.Lparen = 1
		}
		format.Node(&b, token.NewFileSet(), decl)
	}
	a, extfs, _ := syntaxImports(original.Source)
	if a == nil {
		return value
	}
	ot := extfs.File(a.Pos())
	start, end := ot.Offset(a.Name.End()), ot.Offset(a.Name.End())
	found := false
	for _, d := range a.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
			if !found {
				start = ot.Offset(g.Pos())
				found = true
			}
			end = ot.Offset(g.End())
		}
	}
	replacement := b.String()
	if !found && replacement != "" {
		replacement = "\n\n" + replacement
	}
	// Already in source coordinates; mapValue must not transform this edit again.
	edit := map[string]any{"range": sourcemap.Range{Start: sourcemap.At(original.Source, start), End: sourcemap.At(original.Source, end)}, "newText": replacement, "gooSourceEdit": true}
	return append(other, edit)
}
func syntaxImports(source string) (*ast.File, *token.FileSet, error) {
	fs := token.NewFileSet()
	a, err := parser.ParseFile(fs, "source.goo", source, parser.ImportsOnly|parser.ParseComments)
	return a, fs, err
}
func lexical(text string) string {
	fs := token.NewFileSet()
	f := fs.AddFile("", -1, len(text))
	var scan scanner.Scanner
	scan.Init(f, []byte(text), func(token.Position, string) {}, scanner.ScanComments)
	var parts []string
	for {
		_, tok, lit := scan.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.SEMICOLON && lit == "\n" {
			continue
		}
		if lit == "" {
			lit = tok.String()
		}
		parts = append(parts, lit)
	}
	return strings.Join(parts, " ")
}
func sameSourceRange(out *compiler.Output, r sourcemap.Range) bool {
	a, b := sourcemap.Offset(out.Generated, r.Start), sourcemap.Offset(out.Generated, r.End)
	mapped := out.Map.OriginalRange(r)
	oa, ob := sourcemap.Offset(out.File.Source, mapped.Start), sourcemap.Offset(out.File.Source, mapped.End)
	if b <= a || ob <= oa {
		return false
	}
	return lexical(out.Generated[a:b]) == lexical(out.File.Source[oa:ob])
}
