package lsp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goo/internal/sourcemap"
)

const nativeCompletionMain = "package main\n\nimport \"example.com/native/utils\"\n\n// 画一条线。\npub func 绘制线条(x int, y int, {宽度 int = 1, 颜色 string = \"black\"}) {}\n\nfunc 问候() string { return \"hello\" }\n\ntype Result struct { 名称 string; 代码 int }\n\nfunc main() {\n\tprintln(问候())\n\tutils.获取数据()\n\t_ = 问\n\t_ = hzxt\n\t绘制线条(1, 2, 宽)\n\t_ = utils.获\n\t_ = Result{名}\n\t_ = Result{}\n\t_ = &Result{}\n\tvar x Res\n}\n"

const nativeCompletionUtils = "package utils\n\n// 取远端数据。\npub func 获取数据() string { return \"ok\" }\n\npub func 绘制线条() {}\n"

func writeNativeCompletionFixture(t *testing.T) (string, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/native\n\ngo 1.27\n"), 0644)
	os.MkdirAll(filepath.Join(dir, "utils"), 0755)
	files := map[string]string{
		"utils/utils.goo": nativeCompletionUtils,
		"main.goo":        nativeCompletionMain,
	}
	uris := map[string]string{}
	for rel, src := range files {
		name := filepath.Join(dir, rel)
		os.WriteFile(name, []byte(src), 0644)
		uris[rel] = URI(name)
	}
	return dir, uris
}

func completionLabels(m Message) map[string]map[string]any {
	out := map[string]map[string]any{}
	items, _ := obj(m["result"])["items"].([]any)
	for _, v := range items {
		item := obj(v)
		out[text(item["label"])] = item
	}
	return out
}

func completionAt(t *testing.T, c *nativeTestClient, id int, uri, src string, offset int) Message {
	t.Helper()
	return c.request(t, id, "textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     sourcemap.At(src, offset),
	})
}

func TestNativeCompletion(t *testing.T) {
	dir, uris := writeNativeCompletionFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	mainURI := uris["main.goo"]
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uris["utils/utils.goo"], "languageId": "goo", "version": 1, "text": nativeCompletionUtils}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": mainURI, "languageId": "goo", "version": 1, "text": nativeCompletionMain}})
	src := nativeCompletionMain

	// Chinese function name, completed from a Chinese prefix.
	n := completionAt(t, c, 10, mainURI, src, strings.Index(src, "_ = 问")+len("_ = 问"))
	if n["error"] != nil {
		t.Fatalf("native completion (问): %#v", n)
	}
	if _, ok := completionLabels(n)["问候"]; !ok {
		t.Fatalf("native completion lost 问候: %#v", n)
	}

	// Pinyin completion: hzxt -> 绘制线条.
	n = completionAt(t, c, 11, mainURI, src, strings.Index(src, "_ = hzxt")+len("_ = hzxt"))
	if _, ok := completionLabels(n)["绘制线条"]; !ok {
		t.Fatalf("native pinyin completion lost 绘制线条: %#v", n)
	}
	// The native item must replace exactly the typed query, and a
	// function completion brings its call parentheses.
	item := completionLabels(n)["绘制线条"]
	edit := obj(obj(item)["textEdit"])
	r := decodeRange(edit["range"])
	if sourcemap.Offset(src, r.End)-sourcemap.Offset(src, r.Start) != 4 || text(edit["newText"]) != "绘制线条($0)" {
		t.Fatalf("native pinyin completion edit: %#v", item)
	}

	// Named argument of 绘制线条, completed from a Chinese prefix.
	n = completionAt(t, c, 12, mainURI, src, strings.Index(src, "绘制线条(1, 2, 宽)")+len("绘制线条(1, 2, 宽)"))
	item, ok := completionLabels(n)["宽度"]
	if !ok {
		t.Fatalf("native named-argument completion lost 宽度: %#v", n)
	}
	if got := text(obj(obj(item)["textEdit"])["newText"]); got != "宽度: " {
		t.Fatalf("native named-argument insertion: %q", got)
	}

	// Cross-package member: utils.获 -> 获取数据 under its source name.
	n = completionAt(t, c, 13, mainURI, src, strings.Index(src, "_ = utils.获")+len("_ = utils.获"))
	if _, ok := completionLabels(n)["获取数据"]; !ok {
		t.Fatalf("native cross-package completion lost 获取数据: %#v", n)
	}

	// Struct literal fields: Result{名 -> 名称, inserted as `名称: `.
	n = completionAt(t, c, 15, mainURI, src, strings.Index(src, "Result{名")+len("Result{名"))
	item, ok = completionLabels(n)["名称"]
	if !ok {
		t.Fatalf("native struct-literal completion lost 名称: %#v", n)
	}
	if got := text(obj(obj(item)["textEdit"])["newText"]); got != "名称: " {
		t.Fatalf("native struct-literal insertion: %q", got)
	}
	if integer(item["kind"]) != 5 {
		t.Fatalf("native struct-literal kind: %#v", item)
	}
	if got := text(item["detail"]); got != "string" {
		t.Fatalf("native struct-literal detail: %q", got)
	}
	if _, ok := completionLabels(n)["代码"]; ok {
		t.Fatalf("native struct-literal completion should filter 代码 for query 名: %#v", n)
	}

	// Empty query inside the braces lists every field.
	n = completionAt(t, c, 16, mainURI, src, strings.Index(src, "Result{}")+len("Result{"))
	for _, want := range []string{"名称", "代码"} {
		if _, ok := completionLabels(n)[want]; !ok {
			t.Fatalf("native struct-literal completion lost %s: %#v", want, n)
		}
	}

	// Pointer literal: &Result{ completes the same fields.
	n = completionAt(t, c, 17, mainURI, src, strings.Index(src, "&Result{}")+len("&Result{"))
	for _, want := range []string{"名称", "代码"} {
		if _, ok := completionLabels(n)[want]; !ok {
			t.Fatalf("native pointer struct-literal completion lost %s: %#v", want, n)
		}
	}

	// Struct-shorthand type: `var x Res` completes to Result, declared
	// below as `struct Result { ... }` rather than `type Result struct`.
	n = completionAt(t, c, 18, mainURI, src, strings.Index(src, "var x Res")+len("var x Res"))
	if _, ok := completionLabels(n)["Result"]; !ok {
		t.Fatalf("native struct-shorthand completion lost Result: %#v", n)
	}

	// Import path completion, with the caret inside a partial path.
	partial := strings.Replace(src, `import "example.com/native/utils"`, `import "example.com/native/uti"`, 1)
	c.send(0, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": mainURI, "version": 2}, "contentChanges": []any{map[string]any{"text": partial}}})
	n = completionAt(t, c, 14, mainURI, partial, strings.Index(partial, `import "example.com/native/uti"`)+len(`import "example.com/native/uti`))
	if n["error"] != nil {
		t.Fatalf("native import-path completion: %#v", n)
	}
	if _, ok := completionLabels(n)["example.com/native/utils"]; !ok {
		t.Fatalf("native import-path completion lost utils path: %#v", n)
	}
}

