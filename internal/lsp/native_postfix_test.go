package lsp

import (
	"go/ast"
	"go/token"
	"strings"
	"testing"

	"goo/internal/sourcemap"
)

func TestInferVarName(t *testing.T) {
	cases := []struct {
		expr ast.Expr
		want string
	}{
		{&ast.CallExpr{Fun: &ast.Ident{Name: "获取数据"}}, "数据"},
		{&ast.CallExpr{Fun: &ast.SelectorExpr{X: &ast.Ident{Name: "utils"}, Sel: &ast.Ident{Name: "获取数据"}}}, "数据"},
		{&ast.CallExpr{Fun: &ast.Ident{Name: "getData"}}, "data"},
		{&ast.CallExpr{Fun: &ast.Ident{Name: "GetData"}}, "data"},
		{&ast.CallExpr{Fun: &ast.Ident{Name: "创建订单"}}, "订单"},
		{&ast.CallExpr{Fun: &ast.Ident{Name: "数据"}}, "数据"},
		{&ast.CallExpr{Fun: &ast.Ident{Name: "获取"}}, "a"},
		{&ast.CallExpr{Fun: &ast.Ident{Name: "get"}}, "a"},
		{&ast.CallExpr{Fun: &ast.Ident{Name: "查找用户"}}, "用户"},
		{&ast.SelectorExpr{X: &ast.Ident{Name: "u"}, Sel: &ast.Ident{Name: "名字"}}, "名字"},
		{&ast.SelectorExpr{X: &ast.Ident{Name: "obj"}, Sel: &ast.Ident{Name: "Field"}}, "field"},
		{&ast.Ident{Name: "x"}, "a"},
		{&ast.BasicLit{Kind: token.INT, Value: "1"}, "a"},
	}
	for _, c := range cases {
		if got := inferVarName(c.expr); got != c.want {
			t.Errorf("inferVarName = %q, want %q", got, c.want)
		}
	}
}

