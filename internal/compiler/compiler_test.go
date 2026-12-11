package compiler_test

import (
	"goo/internal/project"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func compile(t *testing.T, files map[string]string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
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
		return dir, "", err
	}
	var messages []string
	for _, e := range r.Errors {
		messages = append(messages, e.Error())
	}
	if len(messages) > 0 {
		for name, f := range r.Files {
			t.Log(name + "\n" + f.Generated)
		}
		return dir, strings.Join(messages, "\n"), nil
	}
	overlay, err := p.Overlay(r)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", "-overlay", overlay, ".")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return dir, string(out), err
}
func TestPublicVarConst(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"lib/lib.goo": `package lib
pub var 计数 int = 1
pub const 限额 = 100
pub func 取值() int {
	var 计数 int = 99
	return 计数
}
`, "main.goo": `package main
import("fmt";"example.com/test/lib")
func main(){fmt.Println(lib.计数, lib.限额, lib.取值());lib.计数 = 5;fmt.Println(lib.计数)}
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
	for _, want := range []string{"var Goo_计数 int = 1", "const Goo_限额 = 100", "var 计数 int = 99"} {
		if !strings.Contains(generated, want) {
			t.Fatalf("missing %q:\n%s", want, generated)
		}
	}
	overlay, err := p.Overlay(r)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", "-overlay", overlay, ".")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "1 100 99\n5\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestPublicType(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"lib/lib.goo": `package lib
pub type 工具 struct{ pub 名字 string; 内部值 int }
type 内部 struct{ 值 int }
pub func 新建工具({名字 string}) 工具 { return 工具{名字: 名字, 内部值: 7} }
pub func (t 工具) 问好({称呼 string="你好"}) string { return 称呼 + "," + t.名字 }
pub func (t 工具) 取内部() int { return t.内部值 }
`, "main.goo": `package main
import("fmt";"example.com/test/lib")
func main(){t:=lib.工具{名字: "阿伟"};fmt.Println(t.名字, t.问好(), t.取内部());f:=t.问好;fmt.Println(f("嗨"))}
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
	if !strings.Contains(generated, "type Goo_工具 struct") {
		t.Fatalf("public type not exported as Goo_工具:\n%s", generated)
	}
	if !strings.Contains(generated, "Goo_名字 string") {
		t.Fatalf("public field not exported as Goo_名字:\n%s", generated)
	}
	if strings.Contains(generated, "Goo_内部值") {
		t.Fatalf("unmarked field should stay private:\n%s", generated)
	}
	if !strings.Contains(generated, "Goo_工具{Goo_名字:") {
		t.Fatalf("struct literal key for public field not renamed to Goo_名字:\n%s", generated)
	}
	if !strings.Contains(generated, "内部值: 7") {
		t.Fatalf("struct literal key for private field should stay 内部值:\n%s", generated)
	}
	if !strings.Contains(generated, "t.Goo_名字") {
		t.Fatalf("field access not renamed to Goo_名字:\n%s", generated)
	}
	if !strings.Contains(generated, "t.内部值") {
		t.Fatalf("private field access should stay t.内部值:\n%s", generated)
	}
	if !strings.Contains(generated, "func (t Goo_工具) Goo_问好") {
		t.Fatalf("method receiver not renamed to Goo_工具:\n%s", generated)
	}
	if strings.Contains(generated, "type 工具 struct") || strings.Contains(generated, "func (t 工具)") {
		t.Fatalf("original Chinese type name leaked into generated code:\n%s", generated)
	}
	if !strings.Contains(generated, "type 内部 struct") {
		t.Fatalf("private type renamed unexpectedly:\n%s", generated)
	}
	overlay, err := p.Overlay(r)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", "-overlay", overlay, ".")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "阿伟 你好,阿伟 0\n嗨,阿伟\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

// A field literally named pub (common in Go for a public key) must not be
// mistaken for a public marker.
func TestFieldNamedPub(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import "fmt"
type 密钥 struct{ pub [4]byte; priv [4]byte }
func main(){k:=密钥{pub: [4]byte{1, 2, 3, 4}};fmt.Println(k.pub[0], k.pub[3])}
`})
	if err != nil {
		t.Fatal(err)
	}
	if out != "1 4\n" {
		t.Fatalf("got %q", out)
	}
}

func TestPublicPromotedField(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"lib/lib.goo": `package lib
pub type 基础 struct{ pub 名字 string }
pub type 工具 struct{ 基础; pub 型号 string }
`, "main.goo": `package main
import("fmt";"example.com/test/lib")
func main(){t:=lib.工具{基础: lib.基础{名字: "阿伟"}, 型号: "X"};fmt.Println(t.名字, t.型号)}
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
	for _, want := range []string{"t.Goo_名字", "t.Goo_型号", "Goo_工具{Goo_基础:"} {
		if !strings.Contains(generated, want) {
			t.Fatalf("missing %q:\n%s", want, generated)
		}
	}
	overlay, err := p.Overlay(r)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", "-overlay", overlay, ".")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "阿伟 X\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestNamedAndLambda(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import "fmt"
func draw(x int, y int, {width int=1,color string="black"}) {fmt.Printf("%d,%d %d %s\n",x,y,width,color)}
func Column(content func()) {content()}
func main(){draw(10,20,color:"red");f:=() {fmt.Println("lambda")};f();Column(){fmt.Println("block")}}
`})
	if err != nil || out != "10,20 1 red\nlambda\nblock\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}
func TestCatchYieldAndTry(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import("fmt";"errors")
func fetch(ok bool)(string,error){if !ok{return "",errors.New("failed")};return "live",nil}
func work(ok bool)(string,error){defer fmt.Print("defer ");v:=fetch(ok) catch(err){if err!=nil{yield "cache"};return "",err};return v,nil}
func propagate()(string,error){v:=fetch(false)?;return v,nil}
func main(){v,e:=work(false);fmt.Println(v,e);_,e=propagate();fmt.Println(e)}
`})
	if err != nil || out != "defer cache <nil>\nfailed\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

// err.Error() inside a catch block: the error interface method has no
// package, and lowering used to dereference it and panic.
func TestCatchErrErrorCall(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import("fmt";"errors")
func fetch()(string,error){return "",errors.New("failed")}
func work()(string,error){v:=fetch() catch(err){fmt.Println(err.Error());yield ""};return v,nil}
func main(){v,e:=work();fmt.Println(v,e)}
`})
	if err != nil || out != "failed\n <nil>\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}
func TestPublicAndDot(t *testing.T) {
	_, out, err := compile(t, map[string]string{"lib/lib.goo": `package other
pub func 问好({名字 string="goo"}) string{return "你好,"+名字}
func 私有(){}
`, "main.goo": `package main
import("fmt";. "example.com/test/lib")
func main(){fmt.Println(问好());fmt.Println(other.问好(名字:"世界"))}
`})
	if err != nil || out != "你好,goo\n你好,世界\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}
func TestJSON(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import "fmt"
func main(){data:={"name":"goo","tags":["go","ui"],"extra":null};fmt.Println(data["name"]);fmt.Println(data["tags"][0]);fmt.Println(data["extra"].IsNull(),data["missing"].Exists())}
`})
	if err != nil || out != "goo\ngo\ntrue false\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestRecoveryRetryAndMulti(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import("fmt";"errors")
func fetch(ok bool)(string,error){if !ok{return "",errors.New("failed")};return "backup",nil}
func multi()(int,string,error){return 7,"seven",nil}
func work()(string,error){v:=fetch(false) catch(err){backup:=fetch(true)?;yield backup};n,s:=multi()?;return fmt.Sprintf("%s %d %s",v,n,s),nil}
func main(){v,e:=work();fmt.Println(v,e)}
`})
	if err != nil || out != "backup 7 seven\n" && out != "backup 7 seven <nil>\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestGoSemantics(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import "fmt"
type Point struct {X,Y int}
pub func 问好()string{return "function"}
func local(){问好:="local";fmt.Println(问好)}
func main(){points:=[]Point{{1,2},{3,4}};fmt.Println(points[1].X);local();fmt.Println(问好());var Json=7;fmt.Println(Json)}
`})
	if err != nil || out != "3\nlocal\nfunction\n7\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}
