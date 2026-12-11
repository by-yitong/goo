package lsp

import (
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

const nativeTokensFixture = `package main

import "strings"

// 问候语
const 欢迎 = "你好"

type 工具 struct {
	名字 string
	pub 大小 int
}

func 新建工具(名字 string, {大小 int = 1}) 工具 {
	return 工具{名字: 名字, 大小: 大小}
}

func (t 工具) 问候() string {
	return 欢迎 + t.名字
}

func main() {
	工具 := 新建工具("张三", 大小: 2)
	文本 := strings.Join([]string{"a", "b"}, ",")
	数字 := len(文本) + 42
	_ = 工具.问候()
	println(文本, 数字)
}
`

func writeNativeTokensFixture(t *testing.T) (dir, main string) {
	t.Helper()
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/dual\n\ngo 1.27\n"), 0644)
	main = filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(nativeTokensFixture), 0644)
	return dir, main
}

type nativeTok struct{ line, char, length, typ, mods int }

func decodeNativeTokens(t *testing.T, data []any) []nativeTok {
	t.Helper()
	if len(data)%5 != 0 {
		t.Fatalf("token data length %d not a multiple of 5", len(data))
	}
	toks := []nativeTok{}
	line, col := 0, 0
	for i := 0; i+4 < len(data); i += 5 {
		dl := integer(data[i])
		line += dl
		if dl == 0 {
			col += integer(data[i+1])
		} else {
			col = integer(data[i+1])
		}
		toks = append(toks, nativeTok{line, col, integer(data[i+2]), integer(data[i+3]), integer(data[i+4])})
	}
	return toks
}

func indexNth(src, needle string, nth int) int {
	off := -1
	for i := 0; i <= nth; i++ {
		start := 0
		if off >= 0 {
			start = off + len(needle)
		}
		j := strings.Index(src[start:], needle)
		if j < 0 {
			return -1
		}
		off = start + j
	}
	return off
}

func TestNativeTokens(t *testing.T) {
	// The token type constants must stay aligned with the legend in
	// native.go, or the editor highlights the wrong thing.
	for idx, want := range map[int]string{
		semNamespace: "namespace", semType: "type", semTypeParameter: "typeParameter",
		semParameter: "parameter", semVariable: "variable", semProperty: "property",
		semFunction: "function", semMethod: "method", semKeyword: "keyword",
		semComment: "comment", semString: "string", semNumber: "number", semOperator: "operator",
	} {
		if semanticTokenTypes[idx] != want {
			t.Fatalf("legend drift: semanticTokenTypes[%d] = %q, want %q", idx, semanticTokenTypes[idx], want)
		}
	}
	dir, main := writeNativeTokensFixture(t)
	src := nativeTokensFixture
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	n := c.request(t, 7, "textDocument/semanticTokens/full", map[string]any{"textDocument": map[string]any{"uri": URI(main)}})
	if n["error"] != nil {
		t.Fatalf("native=%#v", n)
	}
	data, ok := obj(n["result"])["data"].([]any)
	if !ok || len(data) == 0 {
		t.Fatalf("native semantic tokens empty: %#v", n)
	}
	toks := decodeNativeTokens(t, data)
	lines := strings.Split(src, "\n")
	for _, tk := range toks {
		if tk.line < 0 || tk.line >= len(lines) {
			t.Fatalf("token line out of range: %+v", tk)
		}
		lineLen := len(utf16.Encode([]rune(lines[tk.line])))
		if tk.char < 0 || tk.length <= 0 || tk.char+tk.length > lineLen {
			t.Fatalf("token column out of range: %+v line=%q", tk, lines[tk.line])
		}
		if tk.typ < 0 || tk.typ >= len(semanticTokenTypes) {
			t.Fatalf("token type out of range: %+v", tk)
		}
	}
	at := func(needle string, nth, delta int) nativeTok {
		t.Helper()
		off := indexNth(src, needle, nth)
		if off < 0 {
			t.Fatalf("needle %q not found", needle)
		}
		pos := sourcemap.At(src, off+delta)
		for _, tk := range toks {
			if tk.line == pos.Line && tk.char == pos.Character {
				return tk
			}
		}
		t.Fatalf("no token at %q (line %d char %d)", needle, pos.Line, pos.Character)
		return nativeTok{}
	}
	check := func(needle string, nth, delta, wantTyp int) {
		t.Helper()
		if got := at(needle, nth, delta); got.typ != wantTyp {
			t.Fatalf("token at %q: type %d (%s), want %d (%s)", needle, got.typ, semanticTokenTypes[got.typ], wantTyp, semanticTokenTypes[wantTyp])
		}
	}
	check("package", 0, 0, semKeyword)
	check("新建工具(名字", 0, 0, semFunction)
	check("问候() string", 0, 0, semMethod)
	check("工具 struct", 0, 0, semType)
	check("工具 :=", 0, 0, semVariable)
	check("\"你好\"", 0, 0, semString)
	check("42", 0, 0, semNumber)
	check("// 问候语", 0, 0, semComment)
	check("名字 string, {", 0, 0, semParameter)
	check("strings.Join", 0, 0, semNamespace)
	check("大小: 2", 0, 0, semParameter)
	check("pub 大小", 0, 0, semKeyword)
	check("工具{名字", 0, 0, semType)
	check("名字: 名字", 0, 0, semProperty)
	check(".名字", 0, 1, semProperty)
	check("+ 42", 0, 0, semOperator)
	if got := at("欢迎 +", 0, 0); got.typ != semVariable || got.mods&modReadonly == 0 {
		t.Fatalf("const use token: %+v, want variable+readonly", got)
	}
	if got := at("新建工具(名字", 0, 0); got.mods&modDeclaration == 0 {
		t.Fatalf("function declaration token missing declaration modifier: %+v", got)
	}
	// An empty document still answers with an empty array, not an error.
	empty := filepath.Join(dir, "empty.goo")
	os.WriteFile(empty, []byte(""), 0644)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(empty), "languageId": "goo", "version": 1, "text": ""}})
	n2 := c.request(t, 9, "textDocument/semanticTokens/full", map[string]any{"textDocument": map[string]any{"uri": URI(empty)}})
	if n2["error"] != nil {
		t.Fatalf("empty doc tokens: %#v", n2)
	}
	if data, ok := obj(n2["result"])["data"].([]any); !ok || len(data) != 0 {
		t.Fatalf("empty doc tokens: %#v", n2)
	}
}

