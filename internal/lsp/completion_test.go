package lsp

import (
	"goo/internal/project"
	"goo/internal/sourcemap"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testServer(t *testing.T, module string, files map[string]string) (*Server, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+module+"\n\ngo 1.27\n"), 0644)
	uris := map[string]string{}
	for rel, source := range files {
		name := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(name), 0755)
		os.WriteFile(name, []byte(source), 0644)
		uris[rel] = URI(name)
	}
	p, e := project.Open(dir, nil)
	if e != nil {
		t.Fatal(e)
	}
	r, e := p.Compile()
	if e != nil {
		t.Fatal(e)
	}
	s := New(io.Discard)
	for rel, source := range files {
		s.Documents[filepath.Join(dir, rel)] = source
	}
	for n, out := range r.Files {
		s.Outputs[URI(n)] = out
	}
	return s, uris
}

func findLabel(t *testing.T, ctx *completionContext, label string) map[string]any {
	t.Helper()
	if ctx == nil {
		t.Fatalf("no completion context for %q", label)
	}
	for _, item := range ctx.Items {
		if text(obj(item)["label"]) == label {
			return obj(item)
		}
	}
	t.Fatalf("missing completion %q: %#v", label, ctx.Items)
	return nil
}

func TestImportPathCompletions(t *testing.T) {
	s, uris := testServer(t, "example.com/imports", map[string]string{
		"utils/utils.goo": "package utils\npub func 获取数据() string {return \"ok\"}\n",
		"main.goo":        "package main\nimport \"uti\"\nfunc main(){}\n",
	})
	mainURI := uris["main.goo"]
	mainSource := "package main\nimport \"uti\"\nfunc main(){}\n"
	at := strings.Index(mainSource, "uti") + len("uti")
	ctx := s.sourceCompletions(mainURI, sourcemap.At(mainSource, at), "")
	item := findLabel(t, ctx, "example.com/imports/utils")
	if got := text(obj(obj(item)["textEdit"])["newText"]); got != "example.com/imports/utils" {
		t.Fatalf("import insertion: %q", got)
	}
	// An empty import string lists every module package.
	empty := "package main\nimport \"\"\nfunc main(){}\n"
	s.Documents[Path(mainURI)] = empty
	at = strings.Index(empty, "\"\"") + 1
	ctx = s.sourceCompletions(mainURI, sourcemap.At(empty, at), "")
	findLabel(t, ctx, "example.com/imports/utils")
	// A string that is not an import path gets no import completions.
	plain := "package main\nvar x = \"uti\"\n"
	s.Documents[Path(mainURI)] = plain
	at = strings.Index(plain, "uti") + len("uti")
	ctx = s.sourceCompletions(mainURI, sourcemap.At(plain, at), "")
	for _, item := range ctx.Items {
		if strings.Contains(text(obj(item)["label"]), "example.com/imports/utils") {
			t.Fatalf("import completion leaked into a plain string: %#v", ctx.Items)
		}
	}
	// An import block offers the same paths.
	block := "package main\nimport (\n\"uti\"\n)\nfunc main(){}\n"
	s.Documents[Path(mainURI)] = block
	at = strings.Index(block, "uti") + len("uti")
	ctx = s.sourceCompletions(mainURI, sourcemap.At(block, at), "")
	findLabel(t, ctx, "example.com/imports/utils")
}

func TestPublicTypeCompletions(t *testing.T) {
	lib := "package utils\npub type 工具 struct{ pub 名字 string }\npub var 计数 int = 1\npub const 限额 = 100\npub func 新建工具({名字 string}) 工具 { return 工具{名字: 名字} }\npub func (t 工具) 问好({称呼 string = \"你好\"}) string { return 称呼 + \",\" + t.名字 }\n"
	main := "package main\nimport \"example.com/pubtype/utils\"\nfunc main(){\n t := utils.新建工具(名字: \"阿伟\")\n t.问好(ch)\n}\n"
	s, uris := testServer(t, "example.com/pubtype", map[string]string{
		"utils/utils.goo": lib,
		"main.goo":        main,
	})
	// The exported type appears under its source name, not Goo_工具, and
	// the exported variable and constant complete the same way.
	at := strings.Index(main, "utils.") + len("utils.")
	ctx := s.sourceCompletions(uris["main.goo"], sourcemap.At(main, at), "")
	findLabel(t, ctx, "工具")
	findLabel(t, ctx, "计数")
	findLabel(t, ctx, "限额")
	// The exported type's field completes under its source name, not
	// Goo_名字.
	at = strings.Index(main, "t.问好") + len("t.")
	ctx = s.sourceCompletions(uris["main.goo"], sourcemap.At(main, at), "")
	findLabel(t, ctx, "名字")
	findLabel(t, ctx, "问好")
	// A method on the exported type offers its named arguments. The engine
	// table keys methods by the generated receiver name (Goo_工具), because
	// that is the name type information carries.
	at = strings.Index(main, "ch)") + len("ch")
	ctx = s.sourceCompletions(uris["main.goo"], sourcemap.At(main, at), "")
	item := findLabel(t, ctx, "称呼")
	if got := text(obj(obj(item)["textEdit"])["newText"]); got != "称呼: " {
		t.Fatalf("named argument insertion: %q", got)
	}
}

func TestMethodNamedArgumentCompletions(t *testing.T) {
	s, uris := testServer(t, "example.com/method", map[string]string{
		"main.goo": "package main\ntype Tool struct{}\nfunc (t Tool) 绘制线条({线条颜色 string = \"black\"}) {}\nfunc main(){\n var tool Tool\n tool.绘制线条(xty)\n}\n",
	})
	source := "package main\ntype Tool struct{}\nfunc (t Tool) 绘制线条({线条颜色 string = \"black\"}) {}\nfunc main(){\n var tool Tool\n tool.绘制线条(xty)\n}\n"
	at := strings.Index(source, "xty") + len("xty")
	ctx := s.sourceCompletions(uris["main.goo"], sourcemap.At(source, at), "")
	item := findLabel(t, ctx, "线条颜色")
	if got := text(obj(obj(item)["textEdit"])["newText"]); got != "线条颜色: " {
		t.Fatalf("named argument insertion: %q", got)
	}
}

func TestPackageMemberFallbackForWrongImport(t *testing.T) {
	s, uris := testServer(t, "example.com/fallback", map[string]string{
		"utils/utils.goo": "package utils\npub func 获取数据() string {return \"ok\"}\n",
		"main.goo":        "package main\nimport \"utils\"\nfunc main(){utils.",
	})
	source := "package main\nimport \"utils\"\nfunc main(){utils."
	at := len(source)
	ctx := s.sourceCompletions(uris["main.goo"], sourcemap.At(source, at), "")
	item := findLabel(t, ctx, "获取数据")
	edits, _ := obj(item)["additionalTextEdits"].([]any)
	if len(edits) == 0 {
		t.Fatal("missing import fix edit", item)
	}
	if got := text(obj(edits[0])["newText"]); got != "\"example.com/fallback/utils\"" {
		t.Fatalf("import fix edit: %q", got)
	}
}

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
