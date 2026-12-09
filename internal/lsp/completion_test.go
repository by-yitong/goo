package lsp

import (
	"goo/internal/project"
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedPinyinCompletion(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/pinyin\n\ngo 1.27\n"), 0644)
	os.Mkdir(filepath.Join(dir, "lib"), 0755)
	os.WriteFile(filepath.Join(dir, "lib/lib.goo"), []byte("package lib\npub func 公开函数() {}\nfunc 私有函数() {}\ntype Tool struct{}\npub func (t Tool) 绘制线条(){}\nfunc (t Tool) 隐藏方法(){}\n"), 0644)
	source := "package main\nimport \"example.com/pinyin/lib\"\nfunc 绘制线条({线条颜色 string=\"black\"}){}\nfunc main(){\n 局部函数:=(){}; _=局部函数\n var tool lib.Tool\n _=hzxt\n _=lib.gkhs\n _=lib.syhs\n _=tool.hzxt\n _=tool.ycff\n _=jbhS\n 绘制线条(xty)\n}\n"
	name := filepath.Join(dir, "main.goo")
	os.WriteFile(name, []byte(source), 0644)
	p, e := project.Open(dir, nil)
	if e != nil {
		t.Fatal(e)
	}
	r, e := p.Compile()
	if e != nil {
		t.Fatal(e)
	}
	s := New(os.Stderr)
	s.Documents[name] = source
	for n, out := range r.Files {
		s.Outputs[URI(n)] = out
	}
	for _, tc := range []struct {
		query, label string
		want         bool
	}{{"hzxt", "绘制线条", true}, {"lib.gkhs", "公开函数", true}, {"lib.syhs", "私有函数", false}, {"tool.hzxt", "绘制线条", true}, {"tool.ycff", "隐藏方法", false}, {"jbhS", "局部函数", true}, {"xty", "线条颜色", true}} {
		at := strings.Index(source, tc.query) + len(tc.query)
		ctx := s.completions(URI(name), sourcemap.At(source, at))
		found := false
		for _, item := range ctx.Items {
			if text(obj(item)["label"]) == tc.label {
				found = true
			}
		}
		if found != tc.want {
			t.Errorf("%s -> %s want %t; items=%#v", tc.query, tc.label, tc.want, ctx.Items)
		}
	}
}

func TestIncompleteSourceCompletion(t *testing.T) {
	for _, source := range []string{"package main\nfunc 绘制线条(){}\nfunc main(){ hzxt", "package main\nfunc 绘制线条(){}\nfunc main(){\n hzxt\n}"} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/partial\n\ngo 1.27\n"), 0644)
		name := filepath.Join(dir, "main.goo")
		os.WriteFile(name, []byte(source), 0644)
		p, e := project.Open(dir, nil)
		if e != nil {
			t.Fatal(e)
		}
		r, e := p.Compile()
		if e != nil {
			t.Fatal(e)
		}
		s := New(os.Stderr)
		s.Documents[name] = source
		for n, out := range r.Files {
			s.Outputs[URI(n)] = out
		}
		ctx := s.completions(URI(name), sourcemap.At(source, strings.Index(source, "hzxt")+4))
		if ctx == nil || len(ctx.Items) == 0 {
			t.Fatalf("partial source has no completion: %#v; errors %v", ctx, r.Errors)
		}
	}
}
