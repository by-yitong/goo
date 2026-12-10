package lsp

import (
	"os"
	"path/filepath"
	"testing"
)

const nativeSymbolMain = "package main\n\n// 点表示一个坐标。\npub type 点 struct {\n\tpub 横 int\n\t纵 int\n}\n\nfunc (p 点) 移动() {}\n\npub var 计数 int = 1\n\npub const 限额 = 100\n\npub func 问好() string { return \"hello\" }\n\nfunc main() {}\n"

func symbolNames(value any) map[string]bool {
	out := map[string]bool{}
	var visit func([]any)
	visit = func(list []any) {
		for _, v := range list {
			sym := obj(v)
			out[text(sym["name"])] = true
			if children, ok := sym["children"].([]any); ok {
				visit(children)
			}
		}
	}
	if list, ok := value.([]any); ok {
		visit(list)
	}
	return out
}

func topLevelNames(value any) []string {
	names := []string{}
	if list, ok := value.([]any); ok {
		for _, v := range list {
			names = append(names, text(obj(v)["name"]))
		}
	}
	return names
}

func findSymbol(value any, name string) map[string]any {
	var found map[string]any
	var visit func([]any)
	visit = func(list []any) {
		for _, v := range list {
			sym := obj(v)
			if text(sym["name"]) == name && found == nil {
				found = sym
			}
			if children, ok := sym["children"].([]any); ok {
				visit(children)
			}
		}
	}
	if list, ok := value.([]any); ok {
		visit(list)
	}
	return found
}

const nativeSymbolMethodFirst = "package main\n\nfunc (p 点) 移动() {}\n\npub type 点 struct {\n\tpub 横 int\n\t纵 int\n}\n\nfunc main() {}\n"

const nativeSymbolShorthandMain = "package main\n\nstruct Result { 名称 string; 代码 int }\n\nfunc main() { var x Result; println(x.名称) }\n"

func TestNativeDocumentSymbolStructShorthand(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/native-sym-shorthand\n\ngo 1.27\n"), 0644)
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(nativeSymbolShorthandMain), 0644)
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": nativeSymbolShorthandMain}})

	// The shorthand struct is a top-level symbol with its fields as
	// children, just like the long form `type Result struct { ... }`.
	n := c.request(t, 10, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": URI(main)}})
	if n["error"] != nil {
		t.Fatalf("native documentSymbol (struct shorthand): %#v", n)
	}
	assertDocumentSymbols(t, n["result"], nativeSymbolShorthandMain)
	top := topLevelNames(n["result"])
	found := false
	for _, name := range top {
		if name == "Result" {
			found = true
		}
	}
	if !found {
		t.Fatalf("native symbols lost shorthand Result: %#v", n["result"])
	}
	result := findSymbol(n["result"], "Result")
	if result == nil {
		t.Fatal("native symbols lost Result")
	}
	children := symbolNames(obj(result)["children"])
	if !children["名称"] || !children["代码"] {
		t.Fatalf("Result children: %#v", result["children"])
	}
}

func TestNativeDocumentSymbolMethodBeforeType(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/native-sym-first\n\ngo 1.27\n"), 0644)
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(nativeSymbolMethodFirst), 0644)
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": nativeSymbolMethodFirst}})

	// The method is declared before its receiver type: it must still
	// nest under the type instead of falling back to the top level.
	n := c.request(t, 10, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": URI(main)}})
	if n["error"] != nil {
		t.Fatalf("native documentSymbol (method first): %#v", n)
	}
	assertDocumentSymbols(t, n["result"], nativeSymbolMethodFirst)
	for _, name := range topLevelNames(n["result"]) {
		if name == "移动" {
			t.Fatalf("移动 fell back to top level: %#v", n["result"])
		}
	}
	point := findSymbol(n["result"], "点")
	if point == nil {
		t.Fatal("native symbols lost 点")
	}
	children := symbolNames(obj(point)["children"])
	if !children["横"] || !children["纵"] || !children["移动"] {
		t.Fatalf("点 children: %#v", point["children"])
	}
}

func TestNativeDocumentSymbol(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/native-sym\n\ngo 1.27\n"), 0644)
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(nativeSymbolMain), 0644)
	fixture, err := os.ReadFile(filepath.Join("..", "..", "examples", "basic", "main.goo"))
	if err != nil {
		t.Fatal(err)
	}
	basic := filepath.Join(dir, "basic", "main.goo")
	os.MkdirAll(filepath.Dir(basic), 0755)
	os.WriteFile(basic, fixture, 0644)
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": nativeSymbolMain}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(basic), "languageId": "goo", "version": 1, "text": string(fixture)}})

	// main.goo: same invariants as assertDocumentSymbols, plus the
	// structure (struct fields and the method nested under the type).
	n := c.request(t, 10, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": URI(main)}})
	if n["error"] != nil {
		t.Fatalf("native documentSymbol: %#v", n)
	}
	assertDocumentSymbols(t, n["result"], nativeSymbolMain)
	want := []string{"点", "横", "纵", "移动", "计数", "限额", "问好", "main"}
	nativeNames := symbolNames(n["result"])
	for _, name := range want {
		if !nativeNames[name] {
			t.Fatalf("native symbols lost %q: %#v", name, n["result"])
		}
	}
	point := findSymbol(n["result"], "点")
	if point == nil {
		t.Fatal("native symbols lost 点")
	}
	children := symbolNames(obj(point)["children"])
	if !children["横"] || !children["纵"] || !children["移动"] {
		t.Fatalf("点 children: %#v", point["children"])
	}
	// The range of a pub declaration starts at the pub keyword: the
	// symbol for 问好 spans the pub on its line.
	hello := findSymbol(n["result"], "问好")
	r := decodeRange(hello["range"])
	if r.Start.Line != 14 || r.Start.Character != 0 {
		t.Fatalf("问好 range starts at %#v, want line 11 col 0", r.Start)
	}

	// examples/basic/main.goo: same invariants, same top-level names.
	n = c.request(t, 11, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": URI(basic)}})
	if n["error"] != nil {
		t.Fatalf("native documentSymbol (basic): %#v", n)
	}
	assertDocumentSymbols(t, n["result"], string(fixture))
	basicWant := []string{"绘制线条", "Column", "获取数据", "演示", "main"}
	nativeNames = symbolNames(n["result"])
	for _, name := range basicWant {
		if !nativeNames[name] {
			t.Fatalf("native basic symbols lost %q: %#v", name, n["result"])
		}
	}
}
