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

// Dual-path test framework: the same fixture boots two servers, one on the
// gopls backend and one on the native backend. The same request goes to
// both and the test compares the replies. Native handlers that are not
// implemented yet fall back to gopls, so a dual test passes as soon as the
// plumbing works and keeps passing while features migrate one by one.

type nativeTestClient struct {
	t         *testing.T
	w         *Writer
	responses chan Message
	stash     []Message
	done      chan error
	closeFn   func()
}

func startNativeTestServer(t *testing.T, dir string, native bool) *nativeTestClient {
	t.Helper()
	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	s := New(serverWrite)
	s.Native = native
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
		t.Fatalf("initialize (%v): %#v", native, m)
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

// dual runs one fixture under both backends.
type dual struct {
	gopls, native *nativeTestClient
}

func startDual(t *testing.T, dir string) *dual {
	t.Helper()
	d := &dual{gopls: startNativeTestServer(t, dir, false), native: startNativeTestServer(t, dir, true)}
	t.Cleanup(func() { d.gopls.close(); d.native.close() })
	return d
}

// send delivers a notification to both servers.
func (d *dual) send(id int, method string, params any) {
	d.gopls.send(id, method, params)
	d.native.send(id, method, params)
}

// request sends the same request to both servers and returns both replies.
func (d *dual) request(t *testing.T, id int, method string, params any) (Message, Message) {
	t.Helper()
	d.gopls.send(id, method, params)
	d.native.send(id, method, params)
	return d.gopls.wait(id), d.native.wait(id)
}

func writeDualFixture(t *testing.T) (dir, main string) {
	t.Helper()
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/dual\n\ngo 1.27\n"), 0644)
	main = filepath.Join(dir, "main.goo")
	os.WriteFile(main, []byte("package main\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()) }\n"), 0644)
	return dir, main
}

func TestNativeDispatchFallback(t *testing.T) {
	// A handler that declines must fall through to gopls; a handler that
	// answers must short-circuit it. .go documents must never go native.
	called := false
	registerNative("textDocument/__testNative", func(s *Server, m Message) (bool, error) {
		called = true
		return false, nil
	})
	defer delete(nativeHandlers, "textDocument/__testNative")
	dir, main := writeDualFixture(t)
	c := startNativeTestServer(t, dir, true)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": "package main\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()) }\n"}})
	// Declining handler: request still answered (by gopls fallback).
	c.send(2, "textDocument/__testNative", map[string]any{"textDocument": map[string]any{"uri": URI(main)}})
	resp := c.wait(2)
	if !called {
		t.Fatal("declining native handler was not called")
	}
	if resp["error"] == nil && resp["result"] == nil {
		t.Fatalf("fallback produced no reply: %#v", resp)
	}
}

func TestNativeGoFilesStayOnGopls(t *testing.T) {
	called := false
	registerNative("textDocument/definition", func(s *Server, m Message) (bool, error) {
		called = true
		_ = s.replyResult(m, nil)
		return true, nil
	})
	defer delete(nativeHandlers, "textDocument/definition")
	dir, main := writeDualFixture(t)
	goName := filepath.Join(dir, "helper.go")
	os.WriteFile(goName, []byte("package main\nfunc GoHelper() string { return \"go\" }\n"), 0644)
	c := startNativeTestServer(t, dir, true)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": "package main\n\nfunc main() { println(GoHelper()) }\n"}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(goName), "languageId": "go", "version": 1, "text": "package main\nfunc GoHelper() string { return \"go\" }\n"}})
	c.send(3, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": URI(goName)}, "position": map[string]any{"line": 0, "character": 0}})
	m := c.wait(3)
	if called {
		t.Fatal("native handler ran for a .go document")
	}
	if m["error"] != nil {
		t.Fatalf("gopls definition for .go file failed: %#v", m)
	}
}

func TestNativeOnlyInitialize(t *testing.T) {
	t.Setenv("GOO_GOPLS", "/definitely/not/gopls")
	dir, _ := writeDualFixture(t)
	c := startNativeTestServer(t, dir, true)
	defer c.close()
	// Reaching here means initialize succeeded without gopls; capabilities
	// come from the native registry (formatting is always advertised).
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(filepath.Join(dir, "main.goo")), "languageId": "goo", "version": 1, "text": "package main\n"}})
	c.send(5, "textDocument/formatting", map[string]any{"textDocument": map[string]any{"uri": URI(filepath.Join(dir, "main.goo"))}, "options": map[string]any{"tabSize": 4, "insertSpaces": true}})
	m := c.wait(5)
	if m["error"] != nil || m["result"] == nil {
		t.Fatalf("native-only formatting failed: %#v", m)
	}
}

func TestDualCompletionPlumbing(t *testing.T) {
	// No native completion handler is registered yet, so both sides answer
	// via gopls. This test proves the dual harness itself works.
	dir, main := writeDualFixture(t)
	d := startDual(t, dir)
	src := "package main\n\npub func 问好() string { return \"hello\" }\n\nfunc main() { println(问好()) }\n"
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	g, n := d.request(t, 7, "textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": sourcemap.At(src, strings.LastIndex(src, "问好")+len("问好"))})
	if g["error"] != nil || n["error"] != nil {
		t.Fatalf("gopls=%#v native=%#v", g, n)
	}
	labels := func(m Message) map[string]bool {
		out := map[string]bool{}
		items, _ := obj(m["result"])["items"].([]any)
		for _, v := range items {
			out[text(obj(v)["label"])] = true
		}
		return out
	}
	if !labels(g)["问好"] || !labels(n)["问好"] {
		t.Fatalf("completion lost 问好: gopls=%v native=%v", labels(g), labels(n))
	}
}
