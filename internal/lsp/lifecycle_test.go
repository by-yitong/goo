package lsp

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goo/internal/sourcemap"
)

type lspClient struct {
	t         *testing.T
	root      string
	writer    *Writer
	responses chan Message
	next      int
}

func testClient(t *testing.T) *lspClient {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/live\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.goo"), []byte("package main\nfunc main(){}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	in, writer := io.Pipe()
	reader, out := io.Pipe()
	server := New(out)
	done := make(chan error, 1)
	go func() { done <- server.Serve(in) }()
	c := &lspClient{t: t, root: root, writer: &Writer{w: writer}, responses: make(chan Message, 512)}
	go func() {
		r := bufio.NewReader(reader)
		for {
			m, err := Read(r)
			if err != nil {
				return
			}
			c.responses <- m
		}
	}()
	t.Cleanup(func() {
		writer.Close()
		reader.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Log(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("LSP did not stop")
		}
	})
	c.request("initialize", map[string]any{"processId": os.Getpid(), "rootUri": URI(root), "capabilities": map[string]any{"textDocument": map[string]any{"documentSymbol": map[string]any{"hierarchicalDocumentSymbolSupport": true}}}})
	c.notify("initialized", map[string]any{})
	return c
}
func (c *lspClient) notify(method string, params any) {
	c.t.Helper()
	if err := c.writer.Write(Message{"jsonrpc": "2.0", "method": method, "params": params}); err != nil {
		c.t.Fatal(err)
	}
}
func (c *lspClient) send(method string, params any) int {
	c.t.Helper()
	c.next++
	if err := c.writer.Write(Message{"jsonrpc": "2.0", "id": c.next, "method": method, "params": params}); err != nil {
		c.t.Fatal(err)
	}
	return c.next
}
func (c *lspClient) wait(id int) Message {
	c.t.Helper()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case m := <-c.responses:
			if m["method"] != nil && m["id"] != nil {
				c.writer.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": nil})
				continue
			}
			if integer(m["id"]) == id {
				return m
			}
		case <-timer.C:
			c.t.Fatalf("timed out waiting for %d", id)
		}
	}
}
func (c *lspClient) request(method string, params any) Message {
	c.t.Helper()
	m := c.wait(c.send(method, params))
	if m["error"] != nil {
		c.t.Fatalf("%s failed: %#v", method, m)
	}
	return m
}
func (c *lspClient) open(rel, source string) string {
	c.t.Helper()
	name := filepath.Join(c.root, rel)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(source), 0644); err != nil {
		c.t.Fatal(err)
	}
	uri := URI(name)
	lang := "goo"
	if strings.HasSuffix(rel, ".go") {
		lang = "go"
	}
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": lang, "version": 1, "text": source}})
	return uri
}
func (c *lspClient) change(uri, source string, version int) {
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": version}, "contentChanges": []any{map[string]any{"text": source}}})
}
func (c *lspClient) complete(uri, source string) []any {
	c.t.Helper()
	m := c.request("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": sourcemap.At(source, len(source))})
	if list, ok := m["result"].([]any); ok {
		return list
	}
	list, _ := obj(m["result"])["items"].([]any)
	return list
}
func requireLabel(t *testing.T, items []any, label string) {
	t.Helper()
	for _, item := range items {
		if text(obj(item)["label"]) == label {
			return
		}
	}
	t.Fatalf("missing completion %q: %#v", label, items)
}
func requireLabelPrefix(t *testing.T, items []any, prefix string) {
	t.Helper()
	for _, item := range items {
		if strings.HasPrefix(text(obj(item)["label"]), prefix) {
			return
		}
	}
	t.Fatalf("missing completion with prefix %q: %#v", prefix, items)
}

