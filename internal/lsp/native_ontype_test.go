package lsp

import (
	"strings"
	"testing"
)

// Typing a comma after a single return type wraps it in parentheses;
// commas anywhere else do nothing.
func TestWrapReturnTypeEdits(t *testing.T) {
	apply := func(src string) string {
		offset := strings.Index(src, ",") + 1
		edits := wrapReturnTypeEdits(src, offset)
		if edits == nil {
			return src
		}
		return applyTextEdits(t, src, edits)
	}
	cases := []struct{ src, want string }{
		{
			"package main\n\npub func 获取数据() string, {\n\treturn \"\"\n}\n",
			"package main\n\npub func 获取数据() (string,) {\n\treturn \"\"\n}\n",
		},
		{
			"package main\n\nfunc f() string, error {\n\treturn \"\", nil\n}\n",
			"package main\n\nfunc f() (string, error) {\n\treturn \"\", nil\n}\n",
		},
		{
			"package main\n\nfunc (c Circle) Area() float64, {\n\treturn 0\n}\n",
			"package main\n\nfunc (c Circle) Area() (float64,) {\n\treturn 0\n}\n",
		},
		{
			"package main\n\nfunc 绘制({width int = 1}) string, {\n\treturn \"\"\n}\n",
			"package main\n\nfunc 绘制({width int = 1}) (string,) {\n\treturn \"\"\n}\n",
		},
		// Already parenthesized, parameter list, call arguments and
		// composite literals are left alone.
		{
			"package main\n\nfunc f() (string, error) {\n\treturn \"\", nil\n}\n",
			"package main\n\nfunc f() (string, error) {\n\treturn \"\", nil\n}\n",
		},
		{
			"package main\n\nfunc f(a int, b int) string {\n\treturn \"\"\n}\n",
			"package main\n\nfunc f(a int, b int) string {\n\treturn \"\"\n}\n",
		},
		{
			"package main\n\nfunc main() {\n\tprintln(1, 2)\n}\n",
			"package main\n\nfunc main() {\n\tprintln(1, 2)\n}\n",
		},
		{
			"package main\n\nfunc main() {\n\tx := []int{1, 2}\n\t_ = x\n}\n",
			"package main\n\nfunc main() {\n\tx := []int{1, 2}\n\t_ = x\n}\n",
		},
	}
	for _, tc := range cases {
		if got := apply(tc.src); got != tc.want {
			t.Fatalf("wrapReturnTypeEdits:\ngot:\n%s\nwant:\n%s", got, tc.want)
		}
	}
}