func TestStripVarVerb(t *testing.T) {
	cases := map[string]string{
		"获取数据":           "数据",
		"查找用户":           "用户",
		"查询":             "",
		"getData":        "Data",
		"GetData":        "Data",
		"generateReport": "Report",
		"data":           "data",
		"get":            "",
	}
	for in, want := range cases {
		if got := stripVarVerb(in); got != want {
			t.Errorf("stripVarVerb(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNativeVarPostfix(t *testing.T) {
	dir, uris := writeNativeCompletionFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	mainURI := uris["main.goo"]
	utilsURI := uris["utils/utils.goo"]
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": utilsURI, "languageId": "goo", "version": 1, "text": nativeCompletionUtils}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": mainURI, "languageId": "goo", "version": 1, "text": nativeCompletionMain}})

	version := 2
	complete := func(id int, src, marker string) Message {
		t.Helper()
		c.send(0, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": mainURI, "version": version}, "contentChanges": []any{map[string]any{"text": src}}})
		version++
		return completionAt(t, c, id, mainURI, src, strings.Index(src, marker)+len(marker))
	}
	varItem := func(t *testing.T, m Message) map[string]any {
		t.Helper()
		if m["error"] != nil {
			t.Fatalf("var postfix completion: %#v", m)
		}
		item, ok := completionLabels(m)["var"]
		if !ok {
			t.Fatalf("var postfix completion lost var: %#v", m)
		}
		return item
	}
	checkSnippet := func(t *testing.T, src string, item map[string]any, wantNewText, wantCovered string) {
		t.Helper()
		if got := integer(item["insertTextFormat"]); got != 2 {
			t.Fatalf("var postfix insertTextFormat = %v, want 2", got)
		}
		edit := obj(obj(item)["textEdit"])
		if got := text(edit["newText"]); got != wantNewText {
			t.Fatalf("var postfix newText = %q, want %q", got, wantNewText)
		}
		r := decodeRange(edit["range"])
		if got := src[sourcemap.Offset(src, r.Start):sourcemap.Offset(src, r.End)]; got != wantCovered {
			t.Fatalf("var postfix range covers %q, want %q", got, wantCovered)
		}
	}

	// Call expression, statement position: name inferred from the call.
	src := strings.Replace(nativeCompletionMain, "\tutils.获取数据()\n", "\tutils.获取数据().var\n", 1)
	n := complete(20, src, "utils.获取数据().var")
	checkSnippet(t, src, varItem(t, n), "var ${1:数据} = utils.获取数据()", "utils.获取数据().var")

	// Partial query `.va` still offers the postfix.
	src = strings.Replace(nativeCompletionMain, "\tutils.获取数据()\n", "\tutils.获取数据().va\n", 1)
	n = complete(21, src, "utils.获取数据().va")
	checkSnippet(t, src, varItem(t, n), "var ${1:数据} = utils.获取数据()", "utils.获取数据().va")

	// Just `.` (empty query) also offers it.
	src = strings.Replace(nativeCompletionMain, "\tutils.获取数据()\n", "\tutils.获取数据().\n", 1)
	n = complete(22, src, "utils.获取数据().")
	checkSnippet(t, src, varItem(t, n), "var ${1:数据} = utils.获取数据()", "utils.获取数据().")

	// Plain identifier: no name to infer, falls back to `a`.
	src = "package main\n\nimport \"example.com/native/utils\"\n\nfunc main() {\n\tx := 1\n\tx.var\n}\n"
	n = complete(23, src, "x.var")
	checkSnippet(t, src, varItem(t, n), "var ${1:a} = x", "x.var")

	// Field access: name inferred from the field.
	src = "package main\n\nimport \"example.com/native/utils\"\n\ntype 用户 struct {\n\t名字 string\n}\n\nfunc main() {\n\tu := 用户{名字: \"a\"}\n\tu.名字.var\n}\n"
	n = complete(24, src, "u.名字.var")
	checkSnippet(t, src, varItem(t, n), "var ${1:名字} = u.名字", "u.名字.var")

	// English function name: verb stripped, first letter lowercased.
	src = "package main\n\nimport \"example.com/native/utils\"\n\nfunc getData() string { return \"ok\" }\n\nfunc main() {\n\tgetData().var\n}\n"
	n = complete(25, src, "getData().var")
	checkSnippet(t, src, varItem(t, n), "var ${1:data} = getData()", "getData().var")

	// Not a statement: call argument.
	src = "package main\n\nimport \"example.com/native/utils\"\n\nfunc main() {\n\tprintln(utils.获取数据().var)\n}\n"
	n = complete(26, src, "utils.获取数据().var")
	if _, ok := completionLabels(n)["var"]; ok {
		t.Fatalf("var postfix offered inside a call argument: %#v", n)
	}

	// Not a statement: assignment.
	src = "package main\n\nimport \"example.com/native/utils\"\n\nfunc main() {\n\ty := utils.获取数据().var\n}\n"
	n = complete(27, src, "utils.获取数据().var")
	if _, ok := completionLabels(n)["var"]; ok {
		t.Fatalf("var postfix offered in an assignment: %#v", n)
	}

	// Not a statement: return.
	src = "package main\n\nimport \"example.com/native/utils\"\n\nfunc 取数() string {\n\treturn utils.获取数据().var\n}\n\nfunc main() {\n\t_ = 取数()\n}\n"
	n = complete(28, src, "utils.获取数据().var")
	if _, ok := completionLabels(n)["var"]; ok {
		t.Fatalf("var postfix offered in a return: %#v", n)
	}

	// Multi-value call: one variable per value, error named err.
	src = "package main\n\nimport \"net/http\"\n\nfunc main() {\n\thttp.Get(\"\").var\n}\n"
	n = complete(29, src, "http.Get(\"\").var")
	checkSnippet(t, src, varItem(t, n), "var ${1:a}, ${2:err} = http.Get(\"\")", "http.Get(\"\").var")

	// .catch postfix: assignment plus catch block, caret in the body.
	src = "package main\n\nimport \"io\"\n\nfunc main(res interface{ Read([]byte) (int, error) }) {\n\tio.ReadAll(res).catch\n}\n"
	n = complete(30, src, "io.ReadAll(res).catch")
	catchItem, ok := completionLabels(n)["catch"]
	if !ok {
		t.Fatalf("catch postfix completion lost catch: %#v", n)
	}
	checkSnippet(t, src, catchItem, "${1:all} := io.ReadAll(res) catch (${2:err}) {\n\t$0\n}", "io.ReadAll(res).catch")

	// Partial query with the package not imported yet: still offered,
	// and accepting it adds the import.
	src = "package main\n\nimport \"net/http\"\n\nfunc 获取数据() (string, error) {\n\tres := http.Get(\"\") catch (err) {\n\t\tyield \"\", err\n\t}\n\tdefer res.Body.Close()\n\tio.ReadAll(res.Body).cat\n\treturn \"工具数据\", nil\n}\n"
	n = complete(31, src, "io.ReadAll(res.Body).cat")
	catchItem, ok = completionLabels(n)["catch"]
	if !ok {
		t.Fatalf("catch postfix lost catch for unimported io: %#v", n)
	}
	edits, _ := catchItem["additionalTextEdits"].([]any)
	if len(edits) != 1 || !strings.Contains(text(obj(edits[0])["newText"]), "\"io\"") {
		t.Fatalf("catch postfix additionalTextEdits = %#v, want io import", catchItem["additionalTextEdits"])
	}
	// filterText must cover the whole replaced expression or VS Code
	// filters the item out before showing it.
	if got := text(catchItem["filterText"]); got != "io.ReadAll(res.Body).catch" {
		t.Fatalf("catch postfix filterText = %q", got)
	}
}
