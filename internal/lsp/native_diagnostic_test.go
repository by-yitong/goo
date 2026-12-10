package lsp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func diagnosticsContain(t *testing.T, m Message, want string) {
	t.Helper()
	var items []any
	if m["method"] != nil {
		items, _ = obj(m["params"])["diagnostics"].([]any)
	} else {
		items, _ = obj(m["result"])["items"].([]any)
	}
	for _, v := range items {
		msg := text(obj(v)["message"])
		if strings.Contains(msg, want) {
			if strings.Contains(msg, "Goo_") {
				t.Fatalf("diagnostic leaked a generated name: %q", msg)
			}
			return
		}
	}
	t.Fatalf("diagnostic %q missing in %#v", want, m)
}

func TestNativeDiagnostics(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/diag\n\ngo 1.27\n"), 0644)
	src := "package main\n\nfunc main() {\n\tprintln(不存在的)\n}\n"
	main := filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte(src), 0644)
	d := startDual(t, dir)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	// Push: the native server publishes its own diagnostics from the
	// direct check. gopls does not push this error promptly in the test
	// harness (it answers it on pull instead), so the push is only
	// asserted on the native side; the gopls side is compared via pull.
	// gopls pushes an empty diagnostic set when the file first opens,
	// before its analysis completes; keep waiting for the push that
	// carries the error.
	var push Message
	for i := 0; i < 5; i++ {
		push = d.native.waitNotification("textDocument/publishDiagnostics")
		if text(obj(push["params"])["uri"]) != URI(main) {
			continue
		}
		items, _ := obj(push["params"])["diagnostics"].([]any)
		for _, v := range items {
			if strings.Contains(text(obj(v)["message"]), "不存在的") {
				diagnosticsContain(t, push, "不存在的")
				goto pulled
			}
		}
	}
	t.Fatalf("no native push diagnostics containing %q for %s", "不存在的", URI(main))
pulled:
	// Pull: both backends must report the same undefined-identifier
	// error, at the .goo position, without generated names.
	g, n := d.request(t, 9, "textDocument/diagnostic", map[string]any{"textDocument": map[string]any{"uri": URI(main)}})
	diagnosticsContain(t, g, "不存在的")
	diagnosticsContain(t, n, "不存在的")
	// The native pull result must point at the .goo line of the error
	// (line 3, 0-based), not at a generated position.
	items, _ := obj(n["result"])["items"].([]any)
	if len(items) == 0 {
		t.Fatal("native pull returned no diagnostics")
	}
	found := false
	for _, v := range items {
		if strings.Contains(text(obj(v)["message"]), "不存在的") {
			r := decodeRange(obj(v)["range"])
			if r.Start.Line != 3 {
				t.Fatalf("native diagnostic at wrong line: %#v", r)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("native pull lost the undefined-identifier diagnostic")
	}
}
