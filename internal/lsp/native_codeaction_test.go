package lsp

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"goo/internal/project"
	"goo/internal/sourcemap"
)

func codeActionList(t *testing.T, m Message) []any {
	t.Helper()
	if m["error"] != nil {
		t.Fatalf("codeAction failed: %#v", m)
	}
	list, _ := m["result"].([]any)
	return list
}

func findCodeAction(t *testing.T, actions []any, kind string) map[string]any {
	t.Helper()
	for _, v := range actions {
		a := obj(v)
		if text(a["kind"]) == kind {
			return a
		}
	}
	t.Fatalf("no code action of kind %q: %#v", kind, actions)
	return nil
}

// applyTextEdits applies LSP TextEdits to source (edits are sorted by
// start offset descending so earlier offsets stay valid).
func applyTextEdits(t *testing.T, source string, edits []any) string {
	t.Helper()
	type edit struct {
		start, end int
		text       string
	}
	list := []edit{}
	for _, v := range edits {
		e := obj(v)
		r := decodeRange(e["range"])
		list = append(list, edit{sourcemap.Offset(source, r.Start), sourcemap.Offset(source, r.End), text(e["newText"])})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].start > list[j].start })
	out := source
	for _, e := range list {
		out = out[:e.start] + e.text + out[e.end:]
	}
	return out
}

// actionEdits returns the edits of a code action for the given document.
// gopls answers with documentChanges while the native handler answers
// with changes; both shapes are accepted.
func actionEdits(t *testing.T, action map[string]any, uri string) []any {
	t.Helper()
	ed := obj(action["edit"])
	if changes := obj(ed["changes"]); len(changes) > 0 {
		if edits, _ := changes[uri].([]any); len(edits) > 0 {
			return edits
		}
	}
	if docs, _ := ed["documentChanges"].([]any); len(docs) > 0 {
		for _, v := range docs {
			d := obj(v)
			if text(obj(d["textDocument"])["uri"]) == uri {
				if edits, _ := d["edits"].([]any); len(edits) > 0 {
					return edits
				}
			}
		}
	}
	t.Fatalf("action has no edits for %s: %#v", uri, action)
	return nil
}

// compileErrors recompiles the project on disk and returns its type/lowering
// errors as strings. An empty result means the sources compile.
func compileErrors(t *testing.T, dir string) []string {
	t.Helper()
	p, err := project.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	errs := []string{}
	for _, e := range r.Errors {
		errs = append(errs, e.Error())
	}
	return errs
}

func hasErrorContaining(errs []string, substr string) bool {
	for _, e := range errs {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

func writeGoMod(t *testing.T, dir, module string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+module+"\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
}

func codeActionParams(uri string, source string, only []string, diags []any) map[string]any {
	kinds := []any{}
	for _, k := range only {
		kinds = append(kinds, k)
	}
	ctx := map[string]any{"only": kinds}
	if diags != nil {
		ctx["diagnostics"] = diags
	}
	return map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"range": map[string]any{
			"start": map[string]any{"line": 0, "character": 0},
			"end":   sourcemap.At(source, len(source)),
		},
		"context": ctx,
	}
}

func undefinedDiag(source, name string) map[string]any {
	at := strings.Index(source, name)
	return map[string]any{
		"range":    sourcemap.Range{Start: sourcemap.At(source, at), End: sourcemap.At(source, at+len(name))},
		"severity": 1,
		"source":   "gopls",
		"message":  "undefined: " + name,
	}
}

func waitStdlibIndex(t *testing.T) {
	t.Helper()
	ensureStdlibIndex()
	deadline := time.Now().Add(60 * time.Second)
	for !stdlibIndexReady() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !stdlibIndexReady() {
		t.Fatal("stdlib index did not load (go list std failed or timed out)")
	}
}

func TestNativeCodeActionOrganizeImports(t *testing.T) {
	dir := t.TempDir()
	writeGoMod(t, dir, "example.com/ca")
	source := "package main\n\nimport (\n\t\"os\"\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc main() {\n\tfmt.Println(\"ok\")\n\t_ = strings.TrimSpace(\" x \")\n}\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); !hasErrorContaining(errs, "imported and not used") {
		t.Fatalf("fixture should start with an unused-import error, got: %v", errs)
	}
	d := startDual(t, dir)
	uri := URI(main)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "goo", "version": 1, "text": source}})
	_, n := d.request(t, 7, "textDocument/codeAction", codeActionParams(uri, source, []string{"source.organizeImports"}, nil))
	action := findCodeAction(t, codeActionList(t, n), "source.organizeImports")
	fixed := applyTextEdits(t, source, actionEdits(t, action, uri))
	want := "package main\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc main() {\n\tfmt.Println(\"ok\")\n\t_ = strings.TrimSpace(\" x \")\n}\n"
	if fixed != want {
		t.Fatalf("organize imports produced:\n%s\nwant:\n%s", fixed, want)
	}
	// The organized source still compiles.
	if err := os.WriteFile(main, []byte(fixed), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); len(errs) != 0 {
		t.Fatalf("organized source has errors: %v", errs)
	}
}

