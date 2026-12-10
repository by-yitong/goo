package lsp

import (
	"go/ast"
	"go/types"
	"goo/internal/compiler"
	"goo/internal/project"
	"goo/internal/sourcemap"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// startNativeOnly boots a server with no gopls behind it, so a reply
// proves the native handler answered instead of falling back to gopls:
// a decline comes back as error -32002 instead of a gopls answer.
func startNativeOnly(t *testing.T, dir string) *nativeTestClient {
	t.Helper()
	t.Setenv("GOO_GOPLS", "/definitely/not/gopls")
	c := startNativeTestServer(t, dir, true)
	t.Cleanup(c.close)
	return c
}

// Dual-path tests for the native references / rename / workspaceSymbol /
// callHierarchy handlers: the same request goes to the gopls backend and
// to the native backend, and the native reply must carry the same edits
// and locations in .goo coordinates.

// writeRefsFixture builds a two-package module with no .go files, so the
// native rename path is allowed to answer.
func writeRefsFixture(t *testing.T) (dir, main, lib string, src, libSrc string) {
	t.Helper()
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/refs\n\ngo 1.27\n"), 0644)
	os.Mkdir(filepath.Join(dir, "lib"), 0755)
	libSrc = "package lib\n\npub func 公开函数() {}\n"
	lib = filepath.Join(dir, "lib", "lib.goo")
	os.WriteFile(lib, []byte(libSrc), 0644)
	src = "package main; import \"example.com/refs/lib\"\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()); lib.公开函数() }\n"
	main = filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	return dir, main, lib, src, libSrc
}

func openRefsFixture(d *dual, main string, src string) {
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
}

// renameEdits flattens a WorkspaceEdit's documentChanges into
// uri -> list of (range, newText).
func renameEdits(t *testing.T, m Message) map[string][]map[string]any {
	t.Helper()
	if m["error"] != nil || m["result"] == nil {
		t.Fatalf("rename reply: %#v", m)
	}
	docs, _ := obj(m["result"])["documentChanges"].([]any)
	out := map[string][]map[string]any{}
	for _, entry := range docs {
		doc := obj(entry)
		uri := text(obj(doc["textDocument"])["uri"])
		edits, _ := doc["edits"].([]any)
		for _, e := range edits {
			out[uri] = append(out[uri], obj(e))
		}
	}
	return out
}

func TestNativeReferencesGoFiles(t *testing.T) {
	// References must also return occurrences in module .go files, where
	// the symbol is spelled with its generated Goo_ name.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/lsp\n\ngo 1.27\n"), 0644)
	goSource := "package main\nfunc FromGo() string { return Goo_问好() }\n"
	goName := filepath.Join(dir, "helper.go")
	os.WriteFile(goName, []byte(goSource), 0644)
	src := "package main\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()) }\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	c := startNativeOnly(t, dir)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSource}})
	pos := sourcemap.At(src, strings.LastIndex(src, "问好"))
	c.send(7, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "context": map[string]any{"includeDeclaration": true}})
	m := c.wait(7)
	if m["error"] != nil {
		t.Fatalf("native references: %#v", m)
	}
	list, _ := m["result"].([]any)
	if len(list) != 3 {
		t.Fatalf("references with .go file: %#v", m)
	}
	// Declaration first, then by file and position.
	uris := []string{URI(main), URI(goName), URI(main)}
	for i, v := range list {
		if got := text(obj(v)["uri"]); got != uris[i] {
			t.Fatalf("reference %d uri = %s, want %s: %#v", i, got, uris[i], m)
		}
	}
	// The .go location selects the generated spelling.
	r := decodeRange(obj(list[1])["range"])
	a, b := sourcemap.Offset(goSource, r.Start), sourcemap.Offset(goSource, r.End)
	if goSource[a:b] != "Goo_问好" {
		t.Fatalf(".go reference selects %q: %#v", goSource[a:b], m)
	}
	// Without the declaration, both uses remain.
	c.send(8, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "context": map[string]any{"includeDeclaration": false}})
	m = c.wait(8)
	list, _ = m["result"].([]any)
	if len(list) != 2 {
		t.Fatalf("references without declaration: %#v", m)
	}
}

