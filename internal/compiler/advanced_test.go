package compiler_test

import "testing"

func TestDefaultsDeclarationScopeAndGenericOrder(t *testing.T) {
	_, out, err := compile(t, map[string]string{"lib/lib.goo": `package lib
const hidden=7
pub func 取值({数量 int=hidden, 比例 float64=1.0/3}) (int,float64){return 数量,比例}
`, "main.goo": `package main
import("fmt";"example.com/test/lib")
const hidden=99
var order string
func side(s string)int{order+=s;return 1}
func combine[T ~int](v T,{a T=1,b T=2})T{return v+a+b}
func main(){fmt.Println(lib.取值());fmt.Println(combine[int](side("v"),b:side("b"),a:side("a")),order);order="";fmt.Println(combine(side("v"),b:side("b"),a:side("a")),order)}
`})
	if err != nil || out != "7 0.3333333333333333\n3 vba\n3 vba\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}
func TestPublicMethods(t *testing.T) {
	_, out, err := compile(t, map[string]string{"lib/lib.goo": `package lib
type Tool struct{}
pub func(t Tool) 绘制线条({颜色 string="red"})string{return 颜色}
`, "main.goo": `package main
import("fmt";"example.com/test/lib")
func main(){t:=lib.Tool{};fmt.Println(t.绘制线条());f:=t.绘制线条;fmt.Println(f("blue"))}
`})
	if err != nil || out != "red\nblue\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestTryEvaluationOrderAndShortCircuit(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import "fmt"
var order string
func side(s string)int{order+=s;return 1}
func fetch(s string)(int,error){order+=s;return 2,nil}
func callee()func(int,int)int{order+="c";return func(a,b int)int{return a+b}}
func work()(int,error){v:=callee()(side("a"),fetch("b")?);n:=side("x")+fetch("y")?;return v+n,nil}
func main(){v,e:=work();fmt.Println(v,e,order)}
`})
	if err != nil || out != "6 <nil> cabxy\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestTryAssignmentLHSAndIfScope(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import "fmt"
var order string
func index()int{order+="i";return 0}
func fetch()(int,error){order+="f";return 2,nil}
func work()error{a:=[]int{0};a[index()]=fetch()?;if n:=3;n>fetch()?{fmt.Print(n," ")};n:=5;fmt.Println(a,n,order);return nil}
func main(){fmt.Println(work())}
`})
	if err != nil || out != "3 [2] 5 iff\n<nil>\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestTryContainersAndAliases(t *testing.T) {
	_, out, err := compile(t, map[string]string{"main.goo": `package main
import "fmt"
type Err=error
var order string
func data()[]int{order+="d";return []int{1,2,3}}
func num()(int,error){order+="n";return 1,nil}
func side()int{order+="s";return 2}
func work()Err{v:=data()[num()?];w:=data()[num()?:side()];a:=[]int{side(),num()?};fmt.Println(v,w,a,order);return nil}
func main(){fmt.Println(work())}
`})
	if err != nil || out != "2 [2] [2 1] dndnssn\n<nil>\n" {
		t.Fatalf("%v\n%s", err, out)
	}
}