func TestNativeCodeActionOrganizeImportsMatchesGopls(t *testing.T) {
	// Dual comparison: gopls must offer the same kind of action for the
	// same fixture, and applying its edits must give the same result.
	dir := t.TempDir()
	writeGoMod(t, dir, "example.com/ca")
	source := "package main\n\nimport (\n\t\"os\"\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc main() {\n\tfmt.Println(\"ok\")\n\t_ = strings.TrimSpace(\" x \")\n}\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	d := startDual(t, dir)
	uri := URI(main)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "goo", "version": 1, "text": source}})
	g, n := d.request(t, 7, "textDocument/codeAction", codeActionParams(uri, source, []string{"source.organizeImports"}, nil))
	nativeFixed := applyTextEdits(t, source, actionEdits(t, findCodeAction(t, codeActionList(t, n), "source.organizeImports"), uri))
	goplsFixed := applyTextEdits(t, source, actionEdits(t, findCodeAction(t, codeActionList(t, g), "source.organizeImports"), uri))
	if goplsFixed != nativeFixed {
		t.Fatalf("gopls organize imports differs:\n%s\nnative:\n%s", goplsFixed, nativeFixed)
	}
}

func TestNativeCodeActionMissingImportLocal(t *testing.T) {
	dir := t.TempDir()
	writeGoMod(t, dir, "example.com/ca")
	utilsDir := filepath.Join(dir, "utils")
	if err := os.MkdirAll(utilsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(utilsDir, "utils.goo"), []byte("package utils\n\npub func 问好() string { return \"hi\" }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	source := "package main\n\nfunc main() { println(utils.问好()) }\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); !hasErrorContaining(errs, "undefined: utils") {
		t.Fatalf("fixture should start with undefined utils, got: %v", errs)
	}
	d := startDual(t, dir)
	utilsURI := URI(filepath.Join(utilsDir, "utils.goo"))
	mainURI := URI(main)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": utilsURI, "languageId": "goo", "version": 1, "text": "package utils\n\npub func 问好() string { return \"hi\" }\n"}})
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": mainURI, "languageId": "goo", "version": 1, "text": source}})
	diags := []any{undefinedDiag(source, "utils")}
	_, n := d.request(t, 7, "textDocument/codeAction", codeActionParams(mainURI, source, []string{"quickfix"}, diags))
	action := findCodeAction(t, codeActionList(t, n), "quickfix")
	if got := text(action["title"]); !strings.Contains(got, "example.com/ca/utils") {
		t.Fatalf("quickfix title %q should name the utils import", got)
	}
	fixed := applyTextEdits(t, source, actionEdits(t, action, mainURI))
	if !strings.Contains(fixed, "import \"example.com/ca/utils\"") {
		t.Fatalf("missing-import fix did not add the import:\n%s", fixed)
	}
	// The fixed source compiles and the undefined diagnostic is gone.
	if err := os.WriteFile(main, []byte(fixed), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); len(errs) != 0 {
		t.Fatalf("fixed source has errors: %v", errs)
	}
}