func TestNativeRefs(t *testing.T) {
	dir, main, lib, src, _ := writeRefsFixture(t)
	d := startDual(t, dir)
	openRefsFixture(d, main, src)
	pos := sourcemap.At(src, strings.LastIndex(src, "问好"))

	g, n := d.request(t, 7, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "context": map[string]any{"includeDeclaration": true}})
	for name, m := range map[string]Message{"gopls": g, "native": n} {
		list, _ := m["result"].([]any)
		if len(list) < 2 {
			t.Fatalf("%s references: %#v", name, m)
		}
		for _, v := range list {
			loc := obj(v)
			if !strings.HasSuffix(text(loc["uri"]), ".goo") {
				t.Fatalf("%s reference leaked a non-.goo URI: %#v", name, m)
			}
		}
	}
	// Without the declaration there is exactly one use in main.goo.
	_, n2 := d.request(t, 8, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "context": map[string]any{"includeDeclaration": false}})
	list, _ := n2["result"].([]any)
	if len(list) != 1 {
		t.Fatalf("native references without declaration: %#v", n2)
	}
	_ = lib
}

func TestNativeRename(t *testing.T) {
	dir, main, lib, src, _ := writeRefsFixture(t)
	d := startDual(t, dir)
	openRefsFixture(d, main, src)

	// Same-file rename: declaration + use, both in main.goo, source name.
	pos := sourcemap.At(src, strings.LastIndex(src, "问好"))
	g, n := d.request(t, 3, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "newName": "欢迎"})
	gedits, nedits := renameEdits(t, g), renameEdits(t, n)
	if len(gedits[URI(main)]) != 2 || len(nedits[URI(main)]) != 2 {
		t.Fatalf("same-file rename counts gopls=%v native=%v", gedits, nedits)
	}
	for _, e := range nedits[URI(main)] {
		if text(e["newText"]) != "欢迎" {
			t.Fatalf("native rename newText: %#v", e)
		}
		r := decodeRange(e["range"])
		a, b := sourcemap.Offset(src, r.Start), sourcemap.Offset(src, r.End)
		if src[a:b] != "问好" {
			t.Fatalf("native rename range selects %q: %#v", src[a:b], e)
		}
	}

	// Cross-package rename: declaration in lib.goo + use in main.goo.
	crossPos := sourcemap.At(src, strings.LastIndex(src, "公开函数"))
	g, n = d.request(t, 10, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": crossPos, "newName": "重新命名"})
	gedits, nedits = renameEdits(t, g), renameEdits(t, n)
	count := func(edits map[string][]map[string]any) int {
		total := 0
		for _, list := range edits {
			for _, e := range list {
				if text(e["newText"]) != "重新命名" {
					t.Fatalf("rename newText: %#v", e)
				}
				total++
			}
		}
		return total
	}
	if count(gedits) < 2 || count(nedits) < 2 {
		t.Fatalf("cross-package rename counts gopls=%v native=%v", gedits, nedits)
	}
	if len(nedits[URI(lib)]) != 1 || len(nedits[URI(main)]) != 1 {
		t.Fatalf("cross-package rename files: %#v", nedits)
	}
}

func TestNativeRenameGoFallback(t *testing.T) {
	// The symbol is also referenced from a .go file, so the native
	// handler must decline and gopls must rename the Go side with the
	// generated Goo_ name. Same fixture shape as TestGoplsDefinitionAndRename.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/lsp\n\ngo 1.27\n"), 0644)
	goSource := "package main\nfunc FromGo() string { return Goo_问好() }\n"
	goName := filepath.Join(dir, "helper.go")
	os.WriteFile(goName, []byte(goSource), 0644)
	src := "package main\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()) }\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	d := startDual(t, dir)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSource}})
	pos := sourcemap.At(src, strings.LastIndex(src, "问好"))
	g, n := d.request(t, 3, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "newName": "欢迎"})
	for name, m := range map[string]Message{"gopls": g, "native": n} {
		edits := renameEdits(t, m)
		goEdits := edits[URI(goName)]
		if len(goEdits) == 0 {
			t.Fatalf("%s rename omitted Go references: %#v", name, m)
		}
		for _, e := range goEdits {
			if text(e["newText"]) != "Goo_欢迎" {
				t.Fatalf("%s rename breaks Go source: %#v", name, m)
			}
		}
		if len(edits[URI(main)]) == 0 {
			t.Fatalf("%s rename omitted .goo references: %#v", name, m)
		}
	}
}