func TestNativeCompletionResolve(t *testing.T) {
	dir, uris := writeNativeCompletionFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	mainURI := uris["main.goo"]
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uris["utils/utils.goo"], "languageId": "goo", "version": 1, "text": nativeCompletionUtils}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": mainURI, "languageId": "goo", "version": 1, "text": nativeCompletionMain}})
	src := nativeCompletionMain
	n := completionAt(t, c, 10, mainURI, src, strings.Index(src, "_ = hzxt")+len("_ = hzxt"))
	item, ok := completionLabels(n)["绘制线条"]
	if !ok {
		t.Fatalf("no 绘制线条 item to resolve: %#v", n)
	}
	resolved := c.request(t, 11, "completionItem/resolve", item)
	if resolved["error"] != nil {
		t.Fatalf("native resolve: %#v", resolved)
	}
	got := obj(resolved["result"])
	if want := "func 绘制线条(x int, y int, {宽度 int = 1, 颜色 string = \"black\"})"; text(got["detail"]) != want {
		t.Fatalf("native resolve detail: %q, want %q", text(got["detail"]), want)
	}
	if doc := text(obj(got["documentation"])["value"]); !strings.Contains(doc, "画一条线") {
		t.Fatalf("native resolve documentation: %#v", got["documentation"])
	}

	// A cross-package member resolves from the other package's function.
	n = completionAt(t, c, 12, mainURI, src, strings.Index(src, "_ = utils.获")+len("_ = utils.获"))
	item, ok = completionLabels(n)["获取数据"]
	if !ok {
		t.Fatalf("no 获取数据 item to resolve: %#v", n)
	}
	resolved = c.request(t, 13, "completionItem/resolve", item)
	if resolved["error"] != nil {
		t.Fatalf("native resolve (cross-package): %#v", resolved)
	}
	got = obj(resolved["result"])
	if want := "func 获取数据() string"; text(got["detail"]) != want {
		t.Fatalf("native resolve detail (cross-package): %q, want %q", text(got["detail"]), want)
	}
	if doc := text(obj(got["documentation"])["value"]); !strings.Contains(doc, "取远端数据") {
		t.Fatalf("native resolve documentation (cross-package): %#v", got["documentation"])
	}
}

