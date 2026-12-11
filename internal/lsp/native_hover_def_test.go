package lsp

import (
	jsonrt "goo/internal/jsonrt"
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

// Tests for the native hover/definition/typeDefinition/
// implementation handlers: results must land on the same .goo source
// (never a *_goo_gen.go file, never a Goo_ generated name in hover text).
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
		"func main() { println(问好()); println(GoHelper()); lib.公开函数(); println(用形状(圆形{半径: 1})); println(问候(称呼: \"嗨\")) }\n" +
		"\n" +
		"struct Result { 名称 string; 代码 int }\n" +
		"\n" +
		"func 用结果() { var x Result; println(x.名称) }\n"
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
	c := startNativeTestServer(t, dir)
	t.Cleanup(c.close)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// Hover on the 问好 call: signature in source names, no Goo_ anywhere.
	n := c.request(t, 6, "textDocument/hover", defParams(URI(main), linePos(src, 16, "问好")))
	v := hoverValue(t, n)
	if !strings.Contains(v, "问好") || !strings.Contains(v, "string") {
		t.Fatalf("hover lost the signature: %#v", n)
	}
	if strings.Contains(v, "Goo_") {
		t.Fatalf("hover exposed a generated name: %#v", n)
	}
	// Hover on the cross-package call.
	n = c.request(t, 7, "textDocument/hover", defParams(URI(main), linePos(src, 16, "公开函数")))
	v = hoverValue(t, n)
	if !strings.Contains(v, "公开函数") || strings.Contains(v, "Goo_") {
		t.Fatalf("cross-package hover: %#v", n)
	}
	// Hover on a named-argument label shows the parameter and its default.
	n = c.request(t, 8, "textDocument/hover", defParams(URI(main), linePos(src, 16, "称呼")))
	v = hoverValue(t, n)
	if !strings.Contains(v, "称呼") || !strings.Contains(v, "你好") {
		t.Fatalf("named-argument hover: %#v", n)
	}
}

func TestNativeDefinition(t *testing.T) {
	ensureNativeHoverDef()
	dir, main, lib, goName, src, libSrc, goSrc := writeHoverDefFixture(t)
	_ = dir
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// Same-file definition, exact row/column: 问好 is declared at
	// line 4, char 9.
	n := c.request(t, 2, "textDocument/definition", defParams(URI(main), linePos(src, 16, "问好")))
	assertDefinitionSource(t, n, URI(main), "问好", src)
	if _, start := defTarget(t, n); start.Line != 4 || start.Character != 9 {
		t.Fatalf("same-file definition range: %#v", n)
	}
	// Cross-package definition: lib.公开函数.
	n = c.request(t, 3, "textDocument/definition", defParams(URI(main), linePos(src, 16, "公开函数")))
	assertDefinitionSource(t, n, URI(lib), "公开函数", libSrc)
	// A definition request for a .go document is not handled: .go files
	// are routed to the Go extension, so the reply is a null result.
	n = c.request(t, 4, "textDocument/definition", defParams(URI(goName), linePos(goSrc, 1, "问好")))
	if n["error"] != nil || n["result"] != nil {
		t.Fatalf(".go definition reply: %#v", n)
	}
	// A .goo use of a .go symbol: GoHelper lives in helper.go.
	n = c.request(t, 5, "textDocument/definition", defParams(URI(main), linePos(src, 16, "GoHelper")))
	assertDefinitionSource(t, n, URI(goName), "GoHelper", goSrc)
	// Struct field: c.半径 jumps to the field declaration.
	n = c.request(t, 6, "textDocument/definition", defParams(URI(main), linePos(src, 10, "半径")))
	assertDefinitionSource(t, n, URI(main), "半径", src)
	// Method: s.面积() jumps to the method declaration.
	n = c.request(t, 7, "textDocument/definition", defParams(URI(main), linePos(src, 12, "面积")))
	assertDefinitionSource(t, n, URI(main), "面积", src)
	// Named-argument label: 称呼 jumps to its parameter (it is not an
	// identifier in the generated code, so only the native side can
	// answer it).
	n = c.request(t, 8, "textDocument/definition", defParams(URI(main), linePos(src, 16, "称呼")))
	assertDefinitionSource(t, n, URI(main), "称呼", src)
}