func TestNativeWorkspaceSymbol(t *testing.T) {
	dir, main, lib, src, _ := writeRefsFixture(t)
	d := startDual(t, dir)
	openRefsFixture(d, main, src)
	// A references request first: workspace/symbol carries no document,
	// so it is not queued behind the analysis like document requests.
	pos := sourcemap.At(src, strings.LastIndex(src, "问好"))
	d.request(t, 7, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "context": map[string]any{"includeDeclaration": true}})

	names := func(m Message) map[string]string {
		out := map[string]string{}
		list, _ := m["result"].([]any)
		for _, v := range list {
			sym := obj(v)
			out[text(sym["name"])] = text(obj(sym["location"])["uri"])
		}
		return out
	}
	_, n := d.request(t, 11, "workspace/symbol", map[string]any{"query": "问"})
	if got := names(n); got["问好"] != URI(main) {
		t.Fatalf("workspace symbol 问: %#v", n)
	}
	_, n = d.request(t, 12, "workspace/symbol", map[string]any{"query": "wh"})
	if got := names(n); got["问好"] != URI(main) {
		t.Fatalf("workspace symbol wh (pinyin): %#v", n)
	}
	_, n = d.request(t, 13, "workspace/symbol", map[string]any{"query": "公开"})
	if got := names(n); got["公开函数"] != URI(lib) {
		t.Fatalf("workspace symbol 公开: %#v", n)
	}
	_, n = d.request(t, 14, "workspace/symbol", map[string]any{"query": ""})
	if got := names(n); len(got) < 3 || got["问好"] != URI(main) || got["main"] != URI(main) || got["公开函数"] != URI(lib) {
		t.Fatalf("workspace symbol empty query: %#v", n)
	}
}

func TestNativeWorkspaceSymbolFields(t *testing.T) {
	// workspace/symbol covers struct fields and interface methods, with
	// the type as container; methods were already top-level FuncDecls.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/sym\n\ngo 1.27\n"), 0644)
	src := "package main\n\ntype 工具 struct {\n\t名字 string\n\t内部值 int\n}\n\ntype 问候者 interface {\n\t问好() string\n}\n\nfunc (t 工具) 问好() string { return t.名字 }\n\nfunc main() { println(工具{}.问好()) }\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	c := startNativeOnly(t, dir)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	// A references request first, as in TestNativeWorkspaceSymbol: the
	// analysis must be fresh before a document-less request.
	pos := sourcemap.At(src, strings.LastIndex(src, "问好"))
	c.send(7, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "context": map[string]any{"includeDeclaration": true}})
	c.wait(7)

	symbols := func(query string, id int) []map[string]any {
		c.send(id, "workspace/symbol", map[string]any{"query": query})
		m := c.wait(id)
		if m["error"] != nil {
			t.Fatalf("workspace symbol %q: %#v", query, m)
		}
		list, _ := m["result"].([]any)
		out := []map[string]any{}
		for _, v := range list {
			out = append(out, obj(v))
		}
		return out
	}
	field := symbols("名字", 11)
	if len(field) != 1 || integer(field[0]["kind"]) != 8 || text(field[0]["containerName"]) != "工具" || text(obj(field[0]["location"])["uri"]) != URI(main) {
		t.Fatalf("workspace symbol field 名字: %#v", field)
	}
	if got := symbols("内部值", 12); len(got) != 1 || integer(got[0]["kind"]) != 8 || text(got[0]["containerName"]) != "工具" {
		t.Fatalf("workspace symbol field 内部值: %#v", got)
	}
	methods := symbols("问好", 13)
	if len(methods) != 2 {
		t.Fatalf("workspace symbol 问好 should find the method and the interface method: %#v", methods)
	}
	containers := map[string]bool{}
	for _, sym := range methods {
		if integer(sym["kind"]) != 6 {
			t.Fatalf("workspace symbol 问好 kind: %#v", methods)
		}
		containers[text(sym["containerName"])] = true
	}
	if !containers["工具"] || !containers["问候者"] {
		t.Fatalf("workspace symbol 问好 containers: %#v", methods)
	}
}

