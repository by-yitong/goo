package lsp

import (
	"go/token"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"path/filepath"
	"strings"
	"testing"
)

func TestImportEditsPreserveDotAndPublicSyntax(t *testing.T) {
	source := "package main\nimport . \"fmt\"\npub func 问好(){Println(\"hello\")}\n"
	name := filepath.Join(t.TempDir(), "main.goo")
	in := compiler.Input{Name: name, Source: source, PackagePath: "example.com/test"}
	e := compiler.New("example.com/test/internal/gooruntime", []compiler.Input{in})
	f, err := e.Parse(token.NewFileSet(), in)
	if err != nil {
		t.Fatal(err)
	}
	f.Lower()
	generated, err := f.Print()
	if err != nil {
		t.Fatal(err)
	}
	out := &compiler.Output{Name: name, Generated: generated, Map: f.Map(generated), File: f}
	s := New(nil)
	uri := URI(compiler.GeneratedName(name))
	s.Outputs[uri] = out
	start := strings.Index(generated, "import ")
	end := strings.Index(generated[start:], "\n") + start
	edit := map[string]any{"range": sourcemap.Range{Start: sourcemap.At(generated, start), End: sourcemap.At(generated, end)}, "newText": "import (fmt \"fmt\"; \"net/http\")"}
	mapped := s.rebuildImports([]any{edit}, uri).([]any)
	if len(mapped) != 1 {
		t.Fatal(mapped)
	}
	m := obj(mapped[0])
	if !strings.Contains(text(m["newText"]), ". \"fmt\"") || !strings.Contains(text(m["newText"]), "\"net/http\"") {
		t.Fatal(m)
	}
	r := decodeRange(m["range"])
	a, b := sourcemap.Offset(source, r.Start), sourcemap.Offset(source, r.End)
	changed := source[:a] + text(m["newText"]) + source[b:]
	if !strings.Contains(changed, "pub func 问好") {
		t.Fatal(changed)
	}
}
