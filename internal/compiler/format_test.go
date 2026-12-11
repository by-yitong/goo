package compiler

import (
	"strings"
	"testing"
)

func TestFormatPublicVarConst(t *testing.T) {
	source := `package lib
pub var 计数 int = 1
pub const 限额 = 100
pub var (
	甲 int
	乙 string
)
pub const (
	丙 = 1
	丁 = 2
)
var 私有 int
`
	out, err := Format(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"pub var 计数 int = 1", "pub const 限额 = 100", "pub var (", "pub const (", "var 私有 int"} {
		if !strings.Contains(out, piece) {
			t.Errorf("missing %s\n%s", piece, out)
		}
	}
	again, err := Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}
}

func TestFormatPublicType(t *testing.T) {
	source := `package lib
pub type 工具 struct{ pub 名字 string; 内部值 int }
pub type (
	助手 struct{ 值 int }
	帮手 struct{}
)
type 内部 struct{}
`
	out, err := Format(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"pub type 工具 struct", "pub 名字 string", "内部值", "pub type (", "助手 struct", "帮手", "type 内部 struct"} {
		if !strings.Contains(out, piece) {
			t.Errorf("missing %s\n%s", piece, out)
		}
	}
	if strings.Contains(out, "pub 内部值") {
		t.Errorf("unmarked field got pub:\n%s", out)
	}
	again, err := Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}
}

func TestFormatGoo(t *testing.T) {
	source := `package main
pub func 绘制(x int,{颜色 string="black"}){println(x,颜色)}
func get()(int,error){return 1,nil}
func main(){f:=(){println("lambda")};f(); data:={"x":[1,null]};_ = data; x:=get() catch(e){if e!=nil{yield 2};panic(e)};绘制(x,颜色:"red")}
`
	out, err := Format(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"pub func 绘制", "{颜色 string = \"black\"}", "catch (e)", "yield 2", "() {", "颜色: \"red\""} {
		if !strings.Contains(out, piece) {
			t.Errorf("missing %s\n%s", piece, out)
		}
	}
	again, err := Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}
}

func TestFormatPublicFuncWithDocComment(t *testing.T) {
	// Regression: formatting turned `pub func 获取数据` with a doc comment
	// into `func// 获取数据 获取xx数据\n__goo_format_1__()`.
	source := `package utils

import "fmt"

// 获取数据 获取xx数据
pub func 获取数据() string {
	fmt.Println("1111")
	return "12312"
}
`
	out, err := Format(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"pub func 获取数据", "// 获取数据 获取xx数据"} {
		if !strings.Contains(out, piece) {
			t.Errorf("missing %s\n%s", piece, out)
		}
	}
	if strings.Contains(out, "__goo_format_") {
		t.Errorf("placeholder leaked:\n%s", out)
	}
	again, err := Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}
}

func TestFormatCatchLastStatement(t *testing.T) {
	// A multi-line placeholder as the last statement must not gain a
	// blank line before the block's closing brace; a blank line the
	// source does have after a catch must be kept, not dropped.
	last := `package main
func get() (int, error) { return 1, nil }
func main() {
	x := get() catch (e) {
		if e != nil {
			yield 2
		}
		panic(e)
	}
}
`
	out, err := Format(last)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "\n\n}") {
		t.Errorf("spurious blank line before closing brace:\n%s", out)
	}
	again, err := Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}

	withBlank := `package main
func get() (int, error) { return 1, nil }
func main() {
	x := get() catch (e) {
		if e != nil {
			yield 2
		}
		panic(e)
	}

	println(x)
}
`
	out, err = Format(withBlank)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "}\n\n\tprintln(x)") {
		t.Errorf("source blank line after catch not kept:\n%s", out)
	}
	again, err = Format(out)
	if err != nil || again != out {
		t.Fatalf("not idempotent %v\n%s\n%s", err, out, again)
	}
}

func TestFormatCommentsAndMethods(t *testing.T) {
	source := `//go:build windows

// Package main keeps its docs.
package main

type Tool struct{}
// 绘制 docs.
pub func(t Tool) 绘制({x int=1}) {
 // body comment
 println(x) // end comment
}
`
	out, err := Format(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"//go:build windows", "// Package main keeps its docs.", "// 绘制 docs.", "// body comment", "// end comment", "pub func (t Tool) 绘制"} {
		if !strings.Contains(out, piece) {
			t.Errorf("missing %s\n%s", piece, out)
		}
	}
	again, err := Format(out)
	if err != nil || again != out {
		t.Fatalf("not stable: %v\n%s\n%s", err, out, again)
	}
}

// A grouped import block must format even when the file also uses goo
// constructs: format.Node re-parses its output to sort grouped imports
// and chokes on the named-parameter placeholder (a bare identifier in
// the parameter list), returning empty. Rendering goes through
// go/printer with imports sorted on the AST instead.
func TestFormatGroupedImportsWithNamedParams(t *testing.T) {
	source := "package main\n\nimport (\n    \"fmt\"\n    \"basic/utils\"\n    \"errors\"\n)\n\npub func 绘制线条(x int, y int, {width int = 1, color string = \"black\"}) {\n\tfmt.Println(utils.获取数据(), errors.New(\"x\"), width, color)\n}\n"
	out, err := Format(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range []string{"import (", "\"basic/utils\"", "\"errors\"", "\"fmt\"", "pub func 绘制线条(x int, y int, {width int = 1, color string = \"black\"})"} {
		if !strings.Contains(out, piece) {
			t.Errorf("missing %s\n%s", piece, out)
		}
	}
	// Imports are sorted within the group.
	if strings.Index(out, "\"basic/utils\"") > strings.Index(out, "\"fmt\"") {
		t.Errorf("imports not sorted\n%s", out)
	}
	again, err := Format(out)
	if err != nil || again != out {
		t.Fatalf("not stable: %v\n%s\n%s", err, out, again)
	}
}