func TestNativeTypeDefinition(t *testing.T) {
	ensureNativeHoverDef()
	dir, main, _, goName, src, _, goSrc := writeHoverDefFixture(t)
	_ = dir
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// A variable's type: s in s.面积() has type 形状 (line 6, char 5).
	n := c.request(t, 2, "textDocument/typeDefinition", defParams(URI(main), linePos(src, 12, "s.面积")))
	assertDefinitionSource(t, n, URI(main), "形状", src)
	// A composite literal's type: 圆形{...} jumps to the struct.
	n = c.request(t, 3, "textDocument/typeDefinition", defParams(URI(main), linePos(src, 16, "圆形{")))
	assertDefinitionSource(t, n, URI(main), "圆形", src)
}

func TestNativeImplementation(t *testing.T) {
	ensureNativeHoverDef()
	dir, main, _, goName, src, _, goSrc := writeHoverDefFixture(t)
	_ = dir
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// Interface type: 形状 is implemented by 圆形 (line 8, char 5).
	wantType := URI(main) + " 8:5"
	n := c.request(t, 2, "textDocument/implementation", defParams(URI(main), linePos(src, 6, "形状")))
	if !locationTargets(t, n)[wantType] {
		t.Fatalf("native implementation missed 圆形: %#v", n)
	}
	// Interface method: 面积 is implemented by 圆形.面积 (line 10, char 12).
	wantMethod := URI(main) + " 10:12"
	n = c.request(t, 3, "textDocument/implementation", defParams(URI(main), linePos(src, 6, "面积")))
	if !locationTargets(t, n)[wantMethod] {
		t.Fatalf("native implementation missed 圆形.面积: %#v", n)
	}
	// Concrete type: 圆形 implements 形状 (line 6, char 5).
	wantIface := URI(main) + " 6:5"
	n = c.request(t, 4, "textDocument/implementation", defParams(URI(main), linePos(src, 8, "圆形")))
	if !locationTargets(t, n)[wantIface] {
		t.Fatalf("native implementation missed 形状: %#v", n)
	}
}

// Round 2 fixtures and helpers.
//
// assertNativeLocationLink fails when the native handler declined:
// a native definition is a single LocationLink (targetUri), while a
// declined request comes back as a null result.
func assertNativeLocationLink(t *testing.T, m Message) map[string]any {
	t.Helper()
	if m["error"] != nil {
		t.Fatalf("definition error: %#v", m)
	}
	loc := obj(m["result"])
	if text(loc["targetUri"]) == "" {
		t.Fatalf("native handler declined: %#v", m)
	}
	return loc
}

// assertNativeHoverValue fails when the native hover declined: a native
// hover has contents only (no range).
func assertNativeHoverValue(t *testing.T, m Message) string {
	t.Helper()
	if m["result"] == nil {
		t.Fatalf("no hover: %#v", m)
	}
	res := obj(m["result"])
	if res["range"] != nil {
		t.Fatalf("native hover declined: %#v", m)
	}
	return text(obj(res["contents"])["value"])
}

// assertNativeImplementation fails when the native implementation
// declined: native results are LocationLinks (targetUri).
func assertNativeImplementation(t *testing.T, m Message) map[string]bool {
	t.Helper()
	if m["error"] != nil {
		t.Fatalf("implementation error: %#v", m)
	}
	list, ok := m["result"].([]any)
	if !ok {
		t.Fatalf("implementation result is not a list: %#v", m)
	}
	for _, v := range list {
		if text(obj(v)["targetUri"]) == "" {
			t.Fatalf("native implementation declined: %#v", m)
		}
	}
	return locationTargets(t, m)
}

func builtinURIFor(t *testing.T) (uri, source string) {
	t.Helper()
	path := filepath.Join(runtime.GOROOT(), "src", "builtin", "builtin.go")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("cannot read builtin.go: %v", err)
	}
	return URI(path), string(data)
}

