package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIProcess(t *testing.T) {
	if os.Getenv("GOO_CLI_TEST") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Exit(run(os.Args[i+1:]))
		}
	}
	os.Exit(2)
}
func cli(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, append([]string{"-test.run=^TestCLIProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "GOO_CLI_TEST=1")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}
func put(t *testing.T, dir, name, source string) {
	t.Helper()
	name = filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
}
func assertClean(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && (strings.HasSuffix(name, "_gen.go") || strings.HasSuffix(name, "_gen_test.go")) {
			t.Errorf("generated source in project: %s", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
func TestCLIRunBuildTestWithoutGeneratedFiles(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "go.mod", "module example.com/app\n\ngo 1.27\n")
	put(t, dir, "payload.txt", "payload")
	put(t, dir, "helper.go", "package main\nfunc Helper() string { return \"helper\" }\n")
	put(t, dir, "main.goo", `package main
import ("fmt";"os";_ "embed")
//go:embed payload.txt
var embedded string
func main(){data,err:=os.ReadFile("payload.txt");if err!=nil{panic(err)};fmt.Println(Helper(),embedded,string(data));if len(os.Args)>1{fmt.Println(os.Args[1])}}
`)
	put(t, dir, "main_test.goo", `package main
import "testing"
func TestChinese(t *testing.T){if Helper()!="helper"{t.Fatal("mixed package failed")}}
`)
	out, err := cli(t, dir, "run", ".", "literal.goo")
	if err != nil || out != "helper payload payload\nliteral.goo\n" {
		t.Fatalf("run: %v\n%s", err, out)
	}
	assertClean(t, dir)
	out, err = cli(t, dir, "test", ".")
	if err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("test: %v\n%s", err, out)
	}
	assertClean(t, dir)
	out, err = cli(t, dir, "build", "-o", "app.exe", ".")
	if err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(filepath.Join(dir, "app.exe"))
	cmd.Dir = dir
	data, err := cmd.CombinedOutput()
	if err != nil || string(data) != "helper payload payload\n" {
		t.Fatalf("built binary: %v\n%s", err, data)
	}
	assertClean(t, dir)
}

// Json use makes generated code import the virtual runtime package,
// which only exists in the overlay. goo test must still pass vet
// (which chdirs into the package directory) without leaving a real
// internal/gooruntime directory behind.
func TestCLITestWithJsonLeavesNoRuntimeDir(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "go.mod", "module example.com/jsondemo\n\ngo 1.27\n")
	put(t, dir, "main.goo", "package main\n\nfunc main() {\n\tdata := {\"name\": \"x\"}\n\tprintln(data[\"name\"].Exists())\n}\n")
	put(t, dir, "main_test.goo", "package main\n\nimport \"testing\"\n\nfunc TestJson(t *testing.T) {\n\tdata := {\"ok\": true}\n\tif !data[\"ok\"].Exists() {\n\t\tt.Fatal(\"missing\")\n\t}\n}\n")
	out, err := cli(t, dir, "test", ".")
	if err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("test: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "internal")); !os.IsNotExist(err) {
		t.Fatalf("internal directory left behind: %v", err)
	}
	assertClean(t, dir)
}
func TestCLIPureGo(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "go.mod", "module example.com/plain\n\ngo 1.27\n")
	put(t, dir, "main.go", "package main\nimport \"fmt\"\nfunc main(){fmt.Println(\"plain\")}\n")
	out, err := cli(t, dir, "run", ".")
	if err != nil || out != "plain\n" {
		t.Fatalf("pure Go: %v\n%s", err, out)
	}
	assertClean(t, dir)
}

func TestCLISingleGooFile(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "go.mod", "module example.com/single\n\ngo 1.27\n")
	put(t, dir, "main.goo", "package main\nimport \"fmt\"\nfunc main(){data:={\"name\":\"single\"};fmt.Println(data[\"name\"])}\n")
	out, err := cli(t, dir, "run", "main.goo")
	if err != nil || out != "single\n" {
		t.Fatalf("single file: %v\n%s", err, out)
	}
	assertClean(t, dir)
}
