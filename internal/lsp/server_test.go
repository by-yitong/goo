package lsp

import (
	"bufio"
	"goo/internal/sourcemap"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGoplsDefinitionAndRename(t *testing.T) {
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls is not installed")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/lsp\n\ngo 1.27\n"), 0644)
	os.Mkdir(filepath.Join(dir, "lib"), 0755)
	os.WriteFile(filepath.Join(dir, "lib/lib.goo"), []byte("package lib\npub func 公开函数(){}\n"), 0644)
	goSource := "package main\nfunc FromGo() string { return Goo_问好() }\nfunc GoHelper() string { return \"go\" }\n"
	goName := filepath.Join(dir, "helper.go")
	os.WriteFile(goName, []byte(goSource), 0644)
	src := "package main; import \"example.com/lsp/lib\"\n\npub func 绘制线条() {}\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()); println(GoHelper()); lib.公开函数() }\n"
	fixture, err := os.ReadFile(filepath.Join("..", "..", "examples", "basic", "main.goo"))
	if err != nil {
		t.Fatal(err)
	}
	basic := filepath.Join(dir, "basic", "main.goo")
	if err = os.MkdirAll(filepath.Dir(basic), 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(basic, fixture, 0644); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "main.goo")
	os.WriteFile(name, []byte(src), 0644)
	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	s := New(serverWrite)
	done := make(chan error, 1)
	go func() { done <- s.Serve(serverRead) }()
	defer func() {
		clientWrite.Close()
		clientRead.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("server did not exit")
		}
	}()
	w := &Writer{w: clientWrite}
	responses := make(chan Message, 100)
	go func() {
		r := bufio.NewReader(clientRead)
		for {
			m, e := Read(r)
			if e != nil {
				return
			}
			responses <- m
		}
	}()
	send := func(id int, method string, params any) {
		t.Helper()
		m := Message{"jsonrpc": "2.0", "method": method, "params": params}
		if id > 0 {
			m["id"] = id
		}
		if err := w.Write(m); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(id int) Message {
		t.Helper()
		timer := time.NewTimer(45 * time.Second)
		defer timer.Stop()
		for {
			select {
			case m := <-responses:
				if n, ok := m["id"].(float64); ok && int(n) == id {
					return m
				}
				if m["method"] != nil && m["id"] != nil {
					w.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": nil})
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for LSP response %d", id)
			}
		}
	}
	send(1, "initialize", map[string]any{"initializationOptions": map[string]any{"semanticTokens": true}, "processId": os.Getpid(), "rootUri": URI(dir), "capabilities": map[string]any{"textDocument": map[string]any{"definition": map[string]any{"linkSupport": true}, "documentSymbol": map[string]any{"hierarchicalDocumentSymbolSupport": true}, "semanticTokens": map[string]any{"requests": map[string]any{"full": true}, "tokenTypes": []string{"function", "variable", "namespace"}, "tokenModifiers": []string{"declaration", "definition"}, "formats": []string{"relative"}}}}})
	m := wait(1)
	if m["error"] != nil {
		t.Fatal(m)
	}
	send(0, "initialized", map[string]any{})
	send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(name), "languageId": "goo", "version": 1, "text": src}})
	send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": goSource}})
	send(20, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": URI(goName)}, "position": sourcemap.At(goSource, strings.Index(goSource, "问好"))})
	assertDefinitionSource(t, wait(20), URI(name), "问好", src)
	send(21, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": URI(name)}, "position": sourcemap.At(src, strings.Index(src, "GoHelper"))})
	assertDefinitionSource(t, wait(21), URI(goName), "GoHelper", goSource)
	send(22, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": URI(name)}, "position": sourcemap.At(src, strings.LastIndex(src, "公开函数"))})
	assertDefinitionSource(t, wait(22), URI(filepath.Join(dir, "lib/lib.goo")), "公开函数", "package lib\npub func 公开函数(){}\n")
	position := sourcemap.At(src, strings.LastIndex(src, "问好"))
	params := map[string]any{"textDocument": map[string]any{"uri": URI(name)}, "position": position}
	send(2, "textDocument/definition", params)
	m = wait(2)
	t.Logf("definition: %#v", m)
	result := m["result"]
	if list, ok := result.([]any); ok {
		if len(list) == 0 {
			t.Fatal("no definition")
		}
		result = list[0]
	}
	location := obj(result)
	if location["targetUri"] != nil {
		location["uri"] = location["targetUri"]
		location["range"] = location["targetSelectionRange"]
	}
	if text(location["uri"]) != URI(name) {
		t.Fatalf("definition URI: %#v", m)
	}
	r := decodeRange(location["range"])
	if r.Start.Line != 4 || r.Start.Character != 9 {
		t.Fatalf("definition range: %#v", r)
	}
	send(3, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": URI(name)}, "position": position, "newName": "欢迎"})
	m = wait(3)
	t.Logf("rename: %#v", m)
	if m["result"] == nil || m["error"] != nil {
		t.Fatal(m)
	}
	renameDocs, _ := obj(m["result"])["documentChanges"].([]any)
	goEdits := 0
	for _, entry := range renameDocs {
		doc := obj(entry)
		if text(obj(doc["textDocument"])["uri"]) == URI(goName) {
			edits, _ := doc["edits"].([]any)
			for _, edit := range edits {
				if text(obj(edit)["newText"]) != "Goo_欢迎" {
					t.Fatalf("rename breaks Go source: %#v", m)
				}
				goEdits++
			}
		}
	}
	if goEdits == 0 {
		t.Fatal("rename omitted Go references")
	}
	send(10, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": URI(name)}, "position": sourcemap.At(src, strings.LastIndex(src, "公开函数")), "newName": "重新命名"})
	cross := wait(10)
	if cross["error"] != nil || cross["result"] == nil {
		t.Fatalf("cross-package rename: %#v", cross)
	}
	crossDocs, _ := obj(cross["result"])["documentChanges"].([]any)
	count := 0
	for _, doc := range crossDocs {
		edits, _ := obj(doc)["edits"].([]any)
		for _, v := range edits {
			if text(obj(v)["newText"]) != "重新命名" {
				t.Fatalf("generated rename exposed: %#v", cross)
			}
			count++
		}
	}
	if count < 2 {
		t.Fatalf("cross-package edits missing: %#v", cross)
	}
	send(6, "textDocument/hover", params)
	hover := wait(6)
	if hover["result"] == nil || strings.Contains(text(obj(obj(hover["result"])["contents"])["value"]), "Goo_") {
		t.Fatalf("hover: %#v", hover)
	}
	send(7, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": URI(name)}, "position": position, "context": map[string]any{"includeDeclaration": true}})
	refs := wait(7)
	if list, ok := refs["result"].([]any); !ok || len(list) < 2 {
		t.Fatalf("references: %#v", refs)
	}
	send(8, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": URI(name)}})
	symbols := wait(8)
	if list, ok := symbols["result"].([]any); !ok || len(list) < 3 {
		t.Fatalf("symbols: %#v", symbols)
	}
	assertDocumentSymbols(t, symbols["result"], src)
	send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(basic), "languageId": "goo", "version": 1, "text": string(fixture)}})
	send(13, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": URI(basic)}})
	basicSymbols := wait(13)
	if basicSymbols["error"] != nil {
		t.Fatal(basicSymbols)
	}
	assertDocumentSymbols(t, basicSymbols["result"], string(fixture))
	send(9, "textDocument/semanticTokens/full", map[string]any{"textDocument": map[string]any{"uri": URI(name)}})
	semantic := wait(9)
	if data, ok := obj(semantic["result"])["data"].([]any); !ok || len(data) == 0 {
		t.Fatalf("semantic tokens: %#v", semantic)
	} else {
		line, col := 0, 0
		for i := 0; i+4 < len(data); i += 5 {
			dl := integer(data[i])
			line += dl
			if dl == 0 {
				col += integer(data[i+1])
			} else {
				col = integer(data[i+1])
			}
			if line >= len(strings.Split(src, "\n")) || col > 100 {
				t.Fatalf("generated token position: %#v", semantic)
			}
		}
	}
	shifted := "\n" + src
	send(0, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": URI(name), "version": 2}, "contentChanges": []any{map[string]any{"text": shifted}}})
	send(23, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": URI(goName)}, "position": sourcemap.At(goSource, strings.Index(goSource, "问好"))})
	assertDefinitionSource(t, wait(23), URI(name), "问好", shifted)
	changed := strings.Replace(src, "println(问好())", "println(问好()); _ = hzxt", 1)
	send(0, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": URI(name), "version": 3}, "contentChanges": []any{map[string]any{"text": changed}}})
	send(5, "textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": URI(name)}, "position": sourcemap.At(changed, strings.Index(changed, "hzxt")+4)})
	completed := wait(5)
	items, _ := obj(completed["result"])["items"].([]any)
	found := false
	for _, v := range items {
		if text(obj(v)["label"]) == "绘制线条" {
			found = true
			edit := obj(obj(v)["textEdit"])
			r := decodeRange(edit["range"])
			if sourcemap.Offset(changed, r.End)-sourcemap.Offset(changed, r.Start) != 4 || text(edit["newText"]) != "绘制线条" {
				t.Fatalf("completion edit: %#v", v)
			}
		}
	}
	if !found {
		t.Fatalf("pinyin completion missing: %#v", completed)
	}
	normal := strings.Replace(changed, "_ = hzxt", "_ = prin", 1)
	send(0, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": URI(name), "version": 4}, "contentChanges": []any{map[string]any{"text": normal}}})
	send(11, "textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": URI(name)}, "position": sourcemap.At(normal, strings.Index(normal, "_ = prin")+len("_ = prin"))})
	ordinary := wait(11)
	if ordinary["error"] != nil {
		t.Fatalf("ordinary Go completion: %#v", ordinary)
	}
	normalItems, _ := obj(ordinary["result"])["items"].([]any)
	if len(normalItems) == 0 {
		t.Fatalf("ordinary completion lost: %#v", ordinary)
	}
	err = filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(name, "_gen.go") {
			t.Errorf("generated file in source project: %s", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	send(4, "shutdown", nil)
	wait(4)
	send(0, "exit", nil)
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