func TestNativeCallHierarchy(t *testing.T) {
	dir, main, _, src, _ := writeRefsFixture(t)
	d := startDual(t, dir)
	openRefsFixture(d, main, src)

	prepare := func(id int, client *nativeTestClient, pos sourcemap.Position) Message {
		client.send(id, "textDocument/prepareCallHierarchy", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos})
		return client.wait(id)
	}
	// prepare on the 问好 use: the item is the 问好 declaration.
	pos := sourcemap.At(src, strings.LastIndex(src, "问好"))
	pm := prepare(15, d.native, pos)
	items, _ := pm["result"].([]any)
	if len(items) != 1 {
		t.Fatalf("native prepareCallHierarchy: %#v", pm)
	}
	item := obj(items[0])
	if text(item["name"]) != "问好" || text(item["uri"]) != URI(main) {
		t.Fatalf("prepare item: %#v", pm)
	}
	r := decodeRange(item["selectionRange"])
	a, b := sourcemap.Offset(src, r.Start), sourcemap.Offset(src, r.End)
	if src[a:b] != "问好" {
		t.Fatalf("prepare selectionRange selects %q: %#v", src[a:b], pm)
	}

	// incoming: main calls 问好 once.
	d.native.send(16, "callHierarchy/incomingCalls", map[string]any{"item": item})
	in := d.native.wait(16)
	calls, _ := in["result"].([]any)
	if len(calls) != 1 {
		t.Fatalf("native incomingCalls: %#v", in)
	}
	from := obj(obj(calls[0])["from"])
	if text(from["name"]) != "main" || text(from["uri"]) != URI(main) {
		t.Fatalf("incoming from: %#v", in)
	}
	if ranges, _ := obj(calls[0])["fromRanges"].([]any); len(ranges) != 1 {
		t.Fatalf("incoming fromRanges: %#v", in)
	}

	// outgoing: main calls 问好, lib.公开函数 and the println builtin
	// (builtins report their builtin.go declaration).
	mainPos := sourcemap.At(src, strings.Index(src, "func main"))
	pm = prepare(17, d.native, mainPos)
	items, _ = pm["result"].([]any)
	if len(items) != 1 || text(obj(items[0])["name"]) != "main" {
		t.Fatalf("native prepareCallHierarchy for main: %#v", pm)
	}
	d.native.send(18, "callHierarchy/outgoingCalls", map[string]any{"item": obj(items[0])})
	out := d.native.wait(18)
	ocalls, _ := out["result"].([]any)
	toNames := map[string]bool{}
	for _, c := range ocalls {
		toNames[text(obj(obj(c)["to"])["name"])] = true
	}
	if !toNames["问好"] || !toNames["公开函数"] || !toNames["println"] {
		t.Fatalf("native outgoingCalls: %#v", out)
	}

	// The gopls side answers prepare the same way.
	gpm := prepare(19, d.gopls, pos)
	gitems, _ := gpm["result"].([]any)
	if len(gitems) != 1 || text(obj(gitems[0])["name"]) != "问好" {
		t.Fatalf("gopls prepareCallHierarchy: %#v", gpm)
	}
}

