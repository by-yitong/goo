package compiler_test

import (
	"goo/internal/compiler"
	"goo/internal/project"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `struct Result { ... }` must compile and run exactly like
// `type Result struct { ... }`, including field access and literals.
func TestStructShorthandEndToEnd(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import "fmt"
struct Result { 名称 string; 代码 int }
func main(){ r := Result{名称: "ok", 代码: 7}; fmt.Println(r.名称, r.代码) }
`})
	if err != nil {
		t.Fatal(err)
	}
	if out != "ok 7\n" {
		t.Fatalf("got %q", out)
	}
}

// The shorthand lowers to the same generated Go as the type form: the
// generated file carries `type Result struct` and no trace of the
// shorthand spelling.
func TestStructShorthandGeneratedEqualsTypeForm(t *testing.T) {
	generated := func(t *testing.T, src string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.27\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.goo"), []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
		p, err := project.Open(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := p.Compile()
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Errors) > 0 {
			t.Fatalf("compile errors: %v", r.Errors)
		}
		var out string
		for _, f := range r.Files {
			out += f.Generated
		}
		return out
	}
	shorthand := generated(t, "package main\n\nstruct Result {\n\t名称 string\n\t代码 int\n}\n\nfunc main() { _ = Result{名称: \"ok\", 代码: 7} }\n")
	typed := generated(t, "package main\n\ntype Result struct {\n\t名称 string\n\t代码 int\n}\n\nfunc main() { _ = Result{名称: \"ok\", 代码: 7} }\n")
	if shorthand != typed {
		t.Fatalf("generated code differs:\n--- shorthand ---\n%s\n--- type form ---\n%s", shorthand, typed)
	}
	if !strings.Contains(shorthand, "type Result struct") {
		t.Fatalf("generated code lost the type declaration:\n%s", shorthand)
	}
}

// `pub struct` exports the type (Goo_ prefix) and its pub-marked fields,
// exactly like `pub type`.
func TestStructShorthandPub(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"lib/lib.goo": `package lib
pub struct 工具 { pub 名字 string; 内部值 int }
`, "main.goo": `package main
import("fmt";"example.com/test/lib")
func main(){t:=lib.工具{名字: "阿伟"};fmt.Println(t.名字)}
`}
	for name, src := range files {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0755)
		os.WriteFile(p, []byte(src), 0644)
	}
	p, err := project.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) > 0 {
		t.Fatalf("compile errors: %v", r.Errors)
	}
	var generated string
	for _, f := range r.Files {
		generated += f.Generated + "\n"
	}
	for _, want := range []string{"type Goo_工具 struct", "Goo_名字 string", "Goo_工具{Goo_名字:"} {
		if !strings.Contains(generated, want) {
			t.Fatalf("missing %q:\n%s", want, generated)
		}
	}
	if strings.Contains(generated, "Goo_内部值") {
		t.Fatalf("unmarked field should stay private:\n%s", generated)
	}
	_, out, err := compile(t, files)
	if err != nil {
		t.Fatal(err)
	}
	if out != "阿伟\n" {
		t.Fatalf("got %q", out)
	}
}

// Format must keep the `struct Name { ... }` shorthand spelling instead
// of expanding it to `type Name struct { ... }`, and formatting the
// result again must be a no-op. A plain type declaration next to it is
// unaffected.
func TestFormatStructShorthand(t *testing.T) {
	source := `package main
struct Result { 名称 string; 代码 int }
struct 空 {}
type 普通 struct{ 值 int }
`
	out, err := compiler.Format(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"struct Result {", "名称 string", "代码 int", "struct 空{}", "type 普通 struct"} {
		if !strings.Contains(out, piece) {
			t.Errorf("missing %q:\n%s", piece, out)
		}
	}
	if strings.Contains(out, "type Result struct") {
		t.Errorf("shorthand expanded to type form:\n%s", out)
	}
	again, err := compiler.Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}
}

// `pub struct` formats back to `pub struct`, not `pub type`, with the
// pub-marked fields kept.
func TestFormatStructShorthandPub(t *testing.T) {
	source := `package lib
pub struct 工具 { pub 名字 string; 内部值 int }
`
	out, err := compiler.Format(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"pub struct 工具", "pub 名字 string", "内部值"} {
		if !strings.Contains(out, piece) {
			t.Errorf("missing %q:\n%s", piece, out)
		}
	}
	if strings.Contains(out, "pub 内部值") {
		t.Errorf("unmarked field got pub:\n%s", out)
	}
	if strings.Contains(out, "pub type 工具") || strings.Contains(out, "type 工具 struct") {
		t.Errorf("pub shorthand expanded to type form:\n%s", out)
	}
	again, err := compiler.Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}
}

// A shorthand declared inside a function body is kept as well.
func TestFormatStructShorthandLocal(t *testing.T) {
	source := `package main
func f() {
	struct 局部 { 值 int }
	_ = 局部{值: 1}
}
`
	out, err := compiler.Format(source)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "struct 局部{") {
		t.Errorf("local shorthand not kept:\n%s", out)
	}
	if strings.Contains(out, "type 局部 struct") {
		t.Errorf("local shorthand expanded to type form:\n%s", out)
	}
	again, err := compiler.Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}
}
