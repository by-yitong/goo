package lsp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goo/internal/sourcemap"
)

const nativeCompletionMain = "package main\n\nimport \"example.com/native/utils\"\n\n// 画一条线。\npub func 绘制线条(x int, y int, {宽度 int = 1, 颜色 string = \"black\"}) {}\n\nfunc 问候() string { return \"hello\" }\n\nfunc main() {\n\tprintln(问候())\n\tutils.获取数据()\n\t_ = 问\n\t_ = hzxt\n\t绘制线条(1, 2, 宽)\n\t_ = utils.获\n}\n"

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

func completionAt(t *testing.T, d *dual, id int, uri, src string, offset int) (Message, Message) {
	t.Helper()
	return d.request(t, id, "textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     sourcemap.At(src, offset),
	})
}

func TestNativeCompletion(t *testing.T) {
	dir, uris := writeNativeCompletionFixture(t)
	d := startDual(t, dir)
	mainURI := uris["main.goo"]
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uris["utils/utils.goo"], "languageId": "goo", "version": 1, "text": nativeCompletionUtils}})
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": mainURI, "languageId": "goo", "version": 1, "text": nativeCompletionMain}})
	src := nativeCompletionMain

	// Chinese function name, completed from a Chinese prefix.
	_, n := completionAt(t, d, 10, mainURI, src, strings.Index(src, "_ = 问")+len("_ = 问"))
	if n["error"] != nil {
		t.Fatalf("native completion (问): %#v", n)
	}
	if _, ok := completionLabels(n)["问候"]; !ok {
		t.Fatalf("native completion lost 问候: %#v", n)
	}

	// Pinyin completion: hzxt -> 绘制线条 (same shape as the gopls
	// server test, which asserts the same label from its backend).
	g, n := completionAt(t, d, 11, mainURI, src, strings.Index(src, "_ = hzxt")+len("_ = hzxt"))
	if _, ok := completionLabels(n)["绘制线条"]; !ok {
		t.Fatalf("native pinyin completion lost 绘制线条: %#v", n)
	}
	if _, ok := completionLabels(g)["绘制线条"]; !ok {
		t.Fatalf("gopls pinyin completion lost 绘制线条: %#v", g)
	}
	// The native item must replace exactly the typed query.
	item := completionLabels(n)["绘制线条"]
	edit := obj(obj(item)["textEdit"])
	r := decodeRange(edit["range"])
	if sourcemap.Offset(src, r.End)-sourcemap.Offset(src, r.Start) != 4 || text(edit["newText"]) != "绘制线条" {
		t.Fatalf("native pinyin completion edit: %#v", item)
	}

	// Named argument of 绘制线条, completed from a Chinese prefix.
	_, n = completionAt(t, d, 12, mainURI, src, strings.Index(src, "绘制线条(1, 2, 宽)")+len("绘制线条(1, 2, 宽)"))
	item, ok := completionLabels(n)["宽度"]
	if !ok {
		t.Fatalf("native named-argument completion lost 宽度: %#v", n)
	}
	if got := text(obj(obj(item)["textEdit"])["newText"]); got != "宽度: " {
		t.Fatalf("native named-argument insertion: %q", got)
	}

	// Cross-package member: utils.获 -> 获取数据 under its source name.
	_, n = completionAt(t, d, 13, mainURI, src, strings.Index(src, "_ = utils.获")+len("_ = utils.获"))
	if _, ok := completionLabels(n)["获取数据"]; !ok {
		t.Fatalf("native cross-package completion lost 获取数据: %#v", n)
	}

	// Import path completion, with the caret inside a partial path.
	partial := strings.Replace(src, `import "example.com/native/utils"`, `import "example.com/native/uti"`, 1)
	d.send(0, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": mainURI, "version": 2}, "contentChanges": []any{map[string]any{"text": partial}}})
	_, n = completionAt(t, d, 14, mainURI, partial, strings.Index(partial, `import "example.com/native/uti"`)+len(`import "example.com/native/uti`))
	if n["error"] != nil {
		t.Fatalf("native import-path completion: %#v", n)
	}
	if _, ok := completionLabels(n)["example.com/native/utils"]; !ok {
		t.Fatalf("native import-path completion lost utils path: %#v", n)
	}
}

func TestNativeCompletionResolve(t *testing.T) {
	dir, uris := writeNativeCompletionFixture(t)
	d := startDual(t, dir)
	mainURI := uris["main.goo"]
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uris["utils/utils.goo"], "languageId": "goo", "version": 1, "text": nativeCompletionUtils}})
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": mainURI, "languageId": "goo", "version": 1, "text": nativeCompletionMain}})
	src := nativeCompletionMain
	_, n := completionAt(t, d, 10, mainURI, src, strings.Index(src, "_ = hzxt")+len("_ = hzxt"))
	item, ok := completionLabels(n)["绘制线条"]
	if !ok {
		t.Fatalf("no 绘制线条 item to resolve: %#v", n)
	}
	_, resolved := d.request(t, 11, "completionItem/resolve", item)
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
	_, n = completionAt(t, d, 12, mainURI, src, strings.Index(src, "_ = utils.获")+len("_ = utils.获"))
	item, ok = completionLabels(n)["获取数据"]
	if !ok {
		t.Fatalf("no 获取数据 item to resolve: %#v", n)
	}
	_, resolved = d.request(t, 13, "completionItem/resolve", item)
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
