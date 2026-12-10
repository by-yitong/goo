package lsp

import (
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

	// outgoing: main calls 问好 and lib.公开函数 (println is a builtin
	// with no declaration, so it is not reported).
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
	if !toNames["问好"] || !toNames["公开函数"] {
		t.Fatalf("native outgoingCalls: %#v", out)
	}

	// The gopls side answers prepare the same way.
	gpm := prepare(19, d.gopls, pos)
	gitems, _ := gpm["result"].([]any)
	if len(gitems) != 1 || text(obj(gitems[0])["name"]) != "问好" {
		t.Fatalf("gopls prepareCallHierarchy: %#v", gpm)
	}
}