func TestNativeCompletionStdlibMembers(t *testing.T) {
	// `fmt.` member completion comes from the type-checked fmt package.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/stdlib\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	src := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.\n}\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	n := completionAt(t, c, 20, URI(main), src, strings.Index(src, "fmt.")+len("fmt."))
	if n["error"] != nil {
		t.Fatalf("native stdlib completion: %#v", n)
	}
	for _, want := range []string{"Println", "Printf", "Print"} {
		if _, ok := completionLabels(n)[want]; !ok {
			t.Fatalf("native stdlib completion lost %s: %#v", want, completionLabels(n))
		}
	}
	// A second completion after an edit reuses the loader's cached
	// fmt check instead of re-type-checking it from source.
	src2 := strings.Replace(src, "\tfmt.\n", "\tfmt.P\n", 1)
	c.send(0, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": URI(main), "version": 2}, "contentChanges": []any{map[string]any{"text": src2}}})
	n = completionAt(t, c, 21, URI(main), src2, strings.Index(src2, "fmt.P")+len("fmt.P"))
	if n["error"] != nil {
		t.Fatalf("native stdlib completion after change: %#v", n)
	}
	for _, want := range []string{"Println", "Printf"} {
		if _, ok := completionLabels(n)[want]; !ok {
			t.Fatalf("native stdlib completion after change lost %s: %#v", want, completionLabels(n))
		}
	}
}

func TestNativeCompletionIncrementalDot(t *testing.T) {
	// The editor types "." as an incremental didChange (a range plus
	// one character), not as full text in didOpen: the member completion
	// must still see the dot. Covers both LF and CRLF documents — the
	// Windows case is CRLF.
	for _, crlf := range []bool{false, true} {
		name := "LF"
		if crlf {
			name = "CRLF"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/crlf\n\ngo 1.27\n"), 0644)
			main := filepath.Join(dir, "main.goo")
			lfSrc := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt\n}\n"
			src := lfSrc
			if crlf {
				src = strings.ReplaceAll(lfSrc, "\n", "\r\n")
			}
			os.WriteFile(main, []byte(src), 0644)
			uri := URI(main)
			c := startNativeTestServer(t, dir)
			defer c.close()
			c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "goo", "version": 1, "text": src}})
			// Type "." after fmt: line 5 (0-based), character 4 (tab + fmt).
			pos := map[string]any{"line": 5, "character": 4}
			c.send(0, "textDocument/didChange", map[string]any{
				"textDocument":   map[string]any{"uri": uri, "version": 2},
				"contentChanges": []any{map[string]any{"range": map[string]any{"start": pos, "end": pos}, "text": "."}},
			})
			n := c.request(t, 10, "textDocument/completion", map[string]any{
				"textDocument": map[string]any{"uri": uri},
				"position":     map[string]any{"line": 5, "character": 5},
				"context":      map[string]any{"triggerKind": 2, "triggerCharacter": "."},
			})
			if n["error"] != nil {
				t.Fatalf("completion error: %#v", n)
			}
			if _, ok := completionLabels(n)["Println"]; !ok {
				t.Fatalf("incremental fmt. completion lost Println (%s): %#v", name, n)
			}
		})
	}
}

func TestNativeCompletionBasicTyping(t *testing.T) {
	// The real examples/basic file (Json literal, catch/yield, trailing
	// block, named args), typed keystroke by keystroke the way VS Code
	// sends it: Enter, Tab, f, m, t, ., then completion after the dot.
	src, err := os.ReadFile(filepath.Join("..", "..", "examples", "basic", "main.goo"))
	if err != nil {
		t.Skip("examples/basic/main.goo not present: " + err.Error())
	}
	utilsSrc, err := os.ReadFile(filepath.Join("..", "..", "examples", "basic", "utils", "utils.goo"))
	if err != nil {
		t.Skip("examples/basic/utils/utils.goo not present: " + err.Error())
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module basic\n\ngo 1.27.4\n"), 0644)
	os.MkdirAll(filepath.Join(dir, "utils"), 0755)
	os.WriteFile(filepath.Join(dir, "main.goo"), src, 0644)
	os.WriteFile(filepath.Join(dir, "utils", "utils.goo"), utilsSrc, 0644)
	mainURI := URI(filepath.Join(dir, "main.goo"))
	utilsURI := URI(filepath.Join(dir, "utils", "utils.goo"))
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": utilsURI, "languageId": "goo", "version": 1, "text": string(utilsSrc)}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": mainURI, "languageId": "goo", "version": 1, "text": string(src)}})
	lines := strings.Split(string(src), "\n")
	stmtLine := -1
	for i, ln := range lines {
		if strings.Contains(ln, "utils.获取数据()") {
			stmtLine = i
		}
	}
	if stmtLine < 0 {
		t.Fatal("statement line not found")
	}
	line, char := stmtLine, len([]rune(lines[stmtLine]))
	version := 1
	for _, s := range []string{"\n", "\t", "f", "m", "t", "."} {
		version++
		pos := map[string]any{"line": line, "character": char}
		c.send(0, "textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": mainURI, "version": version},
			"contentChanges": []any{map[string]any{"range": map[string]any{"start": pos, "end": pos}, "text": s}},
		})
		if s == "\n" {
			line, char = line+1, 0
		} else {
			char++
		}
	}
	n := c.request(t, 101, "textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": mainURI},
		"position":     map[string]any{"line": line, "character": char},
		"context":      map[string]any{"triggerKind": 2, "triggerCharacter": "."},
	})
	if n["error"] != nil {
		t.Fatalf("completion error: %#v", n)
	}
	if _, ok := completionLabels(n)["Println"]; !ok {
		t.Fatalf("real-basic fmt. completion lost Println: %#v", n)
	}
}
