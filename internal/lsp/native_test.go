package lsp

import (
	"bufio"
	"goo/internal/sourcemap"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Test client for the native LSP server: one server over in-memory pipes,
// speaking JSON-RPC with Content-Length framing like a real client.

type nativeTestClient struct {
	t         *testing.T
	w         *Writer
	responses chan Message
	stash     []Message
	done      chan error
	closeFn   func()
}

func startNativeTestServer(t *testing.T, dir string) *nativeTestClient {
	t.Helper()
	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	s := New(serverWrite)
	done := make(chan error, 1)
	go func() { done <- s.Serve(serverRead) }()
	c := &nativeTestClient{t: t, w: &Writer{w: clientWrite}, responses: make(chan Message, 100), done: done}
	c.closeFn = func() {
		clientWrite.Close()
		clientRead.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("server did not exit")
		}
	}
	go func() {
		r := bufio.NewReader(clientRead)
		for {
			m, e := Read(r)
			if e != nil {
				return
			}
			c.responses <- m
		}
	}()
	c.send(1, "initialize", map[string]any{
		"initializationOptions": map[string]any{"semanticTokens": true},
		"processId":             os.Getpid(),
		"rootUri":               URI(dir),
		"capabilities": map[string]any{"textDocument": map[string]any{
			"definition":     map[string]any{"linkSupport": true},
			"documentSymbol": map[string]any{"hierarchicalDocumentSymbolSupport": true},
			"semanticTokens": map[string]any{"requests": map[string]any{"full": true}, "tokenTypes": []string{"function", "variable", "namespace"}, "tokenModifiers": []string{"declaration", "definition"}, "formats": []string{"relative"}},
		}},
	})
	m := c.wait(1)
	if m["error"] != nil {
		t.Fatalf("initialize: %#v", m)
	}
	c.send(0, "initialized", map[string]any{})
	return c
}

func (c *nativeTestClient) send(id int, method string, params any) {
	c.t.Helper()
	m := Message{"jsonrpc": "2.0", "method": method, "params": params}
	if id > 0 {
		m["id"] = id
	}
	if err := c.w.Write(m); err != nil {
		c.t.Fatal(err)
	}
}

// request sends a request and returns its reply.
func (c *nativeTestClient) request(t *testing.T, id int, method string, params any) Message {
	t.Helper()
	c.send(id, method, params)
	return c.wait(id)
}

func (c *nativeTestClient) wait(id int) Message {
	c.t.Helper()
	return c.take(func(m Message) bool {
		n, ok := m["id"].(float64)
		return ok && int(n) == id
	}, id)
}

// waitNotification reads messages until one with the given method
// arrives (e.g. textDocument/publishDiagnostics). Non-matching messages
// are stashed for later wait/waitNotification calls.
func (c *nativeTestClient) waitNotification(method string) Message {
	c.t.Helper()
	return c.take(func(m Message) bool { return text(m["method"]) == method }, -1)
}

func (c *nativeTestClient) take(pred func(Message) bool, id int) Message {
	c.t.Helper()
	for i, m := range c.stash {
		if pred(m) {
			c.stash = append(c.stash[:i], c.stash[i+1:]...)
			return m
		}
	}
	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	for {
		select {
		case m := <-c.responses:
			if m["method"] != nil && m["id"] != nil {
				// Server-initiated request: answer it, never a reply
				// to one of our requests.
				c.w.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": nil})
				continue
			}
			if pred(m) {
				return m
			}
			c.stash = append(c.stash, m)
		case <-timer.C:
			c.t.Fatalf("timed out waiting for LSP response %d", id)
		}
	}
}

func (c *nativeTestClient) close() { c.closeFn() }

func writeNativeFixture(t *testing.T) (dir, main string) {
	t.Helper()
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/dual\n\ngo 1.27\n"), 0644)
	main = filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte("package main\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()) }\n"), 0644)
	return dir, main
}

func TestNativeDispatchDecline(t *testing.T) {
	// A handler that declines is answered with the method-appropriate
	// empty result (null for hover); a handler that answers
	// short-circuits. There is no backend left to fall back to.
	called := false
	prevHover, hadHover := nativeHandlers["textDocument/hover"]
	registerNative("textDocument/hover", func(s *Server, m Message) (bool, error) {
		called = true
		return false, nil
	})
	defer func() {
		if hadHover {
			nativeHandlers["textDocument/hover"] = prevHover
		} else {
			delete(nativeHandlers, "textDocument/hover")
		}
	}()
	dir, main := writeNativeFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": "package main\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()) }\n"}})
	// Declining handler: request still answered, with a null result.
	c.send(2, "textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": map[string]any{"line": 4, "character": 14}})
	resp := c.wait(2)
	if !called {
		t.Fatal("declining native handler was not called")
	}
	if resp["error"] != nil || resp["result"] != nil {
		t.Fatalf("declined request reply: %#v", resp)
	}
}

