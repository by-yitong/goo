package lsp

import (
	"strings"
	"testing"
)

// Alignment handlers added against gopls: prepareRename,
// semanticTokens/range, documentLink, typeHierarchy and codeLens.
func TestGoplsAlignmentHandlers(t *testing.T) {
	c := testClient(t)
	src := "package main\n\nimport \"fmt\"\n\n// See https://example.com/docs\ntype Shape interface {\n\tArea() float64\n}\n\ntype Circle struct {\n\tR float64\n}\n\nfunc (c Circle) Area() float64 { return 3.14 * c.R * c.R }\n\nfunc main() {\n\tvar s Shape = Circle{R: 2}\n\tfmt.Println(s.Area())\n}\n"
	uri := c.open("main.goo", src)
	// Lines: 5 type Shape, 9 type Circle, 13 Area method, 17 fmt.Println.

	m := c.request("textDocument/prepareRename", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     map[string]any{"line": 9, "character": 7},
	})
	if got := text(obj(m["result"])["placeholder"]); got != "Circle" {
		t.Fatalf("prepareRename placeholder = %q, want Circle (%#v)", got, m)
	}
	m = c.wait(c.send("textDocument/prepareRename", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     map[string]any{"line": 17, "character": 2},
	}))
	if m["error"] == nil {
		t.Fatalf("prepareRename on package fmt should fail: %#v", m)
	}

	m = c.request("textDocument/semanticTokens/range", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"range": map[string]any{
			"start": map[string]any{"line": 5, "character": 0},
			"end":   map[string]any{"line": 8, "character": 0},
		},
	})
	data, _ := obj(m["result"])["data"].([]any)
	if len(data) == 0 || len(data)%5 != 0 {
		t.Fatalf("semanticTokens/range data = %v", data)
	}
	if first, _ := data[0].(float64); first != 5 {
		t.Fatalf("semanticTokens/range first deltaLine = %v, want 5", data[0])
	}

	m = c.request("textDocument/documentLink", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	links, _ := m["result"].([]any)
	targets := []string{}
	for _, l := range links {
		targets = append(targets, text(obj(l)["target"]))
	}
	joined := strings.Join(targets, " ")
	if !strings.Contains(joined, "fmt") || !strings.Contains(joined, "https://example.com/docs") {
		t.Fatalf("documentLink targets = %v", targets)
	}

	prepare := func(line, char int) []any {
		m := c.request("textDocument/prepareTypeHierarchy", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     map[string]any{"line": line, "character": char},
		})
		items, _ := m["result"].([]any)
		return items
	}
	shape := prepare(5, 6)
	if len(shape) != 1 || text(obj(shape[0])["name"]) != "Shape" {
		t.Fatalf("prepareTypeHierarchy Shape = %#v", shape)
	}
	if obj(shape[0])["uri"] == nil || obj(shape[0])["range"] == nil {
		t.Fatalf("prepareTypeHierarchy Shape missing uri/range: %#v", shape[0])
	}
	m = c.request("typeHierarchy/subtypes", map[string]any{"item": shape[0]})
	subs, _ := m["result"].([]any)
	if len(subs) != 1 || text(obj(subs[0])["name"]) != "Circle" {
		t.Fatalf("Shape subtypes = %#v", subs)
	}
	circle := prepare(9, 7)
	if len(circle) != 1 || text(obj(circle[0])["name"]) != "Circle" {
		t.Fatalf("prepareTypeHierarchy Circle = %#v", circle)
	}
	m = c.request("typeHierarchy/supertypes", map[string]any{"item": circle[0]})
	supers, _ := m["result"].([]any)
	if len(supers) != 1 || text(obj(supers[0])["name"]) != "Shape" {
		t.Fatalf("Circle supertypes = %#v", supers)
	}

	m = c.request("textDocument/codeLens", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	lenses, _ := m["result"].([]any)
	titles := []string{}
	for _, l := range lenses {
		titles = append(titles, text(obj(obj(l)["command"])["title"]))
	}
	joined = strings.Join(titles, "|")
	if !strings.Contains(joined, "reference") {
		t.Fatalf("codeLens titles = %v", titles)
	}
}