func TestNativeTokensInlayHints(t *testing.T) {
	dir, main := writeNativeTokensFixture(t)
	src := nativeTokensFixture
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	end := sourcemap.At(src, len(src))
	n := c.request(t, 8, "textDocument/inlayHint", map[string]any{
		"textDocument": map[string]any{"uri": URI(main)},
		"range":        map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": end},
	})
	if n["error"] != nil {
		t.Fatalf("native=%#v", n)
	}
	hints, _ := n["result"].([]any)
	if len(hints) == 0 {
		t.Fatalf("native inlay hints empty: %#v", n)
	}
	find := func(line, char int) map[string]any {
		t.Helper()
		for _, h := range hints {
			pos := decodePosition(obj(h)["position"])
			if pos.Line == line && pos.Character == char {
				return obj(h)
			}
		}
		t.Fatalf("no hint at %d:%d: %#v", line, char, hints)
		return nil
	}
	checkLabel := func(off int, want string) {
		t.Helper()
		pos := sourcemap.At(src, off)
		if got := text(find(pos.Line, pos.Character)["label"]); got != want {
			t.Fatalf("hint at offset %d: label %q, want %q", off, got, want)
		}
	}
	// Parameter names at positional call arguments. The named argument
	// (大小: 2) already shows its name, so it gets no hint.
	checkLabel(strings.Index(src, "\"张三\""), "名字:")
	checkLabel(strings.Index(src, "[]string{"), "elems:")
	checkLabel(strings.Index(src, "\",\")"), "sep:")
	// Inferred types after := names.
	checkLabel(strings.Index(src, "文本 :=")+len("文本"), "string")
	checkLabel(strings.Index(src, "数字 :=")+len("数字"), "int")
	checkLabel(strings.Index(src, "工具 :=")+len("工具"), "工具")
	// Every hint lies inside the requested range.
	for _, h := range hints {
		pos := decodePosition(obj(h)["position"])
		if pos.Line < 0 || pos.Line > end.Line || (pos.Line == end.Line && pos.Character > end.Character) {
			t.Fatalf("hint outside requested range: %#v", h)
		}
	}
}

// A pub declaration is renamed Goo_<name> by lowering; its written name
// must still classify as a function at the declaration and call sites,
// not fall back to variable.
func TestNativeTokensPubFuncName(t *testing.T) {
	c := testClient(t)
	src := "package main\n\npub func 绘制线条(x int, y int, {width int = 1, color string = \"black\"}) {\n}\n\nfunc main() {\n\t绘制线条(1, 2)\n}\n"
	uri := c.open("main.goo", src)
	m := c.request("textDocument/semanticTokens/full", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	data, _ := obj(m["result"])["data"].([]any)
	toks := decodeNativeTokens(t, data)
	find := func(line, char int) nativeTok {
		for _, tok := range toks {
			if tok.line == line && tok.char == char {
				return tok
			}
		}
		t.Fatalf("no token at %d:%d in %v", line, char, toks)
		return nativeTok{}
	}
	decl := find(2, 9) // 绘制线条 in `pub func 绘制线条`
	if decl.typ != semFunction || decl.mods&modDeclaration == 0 {
		t.Fatalf("pub func decl token = %+v, want function+declaration", decl)
	}
	use := find(6, 1) // 绘制线条(1, 2) call site
	if use.typ != semFunction {
		t.Fatalf("pub func call token = %+v, want function", use)
	}
}

// yield is a keyword the scanner sees as an identifier; without a
// classifier override it fell back to variable colouring. null and
// the Json type name are rewritten away by lowering and likewise
// need name-based classification.
func TestNativeTokensYieldNullJson(t *testing.T) {
	c := testClient(t)
	src := "package main\n\nfunc 获取(ok bool) (string, error) {\n\tif ok {\n\t\treturn \"ok\", nil\n\t}\n\treturn \"\", nil\n}\n\nfunc 演示() (string, error) {\n\tres := 获取(false) catch (err) {\n\t\tyield \"backup\"\n\t}\n\treturn res, nil\n}\n\nfunc main() {\n\tvar data Json = {\"extra\": null}\n\tprintln(data.Exists())\n}\n"
	uri := c.open("main.goo", src)
	m := c.request("textDocument/semanticTokens/full", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	data, _ := obj(m["result"])["data"].([]any)
	toks := decodeNativeTokens(t, data)
	find := func(line, char int) nativeTok {
		for _, tok := range toks {
			if tok.line == line && tok.char == char {
				return tok
			}
		}
		t.Fatalf("no token at %d:%d in %v", line, char, toks)
		return nativeTok{}
	}
	if tok := find(11, 2); tok.typ != semKeyword { // yield
		t.Fatalf("yield token = %+v, want keyword", tok)
	}
	if tok := find(17, 10); tok.typ != semType { // Json
		t.Fatalf("Json token = %+v, want type", tok)
	}
	if tok := find(17, 27); tok.typ != semKeyword { // null
		t.Fatalf("null token = %+v, want keyword", tok)
	}
}
