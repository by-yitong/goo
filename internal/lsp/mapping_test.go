package lsp

import (
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSemanticTokensUTF16AndPublicPrefix(t *testing.T) {
	original := "pub func 问好() {}\n"
	generated := "func Goo_问好() {}\n"
	m := compiler.Align(original, generated)
	out := &compiler.Output{Generated: generated, Map: m}
	s := New(nil)
	start := sourcemap.At(generated, strings.Index(generated, "Goo_"))
	result := map[string]any{"data": []any{start.Line, start.Character, 6, 2, 0}}
	s.mapSemanticTokens(result, out)
	data := result["data"].([]int)
	if len(data) != 5 || data[0] != 0 || data[1] != 9 || data[2] != 2 {
		t.Fatalf("bad tokens: %#v", result)
	}
}

func TestWindowsDefinitionURIAliases(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows URI aliases")
	}
	source := "package demo\nfunc 中文(){}\n"
	generated := "// generated\npackage demo\nfunc 中文(){}\n"
	name := filepath.Join("D:\\项目", "main.goo")
	gen := URI(compiler.GeneratedName(name))
	s := New(nil)
	s.Outputs[gen] = &compiler.Output{Name: name, Generated: generated, Map: compiler.Align(source, generated)}
	alias := strings.Replace(gen, "/D:", "/d%3A", 1)
	pos := sourcemap.At(generated, strings.Index(generated, "中文"))
	location := map[string]any{"uri": alias, "range": sourcemap.Range{Start: pos, End: sourcemap.Position{Line: pos.Line, Character: pos.Character + 2}}}
	s.mapValue(location, "", false)
	if text(location["uri"]) != URI(name) {
		t.Fatal(location)
	}
	mapped := decodeRange(location["range"])
	if mapped.Start.Line != 1 || mapped.Start.Character != 5 {
		t.Fatal(mapped)
	}
	s.Open[URI(strings.ToLower(name))] = true
	s.Versions[URI(strings.ToLower(name))] = 7
	doc := map[string]any{"textDocument": map[string]any{"uri": alias, "version": 42}, "edits": []any{}}
	s.mapValue(doc, "", true)
	if integer(obj(doc["textDocument"])["version"]) != 7 {
		t.Fatal(doc)
	}
}
func TestBuiltinDefinitionDoesNotExposeGeneratedFile(t *testing.T) {
	s := New(nil)
	uri := URI(filepath.Join(t.TempDir(), "internal", "gooruntime", "goo_runtime_gen.go"))
	location := map[string]any{"uri": uri, "range": sourcemap.Range{Start: sourcemap.Position{Line: 12, Character: 5}, End: sourcemap.Position{Line: 12, Character: 9}}}
	s.mapValue(location, "", false)
	if text(location["uri"]) != builtinURI || decodeRange(location["range"]).Start.Line != 11 {
		t.Fatal(location)
	}
}