func writeHoverDefRound2Fixture(t *testing.T) (dir, main, lib, goName string, src, libSrc, goSrc string) {
	t.Helper()
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/lsp\n\ngo 1.27\n"), 0644)
	os.Mkdir(filepath.Join(dir, "lib"), 0755)
	os.Mkdir(filepath.Join(dir, "cfg"), 0755)
	libSrc = "package lib\n" +
		"pub func 问候({称呼 string = \"你好\"}) string { return 称呼 }\n" +
		"\n" +
		"pub type 点 struct { pub 横 int; 纵 int }\n" +
		"\n" +
		"pub type 栈[T any] struct { pub 元素 []T }\n" +
		"\n" +
		"pub func (s 栈[T]) 长度() int { return len(s.元素) }\n" +
		"\n" +
		"pub type 能画 interface { 画() }\n" +
		"\n" +
		"pub type 方块 struct{}\n" +
		"\n" +
		"pub func (f 方块) 面积() float64 { return 1 }\n"
	lib = filepath.Join(dir, "lib", "lib.goo")
	os.WriteFile(lib, []byte(libSrc), 0644)
	os.WriteFile(filepath.Join(dir, "cfg", "cfg.go"), []byte("package cfg\n\ntype Opts struct {\n\tName string\n\tSize int\n}\n"), 0644)
	goSrc = "package main\n\ntype Config struct {\n\tAddr string\n\tPort int\n}\n\ntype 内 struct{ X int }\ntype 外 struct {\n\t内\n\tY int\n}\n"
	goName = filepath.Join(dir, "helper.go")
	os.WriteFile(goName, []byte(goSrc), 0644)
	src = "package main\n" +
		"import . \"example.com/lsp/lib\"\n" +
		"import \"example.com/lsp/lib\"\n" +
		"import \"example.com/lsp/cfg\"\n" +
		"import \"fmt\"\n" +
		"import . \"strings\"\n" +
		"\n" +
		"type 形状 interface { 面积() float64 }\n" +
		"\n" +
		"type 圆形 struct { 半径 float64 }\n" +
		"\n" +
		"func (c 圆形) 面积() float64 { return 3.14 * c.半径 }\n" +
		"\n" +
		"type 有长度 interface { 长度() int }\n" +
		"\n" +
		"type 我的串 struct{}\n" +
		"\n" +
		"func (m 我的串) String() string { return \"x\" }\n" +
		"\n" +
		"type 我的错 struct{}\n" +
		"\n" +
		"func (m 我的错) Error() string { return \"boom\" }\n" +
		"\n" +
		"type 盒 struct { 圆形 }\n" +
		"\n" +
		"type 指针形状 struct{}\n" +
		"\n" +
		"func (p *指针形状) 面积() float64 { return 1 }\n" +
		"\n" +
		"type 画布 struct{}\n" +
		"\n" +
		"func (c 画布) 画() {}\n" +
		"\n" +
		"func 加工(j Json) Json { return j }\n" +
		"\n" +
		"func main() {\n" +
		"println(len(\"abc\"))\n" +
		"println(圆形{半径: 1}.面积())\n" +
		"println(点{横: 1})\n" +
		"println(lib.点{横: 2})\n" +
		"println(栈[int]{元素: []int{1}})\n" +
		"println(外{X: 1})\n" +
		"println([]圆形{{半径: 2}, {半径: 3}})\n" +
		"println(&圆形{半径: 4})\n" +
		"println(问候(称呼: \"嗨\"))\n" +
		"var j Json\n" +
		"println(j.Get(\"a\").String())\n" +
		"println(j.Len())\n" +
		"println(加工(j))\n" +
		"println([]Json{j})\n" +
		"println(Contains(\"abc\", \"b\"))\n" +
		"var _ fmt.Stringer = 我的串{}\n" +
		"var _ error = 我的错{}\n" +
		"println(Config{Addr: \"x\", Port: 8080})\n" +
		"println(cfg.Opts{Name: \"a\", Size: 2})\n" +
		"}\n"
	main = filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	return dir, main, lib, goName, src, libSrc, goSrc
}

func startRound2(t *testing.T) (*nativeTestClient, string, string, string, string, string) {
	t.Helper()
	dir, main, lib, goName, src, libSrc, goSrc := writeHoverDefRound2Fixture(t)
	c := startNativeTestServer(t, dir)
	t.Cleanup(c.close)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(lib), "languageId": "goo", "version": 1, "text": libSrc}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})
	return c, main, lib, src, libSrc, goSrc
}