func TestNativeCodeActionMissingImportStdlib(t *testing.T) {
	waitStdlibIndex(t)
	dir := t.TempDir()
	writeGoMod(t, dir, "example.com/ca")
	source := "package main\n\nfunc main() { fmt.Println(\"hi\") }\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); !hasErrorContaining(errs, "undefined: fmt") {
		t.Fatalf("fixture should start with undefined fmt, got: %v", errs)
	}
	d := startDual(t, dir)
	uri := URI(main)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "goo", "version": 1, "text": source}})
	diags := []any{undefinedDiag(source, "fmt")}
	_, n := d.request(t, 7, "textDocument/codeAction", codeActionParams(uri, source, []string{"quickfix"}, diags))
	action := findCodeAction(t, codeActionList(t, n), "quickfix")
	if got := text(action["title"]); !strings.Contains(got, "\"fmt\"") {
		t.Fatalf("quickfix title %q should name the fmt import", got)
	}
	fixed := applyTextEdits(t, source, actionEdits(t, action, uri))
	if !strings.Contains(fixed, "import \"fmt\"") {
		t.Fatalf("missing-import fix did not add the import:\n%s", fixed)
	}
	if err := os.WriteFile(main, []byte(fixed), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); len(errs) != 0 {
		t.Fatalf("fixed source has errors: %v", errs)
	}
}

func TestNativeCodeActionAmbiguousImportOfferedNothing(t *testing.T) {
	// rand is math/rand, crypto/rand and math/rand/v2: more than one
	// candidate, so no import is guessed.
	waitStdlibIndex(t)
	s, uris := testServer(t, "example.com/ca", map[string]string{
		"main.goo": "package main\n\nfunc main() { println(rand.Int()) }\n",
	})
	source := "package main\n\nfunc main() { println(rand.Int()) }\n"
	f := s.completionFile(uris["main.goo"])
	if f == nil {
		t.Fatal("no completion file for fixture")
	}
	diags := []any{undefinedDiag(source, "rand")}
	if actions := missingImportActions(f, source, uris["main.goo"], diags); len(actions) != 0 {
		t.Fatalf("ambiguous import should offer nothing, got: %#v", actions)
	}
}

func TestNativeCodeActionOrganizeImportsKeepsComments(t *testing.T) {
	dir := t.TempDir()
	writeGoMod(t, dir, "example.com/ca")
	source := "package main\n\nimport (\n\t// formatting helpers\n\t\"fmt\" // printing\n\t// doomed\n\t\"os\"\n\t\"strings\" // trimming\n\t// keep me\n)\n\nfunc main() {\n\tfmt.Println(\"ok\")\n\t_ = strings.TrimSpace(\" x \")\n}\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); !hasErrorContaining(errs, "imported and not used") {
		t.Fatalf("fixture should start with an unused-import error, got: %v", errs)
	}
	d := startDual(t, dir)
	uri := URI(main)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "goo", "version": 1, "text": source}})
	_, n := d.request(t, 7, "textDocument/codeAction", codeActionParams(uri, source, []string{"source.organizeImports"}, nil))
	action := findCodeAction(t, codeActionList(t, n), "source.organizeImports")
	fixed := applyTextEdits(t, source, actionEdits(t, action, uri))
	// The comments on the kept imports survive (doc above, trailing on
	// the line, free-floating at the end of the block); the comment on
	// the removed import goes away with it.
	want := "package main\n\nimport (\n\t// formatting helpers\n\t\"fmt\" // printing\n\t\"strings\" // trimming\n\t// keep me\n)\n\nfunc main() {\n\tfmt.Println(\"ok\")\n\t_ = strings.TrimSpace(\" x \")\n}\n"
	if fixed != want {
		t.Fatalf("organize imports produced:\n%s\nwant:\n%s", fixed, want)
	}
	// The organized source still compiles.
	if err := os.WriteFile(main, []byte(fixed), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); len(errs) != 0 {
		t.Fatalf("organized source has errors: %v", errs)
	}
}