func TestNativeCallHierarchyExternal(t *testing.T) {
	// Call hierarchy covers .go/stdlib callees, builtins and method
	// values. Native-only server: a decline would come back as an
	// error instead of a gopls answer.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/hier\n\ngo 1.27\n"), 0644)
	src := "package main\n\nimport \"fmt\"\nimport \"strings\"\n\ntype 工具 struct {\n\t名字 string\n}\n\nfunc (t 工具) 问好() string { return \"你好\" + t.名字 }\n\nfunc 用方法值(t 工具) string {\n\tf := t.问好\n\treturn f()\n}\n\nfunc 主() {\n\tt := 工具{名字: \"世界\"}\n\tprintln(t.问好())\n\tfmt.Println(strings.Contains(\"abc\", \"b\"), len(\"abc\"))\n\t_ = 用方法值(t)\n}\n\nfunc main() { 主() }\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	c := startNativeOnly(t, dir)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})

	prepare := func(id int, needle string, off int) Message {
		pos := sourcemap.At(src, strings.Index(src, needle)+off)
		c.send(id, "textDocument/prepareCallHierarchy", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos})
		return c.wait(id)
	}
	oneItem := func(m Message, what string) map[string]any {
		t.Helper()
		if m["error"] != nil {
			t.Fatalf("prepare %s: %#v", what, m)
		}
		items, _ := m["result"].([]any)
		if len(items) != 1 {
			t.Fatalf("prepare %s: %#v", what, m)
		}
		return obj(items[0])
	}

	// prepare on a stdlib use points at the stdlib declaration.
	item := oneItem(prepare(15, "Println", 0), "fmt.Println")
	if text(item["name"]) != "Println" || !strings.HasSuffix(text(item["uri"]), "/src/fmt/print.go") {
		t.Fatalf("prepare fmt.Println item: %#v", item)
	}
	// prepare on a builtin use points at builtin.go.
	item = oneItem(prepare(16, "len(\"abc\")", 0), "len")
	if text(item["name"]) != "len" || !strings.HasSuffix(text(item["uri"]), "/src/builtin/builtin.go") {
		t.Fatalf("prepare len item: %#v", item)
	}
	// prepare on a method value (the variable and the selector) points
	// at the method declaration in .goo.
	item = oneItem(prepare(17, "return f()", len("return ")), "f()")
	if text(item["name"]) != "问好" || text(item["uri"]) != URI(main) {
		t.Fatalf("prepare method value f item: %#v", item)
	}
	item = oneItem(prepare(18, "f := t.问好", len("f := t.")), "t.问好 value")
	if text(item["name"]) != "问好" || text(item["uri"]) != URI(main) {
		t.Fatalf("prepare method value t.问好 item: %#v", item)
	}

	// outgoing from 主: .goo callees, stdlib callees, builtins.
	pm := prepare(19, "func 主()", len("func "))
	主 := oneItem(pm, "主")
	c.send(20, "callHierarchy/outgoingCalls", map[string]any{"item": 主})
	out := c.wait(20)
	ocalls, _ := out["result"].([]any)
	toNames := map[string]bool{}
	toURIs := map[string]string{}
	for _, oc := range ocalls {
		to := obj(obj(oc)["to"])
		toNames[text(to["name"])] = true
		toURIs[text(to["name"])] = text(to["uri"])
	}
	for _, want := range []string{"问好", "用方法值", "Println", "Contains", "len", "println"} {
		if !toNames[want] {
			t.Fatalf("outgoing from 主 missing %s: %#v", want, out)
		}
	}
	if !strings.HasSuffix(toURIs["Println"], "/src/fmt/print.go") || !strings.HasSuffix(toURIs["Contains"], "/src/strings/strings.go") || !strings.HasSuffix(toURIs["len"], "/src/builtin/builtin.go") {
		t.Fatalf("outgoing callee URIs: %#v", toURIs)
	}

	// incoming for 问好: the direct call from 主 and the method-value
	// call from 用方法值.
	pm = prepare(21, "t.问好())", len("t."))
	item = oneItem(pm, "问好")
	c.send(22, "callHierarchy/incomingCalls", map[string]any{"item": item})
	in := c.wait(22)
	icalls, _ := in["result"].([]any)
	fromNames := map[string]bool{}
	for _, ic := range icalls {
		fromNames[text(obj(obj(ic)["from"])["name"])] = true
	}
	if !fromNames["主"] || !fromNames["用方法值"] || len(fromNames) != 2 {
		t.Fatalf("incoming for 问好: %#v", in)
	}

	// incoming for Println: only 主 calls it.
	pm = prepare(23, "Println", 0)
	item = oneItem(pm, "Println")
	c.send(24, "callHierarchy/incomingCalls", map[string]any{"item": item})
	in = c.wait(24)
	icalls, _ = in["result"].([]any)
	if len(icalls) != 1 || text(obj(obj(icalls[0])["from"])["name"]) != "主" {
		t.Fatalf("incoming for Println: %#v", in)
	}
}

func TestNativeRenameGenericMethod(t *testing.T) {
	// A method on a generic type is one symbol: go/types hands out a
	// fresh *types.Func for a use on an instantiated receiver, so the
	// declaration and the use must be merged (via Origin) or renaming
	// from the declaration silently misses the use and renaming from
	// the use declines for having no declaration.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/synth\n\ngo 1.27\n"), 0644)
	src := "package main\n\ntype 栈[T any] struct { 元素 []T }\n\nfunc (s 栈[T]) 长度() int { return len(s.元素) }\n\nfunc main() { s := 栈[int]{}; println(s.长度()) }\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	c := startNativeOnly(t, dir)
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})

	rename := func(id int, needle string) map[string][]map[string]any {
		pos := sourcemap.At(src, strings.Index(src, needle))
		c.send(id, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "newName": "大小"})
		return renameEdits(t, c.wait(id))
	}
	for _, needle := range []string{"长度() int", "s.长度"} {
		edits := rename(3, needle)
		if len(edits[URI(main)]) != 2 {
			t.Fatalf("generic method rename from %q: %#v", needle, edits)
		}
	}
	// References from the use site also see both occurrences.
	pos := sourcemap.At(src, strings.LastIndex(src, "长度"))
	c.send(7, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos, "context": map[string]any{"includeDeclaration": true}})
	m := c.wait(7)
	list, _ := m["result"].([]any)
	if len(list) != 2 {
		t.Fatalf("generic method references: %#v", m)
	}
}