// TestNativeBuiltinHoverDefinition: builtins jump to builtin.go natively
// and hover shows the real signature and doc, not "builtin len".
func TestNativeBuiltinHoverDefinition(t *testing.T) {
	ensureNativeHoverDef()
	c, main, _, src, _, _ := startRound2(t)
	builtinURI, builtinSrc := builtinURIFor(t)

	// println: declared at "func println(args ...Type)" in builtin.go.
	n := c.request(t, 10, "textDocument/definition", defParams(URI(main), linePos(src, 36, "println")))
	loc := assertNativeLocationLink(t, n)
	if text(loc["targetUri"]) != builtinURI {
		t.Fatalf("println definition URI: %#v; want %s", n, builtinURI)
	}
	r := decodeRange(loc["targetSelectionRange"])
	if a, b := sourcemap.Offset(builtinSrc, r.Start), sourcemap.Offset(builtinSrc, r.End); builtinSrc[a:b] != "println" {
		t.Fatalf("println definition selected %q: %#v", builtinSrc[a:b], n)
	}
	// len: "func len(v Type) int".
	n = c.request(t, 11, "textDocument/definition", defParams(URI(main), linePos(src, 36, "len")))
	loc = assertNativeLocationLink(t, n)
	if text(loc["targetUri"]) != builtinURI {
		t.Fatalf("len definition URI: %#v; want %s", n, builtinURI)
	}
	r = decodeRange(loc["targetSelectionRange"])
	if a, b := sourcemap.Offset(builtinSrc, r.Start), sourcemap.Offset(builtinSrc, r.End); builtinSrc[a:b] != "len" {
		t.Fatalf("len definition selected %q: %#v", builtinSrc[a:b], n)
	}
	// Hover on len: real signature, doc, and a builtin.go footer.
	n = c.request(t, 12, "textDocument/hover", defParams(URI(main), linePos(src, 36, "len")))
	v := assertNativeHoverValue(t, n)
	if !strings.Contains(v, "func len(v Type) int") || strings.Contains(v, "builtin len") {
		t.Fatalf("len hover signature: %q", v)
	}
	if !strings.Contains(v, "len built-in function") || !strings.Contains(v, "定义在 builtin.go") {
		t.Fatalf("len hover doc/footer: %q", v)
	}
	// Hover on println.
	n = c.request(t, 13, "textDocument/hover", defParams(URI(main), linePos(src, 36, "println")))
	v = assertNativeHoverValue(t, n)
	if !strings.Contains(v, "func println(args ...Type)") || !strings.Contains(v, "println built-in function") {
		t.Fatalf("println hover: %q", v)
	}
	// The universe error type also lives in builtin.go.
	n = c.request(t, 14, "textDocument/definition", defParams(URI(main), linePos(src, 52, "error")))
	loc = assertNativeLocationLink(t, n)
	if text(loc["targetUri"]) != builtinURI {
		t.Fatalf("error definition URI: %#v; want %s", n, builtinURI)
	}
	r = decodeRange(loc["targetSelectionRange"])
	if a, b := sourcemap.Offset(builtinSrc, r.Start), sourcemap.Offset(builtinSrc, r.End); builtinSrc[a:b] != "error" {
		t.Fatalf("error definition selected %q: %#v", builtinSrc[a:b], n)
	}
	n = c.request(t, 15, "textDocument/hover", defParams(URI(main), linePos(src, 52, "error")))
	v = assertNativeHoverValue(t, n)
	if !strings.Contains(v, "error") || !strings.Contains(v, "Error() string") || !strings.Contains(v, "定义在 builtin.go") {
		t.Fatalf("error hover: %q", v)
	}
}

// The error interface's Error method is a universe object declared
// inside the interface in builtin.go; the index must include it or
// definition on err.Error() goes nowhere.
func TestBuiltinIndexInterfaceMethod(t *testing.T) {
	src := "package builtin\n\ntype error interface {\n\tError() string\n}\n"
	idx := parseBuiltinIndex(src, "builtin.go")
	b := idx.lookup("Error")
	if b == nil {
		t.Fatalf("Error method not indexed: %#v", idx.byName)
	}
	if src[b.SelStart:b.SelEnd] != "Error" || b.Detail != "func (error) Error() string" {
		t.Fatalf("Error decl = %+v", b)
	}
}