func assertDefinitionSource(t *testing.T, message Message, uri, want, source string) {
	t.Helper()
	if message["error"] != nil {
		t.Fatal(message)
	}
	result := message["result"]
	if list, ok := result.([]any); ok {
		if len(list) != 1 {
			t.Fatalf("unexpected definitions: %#v", message)
		}
		result = list[0]
	}
	location := obj(result)
	if location["targetUri"] != nil {
		location["uri"] = location["targetUri"]
		location["range"] = location["targetSelectionRange"]
	}
	if text(location["uri"]) != uri {
		t.Fatalf("definition leaked internal URI: %#v; want %s", message, uri)
	}
	r := decodeRange(location["range"])
	a, b := sourcemap.Offset(source, r.Start), sourcemap.Offset(source, r.End)
	if source[a:b] != want {
		t.Fatalf("definition selected %q; want %q: %#v", source[a:b], want, message)
	}
}
func TestPublicTypeDefinition(t *testing.T) {
	c := testClient(t)
	utilsSource := "package utils\npub type 工具 struct{ 名字 string }\npub func 新建工具({名字 string}) 工具 { return 工具{名字: 名字} }\n"
	utils := c.open("utils/utils.goo", utilsSource)
	mainSource := "package main\nimport \"example.com/live/utils\"\nfunc main(){ _ = utils.工具{} }\n"
	mainURI := c.open("main.goo", mainSource)
	// Definition on the type use jumps back to the type declaration, with
	// the name mapped back from Goo_工具.
	pos := sourcemap.At(mainSource, strings.Index(mainSource, "utils.工具")+len("utils."))
	id := c.send("textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": mainURI}, "position": pos})
	assertDefinitionSource(t, c.wait(id), utils, "工具", utilsSource)
}

func TestNewEmptyGooDocument(t *testing.T) {
	c := testClient(t)
	uri := c.open("utils/utils.goo", "")
	for _, method := range []string{"textDocument/documentSymbol", "textDocument/semanticTokens/full", "textDocument/inlayHint", "textDocument/hover"} {
		c.request(method, map[string]any{"textDocument": map[string]any{"uri": uri}, "position": sourcemap.Position{}, "range": sourcemap.Range{}})
	}
}
func TestGoKeywordCompletionsWhileTyping(t *testing.T) {
	// .go documents are not served by this server (the extension routes
	// them to the Go extension); only the .goo side is tested here.
	c := testClient(t)
	uri := c.open("editing.goo", "pac")
	// Typing the package clause offers the whole clause, gopls-style
	// ("package <dirname>", "package <dirname>_test", "package main");
	// the temp dir name sanitizes away here, leaving "package main".
	requireLabelPrefix(t, c.complete(uri, "pac"), "package ")
	for i, tc := range []struct{ source, want string }{
		{"package main\nfu", "func"},
		{"package main\nfunc value() str", "string"},
		{"package main\nfunc value() string { ret", "return"},
	} {
		c.change(uri, tc.source, i+2)
		requireLabel(t, c.complete(uri, tc.source), tc.want)
	}
}

// Package clause and import completion follow gopls: the clause is
// suggested from the directory name, top-level completion offers only
// declaration keywords plus the im/ims import snippets, and import is
// not suggested inside a function body.
func TestPackageClauseAndImportCompletion(t *testing.T) {
	c := testClient(t)
	labels := func(items []any) []string {
		out := []string{}
		for _, item := range items {
			out = append(out, text(obj(item)["label"]))
		}
		return out
	}
	uri := c.open("utils/aa.goo", "pac")
	if got := labels(c.complete(uri, "pac")); strings.Join(got, ",") != "package utils,package utils_test,package main" {
		t.Fatalf("package clause completion = %v", got)
	}
	c.change(uri, "package utils\n\nim", 2)
	if got := labels(c.complete(uri, "package utils\n\nim")); strings.Join(got, ",") != "im,import,ims" {
		t.Fatalf("top-level im completion = %v", got)
	}
	c.change(uri, "package utils\n\n", 3)
	for _, label := range labels(c.complete(uri, "package utils\n\n")) {
		if label == "imag" || label == "if" || label == "return" {
			t.Fatalf("top-level completion leaked %q", label)
		}
	}
	inner := "package utils\n\nfunc main() {\n\tim"
	c.change(uri, inner, 4)
	for _, label := range labels(c.complete(uri, inner)) {
		if label == "import" || label == "im" || label == "ims" {
			t.Fatalf("in-function completion leaked %q", label)
		}
	}
	requireLabel(t, c.complete(uri, inner), "imag")
	// Import path completion covers the whole standard library, not
	// just packages the engine has already loaded.
	imp := "package utils\n\nimport \"net/ht"
	c.change(uri, imp, 5)
	requireLabel(t, c.complete(uri, imp), "net/http")
	// An unimported standard library selector completes its members
	// and carries the import edit, like gopls auto-import.
	auto := "package utils\n\nfunc main() {\n\thttp."
	c.change(uri, auto, 6)
	items := c.complete(uri, auto)
	requireLabel(t, items, "Get")
	foundEdit := false
	for _, item := range items {
		if text(obj(item)["label"]) == "Get" {
			if edits, ok := obj(item)["additionalTextEdits"].([]any); ok && len(edits) > 0 {
				foundEdit = true
			}
		}
	}
	if !foundEdit {
		t.Fatalf("auto-import completion for http.Get has no import edit: %#v", items)
	}
	// Structural snippets replace the bare keyword in context.
	c.change(uri, "package utils\n\nfu", 7)
	items = c.complete(uri, "package utils\n\nfu")
	requireLabel(t, items, "func")
	for _, item := range items {
		if text(obj(item)["label"]) == "func" && text(obj(item)["detail"]) != "function" {
			t.Fatalf("top-level func completion is not the snippet: %#v", item)
		}
	}
	body := "package utils\n\nfunc main() {\n\tife"
	c.change(uri, body, 8)
	requireLabel(t, c.complete(uri, body), "iferr")
	body = "package utils\n\nfunc main() {\n\tres := f() cat"
	c.change(uri, body, 9)
	items = c.complete(uri, body)
	requireLabel(t, items, "catch")
	for _, item := range items {
		if text(obj(item)["label"]) == "catch" {
			edit := obj(obj(item)["textEdit"])
			if got := text(edit["newText"]); got != "catch (${1:err}) {\n\t$0\n}" {
				t.Fatalf("catch snippet newText = %q", got)
			}
		}
	}
}

