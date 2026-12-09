package lsp

import (
	"bufio"
	"bytes"
	"goo/internal/compiler"
	"goo/internal/project"
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoweringDiagnosticRange(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/diag\n\ngo 1.27\n"), 0644)
	source := "package main\nfunc 问好({名字 string = \"x\"}) {}\nfunc main(){ 问好(不存在: 1) }\n"
	name := filepath.Join(dir, "main.goo")
	os.WriteFile(name, []byte(source), 0644)
	p, err := project.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	s := New(&buf)
	uri := URI(name)
	s.Open[uri] = true
	s.Documents[name] = source
	for n, out := range r.Files {
		s.Outputs[URI(n)] = out
	}
	s.publishSyntaxDiagnostics(r)
	m, err := Read(bufio.NewReader(&buf))
	if err != nil {
		t.Fatal(err)
	}
	diags, _ := obj(m["params"])["diagnostics"].([]any)
	for _, d := range diags {
		dm := obj(d)
		if text(dm["message"]) != "unknown named parameter 不存在" {
			continue
		}
		rng := decodeRange(dm["range"])
		got := source[sourcemap.Offset(source, rng.Start):sourcemap.Offset(source, rng.End)]
		if got != "不存在" {
			t.Fatalf("diagnostic range covers %q, want 不存在: %#v", got, dm)
		}
		return
	}
	t.Fatalf("missing lowering diagnostic: %#v", diags)
}

func TestMapValueChangesRewrite(t *testing.T) {
	files := map[string]string{
		"utils/utils.goo": "package utils\npub func 问好() {}\n",
		"main.goo":        "package main\nimport \"example.com/changes/utils\"\nfunc main(){ utils.问好() }\n",
	}
	s, uris := testServer(t, "example.com/changes", files)
	changes := map[string]any{}
	want := map[string]sourcemap.Range{}
	for rel, source := range files {
		genName := compiler.GeneratedName(Path(uris[rel]))
		out := s.Outputs[URI(genName)]
		if out == nil {
			t.Fatalf("no output for %s", rel)
		}
		genIdx := strings.Index(out.Generated, "Goo_问好")
		if genIdx < 0 {
			t.Fatalf("generated name missing in %s: %s", rel, out.Generated)
		}
		srcIdx := strings.Index(source, "问好")
		want[uris[rel]] = sourcemap.Range{Start: sourcemap.At(source, srcIdx), End: sourcemap.At(source, srcIdx+len("问好"))}
		changes[URI(genName)] = []any{map[string]any{"range": sourcemap.Range{Start: sourcemap.At(out.Generated, genIdx), End: sourcemap.At(out.Generated, genIdx+len("Goo_问好"))}, "newText": "欢迎"}}
	}
	result := map[string]any{"changes": changes}
	s.mapValue(result, "", false)
	rewritten, _ := obj(result)["changes"].(map[string]any)
	if len(rewritten) != len(files) {
		t.Fatalf("changes keys: %#v", rewritten)
	}
	for uri, wantRange := range want {
		edits, _ := rewritten[uri].([]any)
		if len(edits) != 1 {
			t.Fatalf("edits for %s: %#v", uri, rewritten[uri])
		}
		if gotRange := decodeRange(obj(edits[0])["range"]); gotRange != wantRange {
			t.Fatalf("range for %s: %#v, want %#v", uri, gotRange, wantRange)
		}
		if text(obj(edits[0])["newText"]) != "欢迎" {
			t.Fatalf("newText for %s: %#v", uri, edits[0])
		}
	}
}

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
