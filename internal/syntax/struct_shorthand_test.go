package parser

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/token"
	"testing"
)

// `struct Name { ... }` is a declaration shorthand for
// `type Name struct { ... }`: it must parse to the same GenDecl a type
// declaration produces, with the shorthand origin recorded in
// ext.StructShorthand for the formatter.
func TestStructShorthand(t *testing.T) {
	src := `package main

struct Result {
	名称 string
	代码 int
}
`
	fset := token.NewFileSet()
	file, ext, err := Parse(fset, "main.goo", []byte(src))
	if err != nil {
		t.Fatalf("parse struct shorthand: %v", err)
	}
	if len(file.Decls) != 1 {
		t.Fatalf("decls = %d, want 1", len(file.Decls))
	}
	decl, ok := file.Decls[0].(*ast.GenDecl)
	if !ok {
		t.Fatalf("decl is %T, want *ast.GenDecl", file.Decls[0])
	}
	if decl.Tok != token.TYPE {
		t.Fatalf("GenDecl.Tok = %v, want type", decl.Tok)
	}
	if len(decl.Specs) != 1 {
		t.Fatalf("specs = %d, want 1", len(decl.Specs))
	}
	spec, ok := decl.Specs[0].(*ast.TypeSpec)
	if !ok {
		t.Fatalf("spec is %T, want *ast.TypeSpec", decl.Specs[0])
	}
	if spec.Name.Name != "Result" {
		t.Fatalf("type name = %q, want Result", spec.Name.Name)
	}
	st, ok := spec.Type.(*ast.StructType)
	if !ok {
		t.Fatalf("spec type is %T, want *ast.StructType", spec.Type)
	}
	if len(st.Fields.List) != 2 {
		t.Fatalf("fields = %d, want 2", len(st.Fields.List))
	}
	if _, ok := ext.StructShorthand[spec]; !ok {
		t.Fatal("StructShorthand does not record the shorthand TypeSpec")
	}
}

func TestStructShorthandPub(t *testing.T) {
	src := "package lib\n\npub struct 工具 { pub 名字 string; 内部值 int }\n"
	_, ext, err := Parse(token.NewFileSet(), "lib.goo", []byte(src))
	if err != nil {
		t.Fatalf("parse pub struct shorthand: %v", err)
	}
	if len(ext.PublicTypes) != 1 {
		t.Fatalf("PublicTypes = %d, want 1", len(ext.PublicTypes))
	}
	for spec := range ext.PublicTypes {
		if spec.Name.Name != "工具" {
			t.Fatalf("public type = %q, want 工具", spec.Name.Name)
		}
		if _, ok := ext.StructShorthand[spec]; !ok {
			t.Fatal("StructShorthand does not record the pub shorthand TypeSpec")
		}
	}
	if len(ext.PublicFields) != 1 {
		t.Fatalf("PublicFields = %d, want 1", len(ext.PublicFields))
	}
}

func TestStructShorthandLocal(t *testing.T) {
	src := `package main

func f() {
	struct 局部 { 值 int }
	_ = 局部{值: 1}
}
`
	fset := token.NewFileSet()
	file, ext, err := Parse(fset, "main.goo", []byte(src))
	if err != nil {
		t.Fatalf("parse local struct shorthand: %v", err)
	}
	fn := file.Decls[0].(*ast.FuncDecl)
	stmt, ok := fn.Body.List[0].(*ast.DeclStmt)
	if !ok {
		t.Fatalf("first statement is %T, want *ast.DeclStmt", fn.Body.List[0])
	}
	decl, ok := stmt.Decl.(*ast.GenDecl)
	if !ok || decl.Tok != token.TYPE {
		t.Fatalf("local decl is %T/%v, want GenDecl/type", stmt.Decl, decl.Tok)
	}
	spec := decl.Specs[0].(*ast.TypeSpec)
	if spec.Name.Name != "局部" {
		t.Fatalf("local type name = %q, want 局部", spec.Name.Name)
	}
	if _, ok := ext.StructShorthand[spec]; !ok {
		t.Fatal("StructShorthand does not record the local shorthand TypeSpec")
	}
}

// Anonymous struct types and literals must keep parsing as expressions:
// `struct` followed by `{` (not an identifier) is not a declaration.
func TestStructShorthandAnonymousUnchanged(t *testing.T) {
	src := `package main

func f() {
	x := struct{ 值 int }{值: 1}
	_ = x
	struct{}{}
	var _ struct{}
}
`
	if _, _, err := Parse(token.NewFileSet(), "main.goo", []byte(src)); err != nil {
		t.Fatalf("parse anonymous struct uses: %v", err)
	}
}

// The shorthand must lower to exactly the AST `type Name struct { ... }`
// produces: printing both parses gives identical output.
func TestStructShorthandPrintsAsTypeDecl(t *testing.T) {
	shorthand := "package main\n\nstruct Result {\n\t名称 string\n\t代码 int\n}\n"
	typed := "package main\n\ntype Result struct {\n\t名称 string\n\t代码 int\n}\n"
	render := func(src string) string {
		file, _, err := Parse(token.NewFileSet(), "main.goo", []byte(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		var buf bytes.Buffer
		if err := format.Node(&buf, token.NewFileSet(), file); err != nil {
			t.Fatalf("print: %v", err)
		}
		return buf.String()
	}
	if got, want := render(shorthand), render(typed); got != want {
		t.Fatalf("shorthand prints as:\n%s\nwant (type form):\n%s", got, want)
	}
}