func TestLiveLocalPackageCompletions(t *testing.T) {
	c := testClient(t)
	utils := c.open("utils/utils.goo", "")
	c.change(utils, "package utils\npub func 获取数据() string {return \"ok\"}\nfunc 私有函数(){}\nfunc PublicGoName(){}\n", 2)
	c.open("utils/helpers.go", "package utils\nfunc GoHelper(){}\n")
	{
		source := "package main\nimport \"example.com/live/utils\"\nfunc caller(){utils."
		uri := c.open("caller.goo", source)
		items := c.complete(uri, source)
		requireLabel(t, items, "获取数据")
		requireLabel(t, items, "PublicGoName")
		requireLabel(t, items, "GoHelper")
		for _, item := range items {
			if text(obj(item)["label"]) == "私有函数" {
				t.Fatal("private member exposed", item)
			}
			if text(obj(item)["label"]) == "获取数据" {
				// Function completions bring their call parentheses.
				if got := text(obj(obj(item)["textEdit"])["newText"]); got != "获取数据($0)" {
					t.Fatalf("member insertion: %q; want %q", got, "获取数据($0)")
				}
				if got := integer(obj(item)["insertTextFormat"]); got != 2 {
					t.Fatalf("member insertTextFormat: %v; want snippet", got)
				}
			}
		}
		pinyin := source + "hqsj"
		c.change(uri, pinyin, 2)
		requireLabel(t, c.complete(uri, pinyin), "获取数据")
		shadowed := "package main\nimport \"example.com/live/utils\"\nfunc caller(utils struct{Value string}){utils."
		c.change(uri, shadowed, 3)
		items = c.complete(uri, shadowed)
		requireLabel(t, items, "Value")
		for _, item := range items {
			if text(obj(item)["label"]) == "获取数据" {
				t.Fatal("package completion leaked into local variable", item)
			}
		}
		c.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}})
	}
}
func TestEmptyDocumentRecoversAndRemainsNavigable(t *testing.T) {
	c := testClient(t)
	uri := c.open("utils/utils.goo", "")
	c.request("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": uri}})
	source := "package utils\npub func 获取数据() string {return \"ok\"}\n"
	c.change(uri, source, 2)
	symbols := c.request("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": uri}})
	assertDocumentSymbols(t, symbols["result"], source)
	mainSource := "package main\nimport \"example.com/live/utils\"\nfunc main(){println(utils.获取数据())}\n"
	mainURI := c.open("main.goo", mainSource)
	m := c.request("textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": mainURI}, "position": sourcemap.At(mainSource, strings.Index(mainSource, "获取数据"))})
	assertDefinitionSource(t, m, uri, "获取数据", source)
}