// testServerWithOutputs builds a Server whose analysis is r, as
// applyAnalysis would leave it (outputs keyed by generated name URI).
// Replies go to io.Discard; handlers report handled/unhandled, which is
// what this test asserts.
func testServerWithOutputs(r *compiler.Result) *Server {
	s := New(io.Discard)
	for name, out := range r.Files {
		s.Outputs[URI(name)] = out
	}
	return s
}

func TestNativeRenameSyntheticNode(t *testing.T) {
	// The synthetic guard has no trigger in valid code today: every
	// lowering path either keeps the source position or renames in
	// place with the Goo_ prefix, which the index check allows. The
	// constructs swept were named/defaulted parameters, trailing
	// blocks, lambdas, dot imports, generic methods, interface
	// methods, pub/promoted fields, ?/catch, method values and
	// stdlib calls; none of them marks an object synthetic. The guard
	// stays as defence: a checked occurrence whose position does not
	// spell an identifier can never be edited safely, so the native
	// rename must decline to gopls instead of writing an edit at a
	// wrong span. This test pins that rule by fabricating exactly that
	// shape on a real analysis: a use of 问好 whose identifier sits on
	// the `*` of the pointer receiver.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/synth\n\ngo 1.27\n"), 0644)
	src := "package main\n\ntype 工具 struct { 名字 string }\n\nfunc (t *工具) 问好() string { return t.名字 }\n\nfunc main() { t := &工具{}; println(t.问好()) }\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	p, err := project.Open(dir, map[string]string{main: src})
	if err != nil {
		t.Fatal(err)
	}
	p.NativeCheck = true
	r, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) != 0 {
		t.Fatalf("fixture errors: %v", r.Errors)
	}
	var file *compiler.File
	for _, out := range r.Files {
		if out != nil && out.File != nil && out.Name == main {
			file = out.File
		}
	}
	if file == nil || file.Info == nil {
		t.Fatal("fixture file has no type info")
	}
	var target types.Object
	for _, obj := range file.Engine.Objects {
		if fn, ok := obj.(*types.Func); ok && fn.Name() == "问好" {
			target = obj
			break
		}
	}
	if target == nil {
		t.Fatal("no object for 问好")
	}
	renameMsg := func() Message {
		pos := sourcemap.At(src, strings.Index(src, "问好"))
		return Message{"jsonrpc": "2.0", "id": float64(1), "method": "textDocument/rename", "params": map[string]any{
			"textDocument": map[string]any{"uri": URI(main)},
			"position":     pos,
			"newName":      "改名后",
		}}
	}
	// Control: without the fabricated occurrence the native rename
	// answers (declaration + use).
	if handled, err := nativeRename(testServerWithOutputs(r), renameMsg()); err != nil || !handled {
		t.Fatalf("control rename declined: handled=%v err=%v", handled, err)
	}
	// Fabricate the synthetic occurrence: a use of the method whose
	// identifier sits on the `*` of the pointer receiver, a position
	// that spells no identifier.
	starPos := file.Token.Pos(strings.Index(src, "*工具"))
	file.Info.Uses[&ast.Ident{NamePos: starPos, Name: "问好"}] = target
	idx := buildRefIndex(r.Files)
	if !idx.synthetic[target] {
		t.Fatal("fabricated occurrence did not mark the object synthetic")
	}
	if len(idx.byObj[target]) != 2 {
		t.Fatalf("real occurrences lost: %#v", idx.byObj[target])
	}
	// The guard must decline so the request falls back to gopls.
	if handled, err := nativeRename(testServerWithOutputs(r), renameMsg()); err != nil || handled {
		t.Fatalf("synthetic rename answered: handled=%v err=%v", handled, err)
	}
}
