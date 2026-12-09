package project

import (
	"encoding/json"
	"goo/internal/compiler"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUnsavedFileAndStaleManagedFiles(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/work\n\ngo 1.27\n"), 0644)
	stale := filepath.Join(dir, "old_goo_gen.go")
	user := filepath.Join(dir, "user_goo_gen.go")
	os.WriteFile(stale, []byte(compiler.Header+"package work\n"), 0644)
	os.WriteFile(user, []byte("package work\n"), 0644)
	name := filepath.Join(dir, "new.goo")
	p, e := Open(dir, map[string]string{name: "package work\nfunc 新函数(){}"})
	if e != nil || len(p.Inputs) != 1 {
		t.Fatal(p, e)
	}
	if e = p.prune(); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(stale); !os.IsNotExist(e) {
		t.Fatal("stale file retained", e)
	}
	if _, e = os.Stat(user); e != nil {
		t.Fatal("user file removed", e)
	}
}

func TestOverlayLeavesSourceTreeUnchanged(t *testing.T) {
	dir := t.TempDir()
	write := func(name, source string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/clean\n\ngo 1.27\n")
	write("main.goo", "package main\nfunc main(){ data:={\"name\":\"goo\"};_ = data[\"name\"] }\n")
	before, _ := os.ReadDir(dir)
	p, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Errors) > 0 {
		t.Fatal(result.Errors)
	}
	overlay, err := p.Overlay(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(overlay, dir+string(filepath.Separator)) {
		t.Fatal("cache is inside source project", overlay)
	}
	data, err := os.ReadFile(overlay)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct{ Replace map[string]string }
	if err = json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Replace) != 2 {
		t.Fatal(manifest.Replace)
	}
	for virtual, backing := range manifest.Replace {
		if _, err := os.Stat(virtual); !os.IsNotExist(err) {
			t.Fatalf("virtual path exists: %s %v", virtual, err)
		}
		if _, err := os.Stat(backing); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := os.ReadDir(dir)
	if len(before) != len(after) {
		t.Fatalf("source tree changed: before=%v after=%v", before, after)
	}
}
func TestGeneratedPathNeverHidesUserFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/protect\n\ngo 1.27\n"), 0644)
	os.WriteFile(filepath.Join(dir, "main.goo"), []byte("package main\nfunc main(){}\n"), 0644)
	user := filepath.Join(dir, "main_goo_gen.go")
	original := "package main\nconst UserData=1\n"
	os.WriteFile(user, []byte(original), 0644)
	p, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Compile(); err == nil {
		t.Fatal("user collision silently hidden")
	}
	data, err := os.ReadFile(user)
	if err != nil || string(data) != original {
		t.Fatal("user file changed", err)
	}
}
func TestWindowsDocumentPathCase(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path aliases")
	}
	dir := t.TempDir()
	name := filepath.Join(dir, "中文.goo")
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/case\n\ngo 1.27\n"), 0644)
	os.WriteFile(name, []byte("package demo\nfunc 旧(){}\n"), 0644)
	p, err := Open(dir, map[string]string{strings.ToLower(name): "package demo\nfunc 新(){}\n"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Inputs) != 1 || !strings.Contains(p.Inputs[0].Source, "新") {
		t.Fatalf("document alias ignored: %#v", p.Inputs)
	}
}