func TestUnimportedLocalPackageCompletion(t *testing.T) {
	c := testClient(t)
	c.open("utils/utils.goo", "package utils\npub func 获取数据() string{return \"ok\"}\n")
	{
		source := "package main\nfunc caller(){uti"
		uri := c.open("unimported.goo", source)
		items := c.complete(uri, source)
		requireLabel(t, items, "utils")
		source = "package main\nfunc caller(){utils."
		c.change(uri, source, 2)
		items = c.complete(uri, source)
		requireLabel(t, items, "获取数据")
		for _, item := range items {
			if text(obj(item)["label"]) == "获取数据" {
				edits, _ := obj(item)["additionalTextEdits"].([]any)
				if len(edits) == 0 {
					t.Fatal("auto import edit missing", item)
				}
				if !strings.Contains(text(obj(edits[0])["newText"]), "example.com/live/utils") {
					t.Fatal(item)
				}
			}
		}
	}
}
func TestCancelQueuedRequestAndCoalesceEdits(t *testing.T) {
	c := testClient(t)
	uri := c.open("editing.goo", "")
	source := "package main\nfunc example(){ret"
	c.change(uri, source, 2)
	id := c.send("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": sourcemap.At(source, len(source))})
	c.notify("$/cancelRequest", map[string]any{"id": id})
	m := c.wait(id)
	if integer(obj(m["error"])["code"]) != -32800 {
		t.Fatalf("cancellation: %#v", m)
	}
	for version := 3; version <= 15; version++ {
		c.change(uri, source, version)
	}
	requireLabel(t, c.complete(uri, source), "return")
}
func TestCompletionAfterClosedStringOrComment(t *testing.T) {
	s := New(io.Discard)
	uri := URI(filepath.Join(t.TempDir(), "main.goo"))
	for _, source := range []string{"package main\nvar x = \"str\" + ", "package main\n// foo\n", "package main\n/* fu */ "} {
		s.Documents[Path(uri)] = source
		ctx := s.sourceCompletions(uri, sourcemap.At(source, len(source)), "")
		if len(ctx.Items) == 0 {
			t.Fatalf("no completion after closed text: %s", source)
		}
	}
}

func TestNoKeywordCompletionsInStringsOrComments(t *testing.T) {
	s := New(io.Discard)
	uri := URI(filepath.Join(t.TempDir(), "main.goo"))
	for _, source := range []string{"package main\n// ret", "package main\nvar x = \"str", "package main\n/* fu"} {
		s.Documents[Path(uri)] = source
		ctx := s.sourceCompletions(uri, sourcemap.At(source, len(source)), "")
		if len(ctx.Items) != 0 {
			t.Fatalf("completion inside text: %s %#v", source, ctx.Items)
		}
	}
}

func TestQueuedRequestDoesNotUseNewerDocumentCoordinates(t *testing.T) {
	c := testClient(t)
	uri := c.open("editing.goo", "")
	source := "package main\nfunc example(){ret"
	c.change(uri, source, 2)
	id := c.send("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": sourcemap.At(source, len(source))})
	source = "\n" + source
	c.change(uri, source, 3)
	m := c.wait(id)
	if integer(obj(m["error"])["code"]) != -32801 {
		t.Fatalf("stale request: %#v", m)
	}
	requireLabel(t, c.complete(uri, source), "return")
}

func assertDocumentSymbols(t *testing.T, value any, source string) {
	t.Helper()
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		t.Fatalf("missing symbols: %#v", value)
	}
	var visit func([]any)
	visit = func(list []any) {
		for _, v := range list {
			symbol := obj(v)
			full := decodeRange(symbol["range"])
			selection := decodeRange(symbol["selectionRange"])
			if positionBefore(full.End, full.Start) || positionBefore(selection.End, selection.Start) || positionBefore(selection.Start, full.Start) || positionBefore(full.End, selection.End) {
				t.Fatalf("symbol %s: selectionRange %#v outside range %#v", text(symbol["name"]), selection, full)
			}
			a, b := sourcemap.Offset(source, selection.Start), sourcemap.Offset(source, selection.End)
			if source[a:b] != text(symbol["name"]) {
				t.Fatalf("symbol %s selects %q at %#v", text(symbol["name"]), source[a:b], selection)
			}
			if children, ok := symbol["children"].([]any); ok {
				visit(children)
			}
		}
	}
	visit(list)
}
func positionBefore(a, b sourcemap.Position) bool {
	return a.Line < b.Line || a.Line == b.Line && a.Character < b.Character
}
