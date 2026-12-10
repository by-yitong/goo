package parser

import (
	"go/ast"
	"go/token"
	"strings"
	"testing"
)

// A doc comment above `pub func` must survive as the FuncDecl's Doc.
// parseDecl used to consume `pub` with p.next(), which clears
// leadComment, so Doc was nil and hover on a call showed only the
// definition location, never the comment.
func TestPubFuncDocComment(t *testing.T) {
	src := "package utils\n\n// 获取数据 获取xx数据\npub func 获取数据() string {\n\treturn \"12312\"\n}\n"
	fset := token.NewFileSet()
	file, _, err := Parse(fset, "utils.goo", []byte(src))
	if err != nil {
		t.Fatalf("parse pub func: %v", err)
	}
	if len(file.Decls) != 1 {
		t.Fatalf("decls = %d, want 1", len(file.Decls))
	}
	decl, ok := file.Decls[0].(*ast.FuncDecl)
	if !ok {
		t.Fatalf("decl is %T, want *ast.FuncDecl", file.Decls[0])
	}
	if decl.Doc == nil {
		t.Fatal("pub func Doc is nil, want the doc comment")
	}
	if !strings.Contains(decl.Doc.Text(), "获取数据 获取xx数据") {
		t.Fatalf("Doc = %q, want it to contain the comment", decl.Doc.Text())
	}
}

// The same must hold for `pub type`: the doc comment above `pub`
// belongs to the type declaration.
func TestPubTypeDocComment(t *testing.T) {
	src := "package lib\n\n// 工具箱\npub type 工具 struct {\n\t名字 string\n}\n"
	fset := token.NewFileSet()
	file, _, err := Parse(fset, "lib.goo", []byte(src))
	if err != nil {
		t.Fatalf("parse pub type: %v", err)
	}
	if len(file.Decls) != 1 {
		t.Fatalf("decls = %d, want 1", len(file.Decls))
	}
	decl, ok := file.Decls[0].(*ast.GenDecl)
	if !ok {
		t.Fatalf("decl is %T, want *ast.GenDecl", file.Decls[0])
	}
	if decl.Doc == nil {
		t.Fatal("pub type Doc is nil, want the doc comment")
	}
	if !strings.Contains(decl.Doc.Text(), "工具箱") {
		t.Fatalf("Doc = %q, want it to contain the comment", decl.Doc.Text())
	}
}