func TestNativeGoFilesNotHandled(t *testing.T) {
	// .go documents are never handled natively: the extension routes
	// plain Go to the Go extension. The native handler must not run,
	// and the request is answered with a null result.
	called := false
	registerNative("textDocument/definition", func(s *Server, m Message) (bool, error) {
		called = true
		_ = s.replyResult(m, nil)
		return true, nil
	})
	defer delete(nativeHandlers, "textDocument/definition")
	dir, main := writeNativeFixture(t)
	goName := filepath.Join(dir, "helper.go")
	os.WriteFile(goName, []byte("package main\nfunc GoHelper() string { return \"go\" }\n"), 0644)
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": "package main\n\nfunc main() { println(GoHelper()) }\n"}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": "package main\nfunc GoHelper() string { return \"go\" }\n"}})
	c.send(3, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": URI(goName)}, "position": map[string]any{"line": 0, "character": 0}})
	m := c.wait(3)
	if called {
		t.Fatal("native handler ran for a .go document")
	}
	if m["error"] != nil || m["result"] != nil {
		t.Fatalf(".go definition reply: %#v", m)
	}
}

func TestNativeInitialize(t *testing.T) {
	dir, _ := writeNativeFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	// Capabilities come from the native registry (formatting is always
	// advertised).
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(filepath.Join(dir, "main.goo")), "languageId": "goo", "version": 1, "text": "package main\n"}})
	c.send(5, "textDocument/formatting", map[string]any{"textDocument": map[string]any{"uri": URI(filepath.Join(dir, "main.goo"))}, "options": map[string]any{"tabSize": 4, "insertSpaces": true}})
	m := c.wait(5)
	if m["error"] != nil || m["result"] == nil {
		t.Fatalf("native formatting failed: %#v", m)
	}
}

func TestNativeCompletionPlumbing(t *testing.T) {
	dir, main := writeNativeFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	src := "package main\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()) }\n"
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	n := c.request(t, 7, "textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": sourcemap.At(src, strings.LastIndex(src, "问好")+len("问好"))})
	if n["error"] != nil {
		t.Fatalf("native=%#v", n)
	}
	labels := func(m Message) map[string]bool {
		out := map[string]bool{}
		items, _ := obj(m["result"])["items"].([]any)
		for _, v := range items {
			out[text(obj(v)["label"])] = true
		}
		return out
	}
	if !labels(n)["问好"] {
		t.Fatalf("completion lost 问好: native=%v", labels(n))
	}
}

// The server must advertise textDocumentSync: without it the client
// never sends didOpen/didChange, the server works off the on-disk
// text, and member completion after typing "fmt." sees no dot at the
// cursor (the bug this guards). Change sync must be on (Full=1 or
// Incremental=2), not None=0.
func TestNativeCapabilitiesAdvertiseDocumentSync(t *testing.T) {
	caps := (&Server{}).nativeCapabilities()
	sync, ok := caps["textDocumentSync"]
	if !ok {
		t.Fatal("nativeCapabilities does not advertise textDocumentSync; the client will not sync documents")
	}
	change := 0
	switch v := sync.(type) {
	case int:
		change = v
	case map[string]any:
		if openClose, _ := v["openClose"].(bool); !openClose {
			t.Fatalf("textDocumentSync.openClose is not true: %#v", v)
		}
		change, _ = v["change"].(int)
	default:
		t.Fatalf("textDocumentSync has unexpected shape: %#v", sync)
	}
	if change != 1 && change != 2 {
		t.Fatalf("textDocumentSync change kind is %d, want Full(1) or Incremental(2)", change)
	}
}

// Diagnostics are pushed via publishDiagnostics; advertising the pull
// provider as well makes VS Code show every diagnostic twice.
func TestNativeCapabilitiesNoDiagnosticProvider(t *testing.T) {
	caps := (&Server{}).nativeCapabilities()
	if _, ok := caps["diagnosticProvider"]; ok {
		t.Fatal("nativeCapabilities advertises diagnosticProvider alongside publishDiagnostics push; clients will duplicate diagnostics")
	}
}
