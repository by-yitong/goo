package lsp

import (
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// Dual-path tests for the native hover/definition/typeDefinition/
// implementation handlers: the same request goes to the gopls backend and
// the native backend, and both must land on the same .goo source (never a
// *_goo_gen.go file, never a Goo_ generated name in hover text).
//
// Re-registering the handlers here keeps the tests independent of other
// tests that temporarily replace or delete a handler.

func ensureNativeHoverDef() {
	registerNative("textDocument/hover", nativeHover)
	registerNative("textDocument/definition", nativeDefinition)
	registerNative("textDocument/typeDefinition", nativeTypeDefinition)
	registerNative("textDocument/implementation", nativeImplementation)
}

func writeHoverDefFixture(t *testing.T) (dir, main, lib, goName string, src, libSrc, goSrc string) {
	t.Helper()
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/lsp\n\ngo 1.27\n"), 0644)
	os.Mkdir(filepath.Join(dir, "lib"), 0755)
	libSrc = "package lib\npub func 公开函数(){}\n"
	lib = filepath.Join(dir, "lib", "lib.goo")
	os.WriteFile(lib, []byte(libSrc), 0644)
	goSrc = "package main\nfunc FromGo() string { return Goo_问好() }\nfunc GoHelper() string { return \"go\" }\n"
	goName = filepath.Join(dir, "helper.go")
	os.WriteFile(goName, []byte(goSrc), 0644)
	src = "package main; import \"example.com/lsp/lib\"\n" +
		"\n" +
		"pub func 绘制线条() {}\n" +
		"\n" +
		"pub func 问好() string { return \"hello\" }\n" +
		"\n" +
		"type 形状 interface { 面积() float64 }\n" +
		"\n" +
		"type 圆形 struct { 半径 float64 }\n" +
		"\n" +
		"func (c 圆形) 面积() float64 { return 3.14 * c.半径 }\n" +
		"\n" +
		"func 用形状(s 形状) float64 { return s.面积() }\n" +
		"\n" +
		"func 问候({称呼 string = \"你好\"}) string { return 称呼 }\n" +
		"\n" +
		"func main() { println(问好()); println(GoHelper()); lib.公开函数(); println(用形状(圆形{半径: 1})); println(问候(称呼: \"嗨\")) }\n"
	main = filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	return dir, main, lib, goName, src, libSrc, goSrc
}

// linePos finds needle on one line and returns its LSP position
// (character counted in runes, as the protocol wants UTF-16 units).
func linePos(src string, line int, needle string) sourcemap.Position {
	lines := strings.Split(src, "\n")
	idx := strings.Index(lines[line], needle)
	if idx < 0 {
		panic("needle " + needle + " not on line")
	}
	return sourcemap.Position{Line: line, Character: utf8.RuneCountInString(lines[line][:idx])}
}

func defParams(uri string, pos sourcemap.Position) map[string]any {
	return map[string]any{"textDocument": map[string]any{"uri": uri}, "position": pos}
}

// defTarget normalises a definition/typeDefinition reply (a single
// Location or LocationLink, possibly wrapped in a one-element list) to
// its URI and selection start.
func defTarget(t *testing.T, m Message) (string, sourcemap.Position) {
	t.Helper()
	if m["error"] != nil {
		t.Fatalf("definition error: %#v", m)
	}
	result := m["result"]
	if list, ok := result.([]any); ok {
		if len(list) != 1 {
			t.Fatalf("unexpected definitions: %#v", m)
		}
		result = list[0]
	}
	loc := obj(result)
	if text(loc["targetUri"]) != "" {
		loc["uri"] = loc["targetUri"]
		loc["range"] = loc["targetSelectionRange"]
	}
	if text(loc["uri"]) == "" {
		t.Fatalf("no definition location: %#v", m)
	}
	return text(loc["uri"]), decodeRange(loc["range"]).Start
}

// locationTargets normalises an implementation reply (a list of Locations
// or LocationLinks) to a set of "uri line:char" selection starts.
func locationTargets(t *testing.T, m Message) map[string]bool {
	t.Helper()
	if m["error"] != nil {
		t.Fatalf("implementation error: %#v", m)
	}
	list, ok := m["result"].([]any)
	if !ok {
		t.Fatalf("implementation result is not a list: %#v", m)
	}
	out := map[string]bool{}
	for _, v := range list {
		loc := obj(v)
		uri := text(loc["targetUri"])
		r := decodeRange(loc["targetSelectionRange"])
		if uri == "" {
			uri = text(loc["uri"])
			r = decodeRange(loc["range"])
		}
		out[uri+" "+itoa(r.Start.Line)+":"+itoa(r.Start.Character)] = true
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

func hoverValue(t *testing.T, m Message) string {
	t.Helper()
	if m["result"] == nil {
		t.Fatalf("no hover: %#v", m)
	}
	return text(obj(obj(m["result"])["contents"])["value"])
}

func TestNativeHover(t *testing.T) {
	ensureNativeHoverDef()
	dir, main, _, goName, src, _, goSrc := writeHoverDefFixture(t)
	_ = dir
	d := startDual(t, dir)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// Hover on the 问好 call: signature in source names, no Goo_ anywhere.
	g, n := d.request(t, 6, "textDocument/hover", defParams(URI(main), linePos(src, 16, "问好")))
	for _, m := range []Message{g, n} {
		v := hoverValue(t, m)
		if !strings.Contains(v, "问好") || !strings.Contains(v, "string") {
			t.Fatalf("hover lost the signature: %#v", m)
		}
		if strings.Contains(v, "Goo_") {
			t.Fatalf("hover exposed a generated name: %#v", m)
		}
	}
	// Hover on the cross-package call.
	_, n = d.request(t, 7, "textDocument/hover", defParams(URI(main), linePos(src, 16, "公开函数")))
	v := hoverValue(t, n)
	if !strings.Contains(v, "公开函数") || strings.Contains(v, "Goo_") {
		t.Fatalf("cross-package hover: %#v", n)
	}
	// Hover on a named-argument label shows the parameter and its default.
	_, n = d.request(t, 8, "textDocument/hover", defParams(URI(main), linePos(src, 16, "称呼")))
	v = hoverValue(t, n)
	if !strings.Contains(v, "称呼") || !strings.Contains(v, "你好") {
		t.Fatalf("named-argument hover: %#v", n)
	}
}

func TestNativeDefinition(t *testing.T) {
	ensureNativeHoverDef()
	dir, main, lib, goName, src, libSrc, goSrc := writeHoverDefFixture(t)
	_ = dir
	d := startDual(t, dir)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// Same-file definition, exact row/column (mirrors
	// TestGoplsDefinitionAndRename): 问好 is declared at line 4, char 9.
	g, n := d.request(t, 2, "textDocument/definition", defParams(URI(main), linePos(src, 16, "问好")))
	assertDefinitionSource(t, g, URI(main), "问好", src)
	assertDefinitionSource(t, n, URI(main), "问好", src)
	if _, start := defTarget(t, n); start.Line != 4 || start.Character != 9 {
		t.Fatalf("same-file definition range: %#v", n)
	}
	// Cross-package definition: lib.公开函数.
	g, n = d.request(t, 3, "textDocument/definition", defParams(URI(main), linePos(src, 16, "公开函数")))
	assertDefinitionSource(t, g, URI(lib), "公开函数", libSrc)
	assertDefinitionSource(t, n, URI(lib), "公开函数", libSrc)
	// A symbol in a .go file jumping back into .goo (answered by the gopls
	// fallback on the native server, since .go files stay on gopls).
	g, n = d.request(t, 4, "textDocument/definition", defParams(URI(goName), linePos(goSrc, 1, "问好")))
	assertDefinitionSource(t, g, URI(main), "问好", src)
	assertDefinitionSource(t, n, URI(main), "问好", src)
	// A .goo use of a .go symbol: GoHelper lives in helper.go.
	g, n = d.request(t, 5, "textDocument/definition", defParams(URI(main), linePos(src, 16, "GoHelper")))
	assertDefinitionSource(t, g, URI(goName), "GoHelper", goSrc)
	assertDefinitionSource(t, n, URI(goName), "GoHelper", goSrc)
	// Struct field: c.半径 jumps to the field declaration.
	g, n = d.request(t, 6, "textDocument/definition", defParams(URI(main), linePos(src, 10, "半径")))
	assertDefinitionSource(t, g, URI(main), "半径", src)
	assertDefinitionSource(t, n, URI(main), "半径", src)
	// Method: s.面积() jumps to the method declaration.
	g, n = d.request(t, 7, "textDocument/definition", defParams(URI(main), linePos(src, 12, "面积")))
	assertDefinitionSource(t, g, URI(main), "面积", src)
	assertDefinitionSource(t, n, URI(main), "面积", src)
	// Named-argument label: 称呼 jumps to its parameter. gopls has no
	// answer for a label (it is not an identifier in the generated code),
	// so only the native side is asserted here.
	_, n = d.request(t, 8, "textDocument/definition", defParams(URI(main), linePos(src, 16, "称呼")))
	assertDefinitionSource(t, n, URI(main), "称呼", src)
}

func TestNativeTypeDefinition(t *testing.T) {
	ensureNativeHoverDef()
	dir, main, _, goName, src, _, goSrc := writeHoverDefFixture(t)
	_ = dir
	d := startDual(t, dir)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// A variable's type: s in s.面积() has type 形状 (line 6, char 5).
	g, n := d.request(t, 2, "textDocument/typeDefinition", defParams(URI(main), linePos(src, 12, "s.面积")))
	assertDefinitionSource(t, g, URI(main), "形状", src)
	assertDefinitionSource(t, n, URI(main), "形状", src)
	// A composite literal's type: 圆形{...} jumps to the struct.
	g, n = d.request(t, 3, "textDocument/typeDefinition", defParams(URI(main), linePos(src, 16, "圆形{")))
	assertDefinitionSource(t, g, URI(main), "圆形", src)
	assertDefinitionSource(t, n, URI(main), "圆形", src)
}

func TestNativeImplementation(t *testing.T) {
	ensureNativeHoverDef()
	dir, main, _, goName, src, _, goSrc := writeHoverDefFixture(t)
	_ = dir
	d := startDual(t, dir)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// Interface type: 形状 is implemented by 圆形 (line 8, char 5).
	wantType := URI(main) + " 8:5"
	g, n := d.request(t, 2, "textDocument/implementation", defParams(URI(main), linePos(src, 6, "形状")))
	if !locationTargets(t, g)[wantType] {
		t.Fatalf("gopls implementation missed 圆形: %#v", g)
	}
	if !locationTargets(t, n)[wantType] {
		t.Fatalf("native implementation missed 圆形: %#v", n)
	}
	// Interface method: 面积 is implemented by 圆形.面积 (line 10, char 12).
	wantMethod := URI(main) + " 10:12"
	g, n = d.request(t, 3, "textDocument/implementation", defParams(URI(main), linePos(src, 6, "面积")))
	if !locationTargets(t, g)[wantMethod] {
		t.Fatalf("gopls implementation missed 圆形.面积: %#v", g)
	}
	if !locationTargets(t, n)[wantMethod] {
		t.Fatalf("native implementation missed 圆形.面积: %#v", n)
	}
	// Concrete type: 圆形 implements 形状 (line 6, char 5).
	wantIface := URI(main) + " 6:5"
	g, n = d.request(t, 4, "textDocument/implementation", defParams(URI(main), linePos(src, 8, "圆形")))
	if !locationTargets(t, g)[wantIface] {
		t.Fatalf("gopls implementation missed 形状: %#v", g)
	}
	if !locationTargets(t, n)[wantIface] {
		t.Fatalf("native implementation missed 形状: %#v", n)
	}
}