func TestNativeCodeActionMissingImportThirdParty(t *testing.T) {
	// github.com/mozillazg/go-pinyin is required by the module but no
	// file imports it yet: the quickfix must still offer it. go.sum is
	// written out so `go list` resolves the module from the cache
	// without the network.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/ca\n\ngo 1.27\n\nrequire github.com/mozillazg/go-pinyin v0.21.0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), []byte("github.com/mozillazg/go-pinyin v0.21.0 h1:Wo8/NT45z7P3er/9YSLHA3/kjZzbLz5hR7i+jGeIGao=\ngithub.com/mozillazg/go-pinyin v0.21.0/go.mod h1:iR4EnMMRXkfpFVV5FMi4FNB6wGq9NV6uDWbUuPhP4Yc=\n"), 0644); err != nil {
		t.Fatal(err)
	}
	source := "package main\n\nfunc main() { println(pinyin.LazyPinyin(\"你好\", pinyin.NewArgs())) }\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); !hasErrorContaining(errs, "undefined: pinyin") {
		t.Fatalf("fixture should start with undefined pinyin, got: %v", errs)
	}
	d := startDual(t, dir)
	uri := URI(main)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "goo", "version": 1, "text": source}})
	// The third-party index loads in the background (warmed at server
	// start); wait for it before asking, or the first request races it.
	deadline := time.Now().Add(60 * time.Second)
	for !thirdPartyIndexReady(dir) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !thirdPartyIndexReady(dir) {
		t.Fatal("third-party index did not load")
	}
	diags := []any{undefinedDiag(source, "pinyin")}
	_, n := d.request(t, 7, "textDocument/codeAction", codeActionParams(uri, source, []string{"quickfix"}, diags))
	action := findCodeAction(t, codeActionList(t, n), "quickfix")
	if got := text(action["title"]); !strings.Contains(got, "github.com/mozillazg/go-pinyin") {
		t.Fatalf("quickfix title %q should name the go-pinyin import", got)
	}
	fixed := applyTextEdits(t, source, actionEdits(t, action, uri))
	// The declared name (pinyin) differs from the last path element
	// (go-pinyin), so the fix carries an explicit alias.
	if !strings.Contains(fixed, "\"github.com/mozillazg/go-pinyin\"") {
		t.Fatalf("missing-import fix did not add the import:\n%s", fixed)
	}
	// The fixed source compiles and the undefined diagnostic is gone.
	if err := os.WriteFile(main, []byte(fixed), 0644); err != nil {
		t.Fatal(err)
	}
	if errs := compileErrors(t, dir); len(errs) != 0 {
		t.Fatalf("fixed source has errors: %v", errs)
	}
}

func TestNativeCodeActionStdlibIndexWarmedUp(t *testing.T) {
	// The stdlib index must be ready before the first quickfix request,
	// not only after one: reset it, start a server, open a document, and
	// check readiness without ever sending a codeAction request. A
	// leftover load from an earlier test is drained first so the reset
	// cannot race it.
	waitStdlibIndex(t)
	stdlibIndex.Lock()
	stdlibIndex.started = false
	stdlibIndex.ready = false
	stdlibIndex.byName = nil
	stdlibIndex.Unlock()
	dir := t.TempDir()
	writeGoMod(t, dir, "example.com/ca")
	source := "package main\n\nfunc main() { fmt.Println(\"hi\") }\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	c := startNativeTestServer(t, dir, true)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": source}})
	deadline := time.Now().Add(60 * time.Second)
	for !stdlibIndexReady() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !stdlibIndexReady() {
		t.Fatal("stdlib index was not warmed up before the first quickfix request")
	}
}

func TestNativeCodeActionNoActionsFallsBack(t *testing.T) {
	// With no organize work to do and no usable diagnostic, the native
	// handler declines and the request is answered by gopls instead.
	dir := t.TempDir()
	writeGoMod(t, dir, "example.com/ca")
	source := "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"ok\") }\n"
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	d := startDual(t, dir)
	uri := URI(main)
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "goo", "version": 1, "text": source}})
	g, n := d.request(t, 7, "textDocument/codeAction", codeActionParams(uri, source, []string{"source.organizeImports"}, nil))
	// Both sides agree there is nothing to organize (gopls returns no
	// organize-imports action for an already tidy file).
	for _, m := range []Message{g, n} {
		for _, v := range codeActionList(t, m) {
			if text(obj(v)["kind"]) == "source.organizeImports" {
				t.Fatalf("unexpected organize-imports action: %#v", m["result"])
			}
		}
	}
}