// TestNativeCompositeLiteralFieldTags: every composite-literal field-key
// shape answers natively — same-package, cross-package pub (dot-imported
// and qualified), Go same-directory and subpackage structs, generic
// instantiation, promoted embedded field, nested elided literal, and
// pointer literal.
func TestNativeCompositeLiteralFieldTags(t *testing.T) {
	ensureNativeHoverDef()
	c, main, lib, src, libSrc, goSrc := startRound2(t)
	cfgSrc := "package cfg\n\ntype Opts struct {\n\tName string\n\tSize int\n}\n"

	// Same-package field: 圆形{半径: 1} (line 37) jumps to the field
	// declaration (line 9 in main.goo).
	n := c.request(t, 10, "textDocument/definition", defParams(URI(main), linePos(src, 37, "半径")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(main), "半径", src)
	n = c.request(t, 11, "textDocument/hover", defParams(URI(main), linePos(src, 37, "半径")))
	if v := assertNativeHoverValue(t, n); !strings.Contains(v, "field 半径 float64") {
		t.Fatalf("same-package literal field hover: %q", v)
	}
	// Dot-imported pub field: 点{横: 1} (line 38) jumps to lib.goo.
	n = c.request(t, 12, "textDocument/definition", defParams(URI(main), linePos(src, 38, "横")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(lib), "横", libSrc)
	// Qualified cross-package pub field: lib.点{横: 2} (line 39).
	n = c.request(t, 13, "textDocument/definition", defParams(URI(main), linePos(src, 39, "横")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(lib), "横", libSrc)
	// Generic instantiation: 栈[int]{元素: ...} (line 40).
	n = c.request(t, 14, "textDocument/definition", defParams(URI(main), linePos(src, 40, "元素")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(lib), "元素", libSrc)
	n = c.request(t, 15, "textDocument/hover", defParams(URI(main), linePos(src, 40, "元素")))
	if v := assertNativeHoverValue(t, n); !strings.Contains(v, "field 元素 []int") {
		t.Fatalf("generic literal field hover: %q", v)
	}
	// Promoted embedded field: 外{X: 1} (line 41) jumps to 内.X in
	// helper.go.
	n = c.request(t, 16, "textDocument/definition", defParams(URI(main), linePos(src, 41, "X")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(filepath.Join(filepath.Dir(main), "helper.go")), "X", goSrc)
	// Nested elided literal: []圆形{{半径: 2}, ...} (line 42).
	n = c.request(t, 17, "textDocument/definition", defParams(URI(main), linePos(src, 42, "半径")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(main), "半径", src)
	// Pointer literal: &圆形{半径: 4} (line 43).
	n = c.request(t, 18, "textDocument/definition", defParams(URI(main), linePos(src, 43, "半径")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(main), "半径", src)
	// Go same-directory struct: Config{Addr: ...} (line 53).
	n = c.request(t, 19, "textDocument/definition", defParams(URI(main), linePos(src, 53, "Addr")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(filepath.Join(filepath.Dir(main), "helper.go")), "Addr", goSrc)
	// Go subpackage struct: cfg.Opts{Name: ...} (line 54).
	n = c.request(t, 20, "textDocument/definition", defParams(URI(main), linePos(src, 54, "Name")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(filepath.Join(filepath.Dir(main), "cfg", "cfg.go")), "Name", cfgSrc)
}

// TestNativeJsonrtHoverDefinition: jsonrt symbols answer natively from
// the embedded jsonrt source, at the goo-builtin:/json.go location —
// never the generated file itself.
func TestNativeJsonrtHoverDefinition(t *testing.T) {
	ensureNativeHoverDef()
	c, main, _, src, _, _ := startRound2(t)

	// The bare Json type: var declaration (line 45), parameter type
	// (line 33) and element type (line 49) all jump to "type Json struct"
	// in json.go.
	for id, line := range map[int]int{10: 45, 11: 33, 12: 49} {
		n := c.request(t, id, "textDocument/definition", defParams(URI(main), linePos(src, line, "Json")))
		loc := assertNativeLocationLink(t, n)
		if text(loc["targetUri"]) != builtinURI {
			t.Fatalf("Json definition URI (line %d): %#v; want %s", line, n, builtinURI)
		}
		r := decodeRange(loc["targetSelectionRange"])
		if a, b := sourcemap.Offset(jsonrt.Source, r.Start), sourcemap.Offset(jsonrt.Source, r.End); jsonrt.Source[a:b] != "Json" {
			t.Fatalf("Json definition selected %q (line %d): %#v", jsonrt.Source[a:b], line, n)
		}
	}
	// Hover on the Json type names the runtime type, with a json.go footer.
	n := c.request(t, 13, "textDocument/hover", defParams(URI(main), linePos(src, 45, "Json")))
	if v := assertNativeHoverValue(t, n); !strings.Contains(v, "Json") || !strings.Contains(v, "定义在 json.go") {
		t.Fatalf("Json hover: %q", v)
	}
	// Json methods: Get (line 46), Len (line 47), String on the Get
	// result (line 46).
	for id, tc := range map[int]struct {
		line   int
		needle string
		want   string
	}{
		14: {46, "Get", "func (gooruntime.Json).Get(key any)"},
		15: {47, "Len", "Len() int"},
		16: {46, "String", "func (gooruntime.Json).String() string"},
	} {
		line, needle, want := tc.line, tc.needle, tc.want
		n := c.request(t, id, "textDocument/definition", defParams(URI(main), linePos(src, line, needle)))
		loc := assertNativeLocationLink(t, n)
		if text(loc["targetUri"]) != builtinURI {
			t.Fatalf("%s definition URI: %#v; want %s", needle, n, builtinURI)
		}
		r := decodeRange(loc["targetSelectionRange"])
		if a, b := sourcemap.Offset(jsonrt.Source, r.Start), sourcemap.Offset(jsonrt.Source, r.End); jsonrt.Source[a:b] != needle {
			t.Fatalf("%s definition selected %q: %#v", needle, jsonrt.Source[a:b], n)
		}
		n = c.request(t, id+10, "textDocument/hover", defParams(URI(main), linePos(src, line, needle)))
		if v := assertNativeHoverValue(t, n); !strings.Contains(v, want) || !strings.Contains(v, "定义在 json.go") {
			t.Fatalf("%s hover: %q", needle, v)
		}
	}
}

// TestNativeDotImportNamedArgs: named-argument labels and bare identifiers
// of dot-imported functions answer natively.
func TestNativeDotImportNamedArgs(t *testing.T) {
	ensureNativeHoverDef()
	c, main, lib, src, libSrc, _ := startRound2(t)

	// The dot-imported function itself: 问候 (line 44) jumps to lib.goo,
	// and its hover shows the source signature with the named group.
	n := c.request(t, 10, "textDocument/definition", defParams(URI(main), linePos(src, 44, "问候")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(lib), "问候", libSrc)
	n = c.request(t, 11, "textDocument/hover", defParams(URI(main), linePos(src, 44, "问候")))
	if v := assertNativeHoverValue(t, n); !strings.Contains(v, "问候") || !strings.Contains(v, "{称呼 string") {
		t.Fatalf("dot-imported function hover: %q", v)
	}
	// The named-argument label: 称呼 (line 44) jumps to its parameter
	// (line 1 in lib.goo) and hovers with type and default.
	n = c.request(t, 12, "textDocument/definition", defParams(URI(main), linePos(src, 44, "称呼")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(lib), "称呼", libSrc)
	n = c.request(t, 13, "textDocument/hover", defParams(URI(main), linePos(src, 44, "称呼")))
	if v := assertNativeHoverValue(t, n); !strings.Contains(v, "称呼") || !strings.Contains(v, "你好") {
		t.Fatalf("dot-imported named-argument hover: %q", v)
	}
	// The dot-imported type: 点 (line 38) jumps to its declaration.
	n = c.request(t, 14, "textDocument/definition", defParams(URI(main), linePos(src, 38, "点")))
	assertNativeLocationLink(t, n)
	assertDefinitionSource(t, n, URI(lib), "点", libSrc)
	// A dot-imported stdlib function: strings.Contains (line 50).
	n = c.request(t, 15, "textDocument/definition", defParams(URI(main), linePos(src, 50, "Contains")))
	loc := assertNativeLocationLink(t, n)
	if !strings.HasSuffix(text(loc["targetUri"]), "/src/strings/strings.go") {
		t.Fatalf("dot-imported stdlib definition URI: %#v", n)
	}
	n = c.request(t, 16, "textDocument/hover", defParams(URI(main), linePos(src, 50, "Contains")))
	if v := assertNativeHoverValue(t, n); !strings.Contains(v, "func strings.Contains") {
		t.Fatalf("dot-imported stdlib hover: %q", v)
	}
}

// TestNativeImplementationExtended: implementation search covers the
// module completely (cross-package, pointer receiver, embedded
// promotion, generic type) and the interfaces of imported Go packages
// (fmt.Stringer, the unexported runtime.stringer, the universe error).
// Standard-library packages the module does not import are out of scope
// (see implementations): the test asserts the module + imported subset,
// not a stdlib-wide list.
func TestNativeImplementationExtended(t *testing.T) {
	ensureNativeHoverDef()
	c, main, lib, src, libSrc, _ := startRound2(t)

	target := func(uri string, src string, line int, needle string) string {
		pos := linePos(src, line, needle)
		return uri + " " + itoa(pos.Line) + ":" + itoa(pos.Character)
	}
	hasURISuffix := func(targets map[string]bool, suffix string) bool {
		for k := range targets {
			uri := strings.SplitN(k, " ", 2)[0]
			if strings.HasSuffix(uri, suffix) {
				return true
			}
		}
		return false
	}

	// Module interface 形状 (line 7): 圆形, pointer receiver 指针形状,
	// embedded promotion 盒, cross-package lib.方块.
	n := c.request(t, 10, "textDocument/implementation", defParams(URI(main), linePos(src, 7, "形状")))
	targets := assertNativeImplementation(t, n)
	for _, want := range []string{
		target(URI(main), src, 9, "圆形"),
		target(URI(main), src, 25, "指针形状"),
		target(URI(main), src, 23, "盒"),
		target(URI(lib), libSrc, 11, "方块"),
	} {
		if !targets[want] {
			t.Fatalf("implementation of 形状 missed %s: %v", want, targets)
		}
	}
	// Interface method 面积 (line 7): 圆形.面积, 指针形状.面积.
	n = c.request(t, 11, "textDocument/implementation", defParams(URI(main), linePos(src, 7, "面积")))
	targets = assertNativeImplementation(t, n)
	for _, want := range []string{
		target(URI(main), src, 11, "面积"),
		target(URI(main), src, 27, "面积"),
	} {
		if !targets[want] {
			t.Fatalf("implementation of 面积 missed %s: %v", want, targets)
		}
	}
	// Cross-package interface: lib.能画 (line 9 in lib.goo) is
	// implemented by main's 画布.
	n = c.request(t, 12, "textDocument/implementation", defParams(URI(lib), linePos(libSrc, 9, "能画")))
	targets = assertNativeImplementation(t, n)
	if !targets[target(URI(main), src, 29, "画布")] {
		t.Fatalf("implementation of 能画 missed 画布: %v", targets)
	}
	// Generic type: 栈[T] (line 5 in lib.goo) implements 有长度 (line 13).
	n = c.request(t, 13, "textDocument/implementation", defParams(URI(main), linePos(src, 13, "有长度")))
	targets = assertNativeImplementation(t, n)
	if !targets[target(URI(lib), libSrc, 5, "栈")] {
		t.Fatalf("implementation of 有长度 missed 栈: %v", targets)
	}
	// Concrete type 我的串 (line 15): fmt.Stringer and the unexported
	// runtime.stringer.
	n = c.request(t, 14, "textDocument/implementation", defParams(URI(main), linePos(src, 15, "我的串")))
	targets = assertNativeImplementation(t, n)
	if !hasURISuffix(targets, "/src/fmt/print.go") {
		t.Fatalf("implementation of 我的串 missed fmt.Stringer: %v", targets)
	}
	if !hasURISuffix(targets, "/src/runtime/error.go") {
		t.Fatalf("implementation of 我的串 missed runtime.stringer: %v", targets)
	}
	// Concrete method 我的串.String (line 17): the String methods of
	// both interfaces.
	n = c.request(t, 15, "textDocument/implementation", defParams(URI(main), linePos(src, 17, "String")))
	targets = assertNativeImplementation(t, n)
	if !hasURISuffix(targets, "/src/fmt/print.go") || !hasURISuffix(targets, "/src/runtime/error.go") {
		t.Fatalf("implementation of 我的串.String missed an interface method: %v", targets)
	}
	// Concrete type 我的错 (line 19) implements the universe error.
	n = c.request(t, 16, "textDocument/implementation", defParams(URI(main), linePos(src, 19, "我的错")))
	targets = assertNativeImplementation(t, n)
	if !hasURISuffix(targets, "/src/builtin/builtin.go") {
		t.Fatalf("implementation of 我的错 missed error: %v", targets)
	}
	// Interface fmt.Stringer (line 51): the module implementer 我的串
	// and the runtime implementer Json (goo-builtin:/json.go).
	n = c.request(t, 17, "textDocument/implementation", defParams(URI(main), linePos(src, 51, "Stringer")))
	targets = assertNativeImplementation(t, n)
	if !targets[target(URI(main), src, 15, "我的串")] {
		t.Fatalf("implementation of fmt.Stringer missed 我的串: %v", targets)
	}
	if !hasURISuffix(targets, "goo-builtin:/json.go") {
		t.Fatalf("implementation of fmt.Stringer missed Json: %v", targets)
	}
}

func TestNativeCatchHover(t *testing.T) {
	ensureNativeHoverDef()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/catch\n\ngo 1.27\n"), 0644)
	src := "package main\n" +
		"import \"errors\"\n" +
		"func fetch(ok bool) (string, error) { if !ok { return \"\", errors.New(\"failed\") }; return \"live\", nil }\n" +
		"func work(ok bool) (string, error) {\n" +
		"\tv := fetch(ok) catch (err) { if err != nil { yield \"cache\" }; return \"\", err }\n" +
		"\treturn v, nil\n" +
		"}\n" +
		"func main() { _, _ = work(false) }\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	c := startNativeTestServer(t, dir)
	t.Cleanup(c.close)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})

	// Hover on the err binding in catch (err): the catch variable was
	// missing from f.Original (it lives only in Ext.Catch), so hover
	// returned nothing. It must resolve to the error variable.
	n := c.request(t, 6, "textDocument/hover", defParams(URI(main), linePos(src, 4, "err")))
	v := hoverValue(t, n)
	if !strings.Contains(v, "err") || !strings.Contains(v, "error") {
		t.Fatalf("catch err hover: %#v", n)
	}
	// Hover on a use of err inside the catch body still works.
	n = c.request(t, 7, "textDocument/hover", defParams(URI(main), linePos(src, 4, "err }")))
	v = hoverValue(t, n)
	if !strings.Contains(v, "err") || !strings.Contains(v, "error") {
		t.Fatalf("catch err use hover: %#v", n)
	}
}

// TestNativeStructShorthandHoverDefinition: the struct shorthand
// `struct Result { ... }` (d8502a7, 6bc9b5e) answers natively like the
// long form `type Result struct { ... }` — hover shows the struct type
// with its fields, and definition from a use lands on the `Result` in
// the `struct Result {` declaration line.
func TestNativeStructShorthandHoverDefinition(t *testing.T) {
	ensureNativeHoverDef()
	dir, main, _, goName, src, _, goSrc := writeHoverDefFixture(t)
	_ = dir
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSrc}})

	// Hover on the Result use in 用结果 (line 20): the struct type with
	// both fields, no generated Goo_ name.
	n := c.request(t, 10, "textDocument/hover", defParams(URI(main), linePos(src, 20, "Result")))
	v := hoverValue(t, n)
	if !strings.Contains(v, "Result") || !strings.Contains(v, "struct") ||
		!strings.Contains(v, "名称") || !strings.Contains(v, "string") ||
		!strings.Contains(v, "代码") || !strings.Contains(v, "int") {
		t.Fatalf("struct-shorthand hover: %#v", n)
	}
	if strings.Contains(v, "Goo_") {
		t.Fatalf("struct-shorthand hover exposed a generated name: %#v", n)
	}
	// Definition from the same use lands on `Result` in
	// `struct Result {` (line 18, char 7).
	n = c.request(t, 11, "textDocument/definition", defParams(URI(main), linePos(src, 20, "Result")))
	assertDefinitionSource(t, n, URI(main), "Result", src)
	if _, start := defTarget(t, n); start.Line != 18 || start.Character != 7 {
		t.Fatalf("struct-shorthand definition range: %#v", n)
	}
}

func TestNativePubFuncHoverDoc(t *testing.T) {
	ensureNativeHoverDef()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/pubdoc\n\ngo 1.27\n"), 0644)
	os.Mkdir(filepath.Join(dir, "lib"), 0755)
	libSrc := "package lib\n\n// 获取数据 获取xx数据\npub func 获取数据() string { return \"12312\" }\n"
	lib := filepath.Join(dir, "lib", "lib.goo")
	os.WriteFile(lib, []byte(libSrc), 0644)
	src := "package main\nimport \"example.com/pubdoc/lib\"\nfunc main() { _ = lib.获取数据() }\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	c := startNativeTestServer(t, dir)
	t.Cleanup(c.close)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(lib), "languageId": "goo", "version": 1, "text": libSrc}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})

	// Hover on the cross-package call must show the doc comment, not
	// just the definition location: the parser used to drop the Doc
	// of a `pub func`, so hover only showed "defined on line N".
	n := c.request(t, 6, "textDocument/hover", defParams(URI(main), linePos(src, 2, "获取数据")))
	v := hoverValue(t, n)
	if !strings.Contains(v, "获取数据 获取xx数据") {
		t.Fatalf("pub func hover lost the doc comment: %#v", n)
	}
}
