package lsp

import (
	"bufio"
	"bytes"
	"goo/internal/project"
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"testing"
)

func TestLoweringDiagnosticRange(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/diag\n\ngo 1.27\n"), 0644)
	source := "package main\nfunc 问好({名字 string = \"x\"}) {}\nfunc main(){ 问好(不存在: 1) }\n"
	name := filepath.Join(dir, "main.goo")
	os.WriteFile(name, []byte(source), 0644)
	p, err := project.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	s := New(&buf)
	uri := URI(name)
	s.Open[uri] = true
	s.Documents[name] = source
	for n, out := range r.Files {
		s.Outputs[URI(n)] = out
	}
	s.publishSyntaxDiagnostics(r)
	m, err := Read(bufio.NewReader(&buf))
	if err != nil {
		t.Fatal(err)
	}
	diags, _ := obj(m["params"])["diagnostics"].([]any)
	for _, d := range diags {
		dm := obj(d)
		if text(dm["message"]) != "unknown named parameter 不存在" {
			continue
		}
		rng := decodeRange(dm["range"])
		got := source[sourcemap.Offset(source, rng.Start):sourcemap.Offset(source, rng.End)]
		if got != "不存在" {
			t.Fatalf("diagnostic range covers %q, want 不存在: %#v", got, dm)
		}
		return
	}
	t.Fatalf("missing lowering diagnostic: %#v", diags)
}
