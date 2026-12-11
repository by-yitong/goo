package lsp

import (
	"strings"
	"testing"

	"goo/internal/sourcemap"
)

func TestJSONStructAction(t *testing.T) {
	source := "package main\n\n{\"name\":\"goo\",\"user_id\":7,\"address\":{\"city\":\"x\"}}\n"
	rng := sourcemap.Range{
		Start: sourcemap.At(source, strings.Index(source, "{")),
		End:   sourcemap.At(source, strings.LastIndex(source, "}")+1),
	}
	action := jsonStructAction(source, "file:///main.goo", rng)
	if action == nil {
		t.Fatal("no action for JSON selection")
	}
	edits := obj(obj(action)["edit"])["changes"].(map[string]any)["file:///main.goo"].([]any)
	got := text(obj(edits[0])["newText"])
	want := "struct Root {\n\tName string `json:\"name\"`\n\tUserID int `json:\"user_id\"`\n\tAddress struct {\n\t\tCity string `json:\"city\"`\n\t} `json:\"address\"`\n}"
	if got != want {
		t.Fatalf("struct decl:\n%s\nwant:\n%s", got, want)
	}
	// Non-JSON selection: no action.
	bad := "package main\n\nfunc main() {}\n"
	rng = sourcemap.Range{Start: sourcemap.At(bad, 14), End: sourcemap.At(bad, 28)}
	if jsonStructAction(bad, "file:///main.goo", rng) != nil {
		t.Fatal("action offered for non-JSON selection")
	}
}

func TestJSONExpandCollapseActions(t *testing.T) {
	source := "package main\n\nfunc main() {\n\tvar a = {\"name\": \"goo\", \"address\": {\"city\": \"x\"}}\n\t_ = a\n}\n"
	at := sourcemap.At(source, strings.Index(source, "\"goo\""))
	actions := jsonExpandCollapseActions(source, "file:///main.goo", sourcemap.Range{Start: at, End: at})
	if len(actions) != 1 || text(obj(actions[0])["title"]) != "展开 JSON" {
		t.Fatalf("expand actions = %v", actions)
	}
	edits := obj(obj(actions[0])["edit"])["changes"].(map[string]any)["file:///main.goo"].([]any)
	got := text(obj(edits[0])["newText"])
	want := "{\n\t\t\"name\": \"goo\",\n\t\t\"address\": {\n\t\t\t\"city\": \"x\",\n\t\t},\n\t}"
	if got != want {
		t.Fatalf("expanded:\n%s\nwant:\n%s", got, want)
	}
	// Multi-line literal collapses back to one line.
	source = "package main\n\nfunc main() {\n\tvar a = " + want + "\n\t_ = a\n}\n"
	at = sourcemap.At(source, strings.Index(source, "\"goo\""))
	actions = jsonExpandCollapseActions(source, "file:///main.goo", sourcemap.Range{Start: at, End: at})
	if len(actions) != 1 || text(obj(actions[0])["title"]) != "收缩 JSON 为一行" {
		t.Fatalf("collapse actions = %v", actions)
	}
	edits = obj(obj(actions[0])["edit"])["changes"].(map[string]any)["file:///main.goo"].([]any)
	if got := text(obj(edits[0])["newText"]); got != `{"name": "goo", "address": {"city": "x"}}` {
		t.Fatalf("collapsed = %s", got)
	}
}
