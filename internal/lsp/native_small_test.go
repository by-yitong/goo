package lsp

import (
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const smallSrc = `package main

import (
	"fmt"
	"strings"
)

func 加法(a int, b int) int {
	return a + b
}

func 绘制(x int, y int, {宽 int = 1, 颜色 string = "黑"}) string {
	return 颜色
}

func main() {
	结果 := 加法(1, 2)
	fmt.Println(结果, strings.TrimSpace(" x "))
	绘制(10, 20, 颜色: "红")
}
`

func writeSmallFixture(t *testing.T) (dir, main string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/dual\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	main = filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(smallSrc), 0644); err != nil {
		t.Fatal(err)
	}
	return dir, main
}

func openSmall(t *testing.T, d *dual, main string) {
	t.Helper()
	d.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": smallSrc}})
}

func posAt(src, needle string, extra int) sourcemap.Position {
	return sourcemap.At(src, strings.Index(src, needle)+extra)
}

// lineOf returns the 0-based line containing the first occurrence of needle.
func lineOf(src, needle string) int {
	return strings.Count(src[:strings.Index(src, needle)], "\n")
}

func resultList(m Message) []any {
	list, _ := m["result"].([]any)
	return list
}

func TestNativeSmallFoldingRange(t *testing.T) {
	dir, main := writeSmallFixture(t)
	d := startDual(t, dir)
	openSmall(t, d, main)
	g, n := d.request(t, 11, "textDocument/foldingRange", map[string]any{"textDocument": map[string]any{"uri": URI(main)}})
	if g["error"] != nil || n["error"] != nil {
		t.Fatalf("gopls=%#v native=%#v", g, n)
	}
	folds := map[[2]int]string{}
	for _, v := range resultList(n) {
		f := obj(v)
		folds[[2]int{integer(f["startLine"]), integer(f["endLine"])}] = text(f["kind"])
	}
	want := map[[2]int]string{
		{lineOf(smallSrc, "import ("), lineOf(smallSrc, "\t\"strings\"") + 1}: "imports",
		{lineOf(smallSrc, "func 加法"), lineOf(smallSrc, "func 加法") + 2}:        "",
		{lineOf(smallSrc, "func 绘制"), lineOf(smallSrc, "func 绘制") + 2}:        "",
		{lineOf(smallSrc, "func main"), lineOf(smallSrc, "func main") + 4}:    "",
	}
	for k, kind := range want {
		got, ok := folds[k]
		if !ok {
			t.Errorf("native folding missing range %v (have %v)", k, folds)
			continue
		}
		if kind != "" && got != kind {
			t.Errorf("fold %v kind = %q, want %q", k, got, kind)
		}
	}
	// Dual sanity: gopls also folds something for the same document.
	if len(resultList(g)) == 0 {
		t.Errorf("gopls returned no folding ranges")
	}
}

func TestNativeSmallDocumentHighlight(t *testing.T) {
	dir, main := writeSmallFixture(t)
	d := startDual(t, dir)
	openSmall(t, d, main)
	pos := posAt(smallSrc, "结果, strings", 0)
	params := map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos}
	g, n := d.request(t, 12, "textDocument/documentHighlight", params)
	if g["error"] != nil || n["error"] != nil {
		t.Fatalf("gopls=%#v native=%#v", g, n)
	}
	highlights := resultList(n)
	if len(highlights) != 2 {
		t.Fatalf("native highlight count = %d, want 2: %#v", len(highlights), n["result"])
	}
	// Declaration first (kind Write=3), then the use (kind Read=2).
	decl := obj(highlights[0])
	use := obj(highlights[1])
	if decodeRange(decl["range"]).Start.Line != lineOf(smallSrc, "结果 :=") {
		t.Errorf("declaration highlight on wrong line: %#v", decl["range"])
	}
	if integer(decl["kind"]) != 3 {
		t.Errorf("declaration kind = %d, want 3 (Write)", integer(decl["kind"]))
	}
	if decodeRange(use["range"]).Start.Line != lineOf(smallSrc, "结果, strings") {
		t.Errorf("use highlight on wrong line: %#v", use["range"])
	}
	if integer(use["kind"]) != 2 {
		t.Errorf("use kind = %d, want 2 (Read)", integer(use["kind"]))
	}
	// Dual: gopls finds the same two occurrences.
	if len(resultList(g)) != 2 {
		t.Errorf("gopls highlight count = %d, want 2: %#v", len(resultList(g)), g["result"])
	}
}

func TestNativeSmallSelectionRange(t *testing.T) {
	dir, main := writeSmallFixture(t)
	d := startDual(t, dir)
	openSmall(t, d, main)
	// Cursor on the literal 1 in 加法(1, 2).
	off := strings.Index(smallSrc, "加法(1, 2)") + len("加法(1, ")
	params := map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "positions": []any{sourcemap.At(smallSrc, off)}}
	g, n := d.request(t, 13, "textDocument/selectionRange", params)
	if g["error"] != nil || n["error"] != nil {
		t.Fatalf("gopls=%#v native=%#v", g, n)
	}
	chain := resultList(n)
	if len(chain) != 1 {
		t.Fatalf("native selectionRange returned %d top ranges, want 1", len(chain))
	}
	// Walk the parent chain: innermost first, each range containing the
	// cursor and the previous (inner) range.
	seen := []sourcemap.Range{}
	cur, _ := chain[0].(map[string]any)
	for cur != nil {
		r := decodeRange(cur["range"])
		seen = append(seen, r)
		p, ok := cur["parent"]
		if !ok {
			break
		}
		cur, _ = p.(map[string]any)
		if len(seen) > 64 {
			t.Fatal("selectionRange parent chain too deep / cyclic")
		}
	}
	if len(seen) < 4 {
		t.Fatalf("selection chain too short (%d): %v", len(seen), seen)
	}
	inner := sourcemap.Range{Start: sourcemap.At(smallSrc, off), End: sourcemap.At(smallSrc, off+1)}
	if seen[0] != inner {
		t.Errorf("innermost range = %v, want the literal 1 %v", seen[0], inner)
	}
	for i, r := range seen {
		if r.Start.Line > inner.Start.Line || (r.Start.Line == inner.Start.Line && r.Start.Character > inner.Start.Character) ||
			r.End.Line < inner.End.Line || (r.End.Line == inner.End.Line && r.End.Character < inner.End.Character) {
			t.Errorf("chain[%d] %v does not contain cursor %v", i, r, inner)
		}
		if i > 0 {
			prev := seen[i-1]
			if r.Start.Line > prev.Start.Line || (r.Start.Line == prev.Start.Line && r.Start.Character > prev.Start.Character) ||
				r.End.Line < prev.End.Line || (r.End.Line == prev.End.Line && r.End.Character < prev.End.Character) {
				t.Errorf("chain[%d] %v does not contain inner range %v", i, r, prev)
			}
		}
	}
	last := seen[len(seen)-1]
	lastLine := len(strings.Split(strings.TrimRight(smallSrc, "\n"), "\n")) - 1
	if last.Start.Line != 0 || last.End.Line != lastLine {
		t.Errorf("outermost range = %v, want the whole file (ends line %d)", last, lastLine)
	}
	// Dual sanity: gopls also returns a chain containing the cursor.
	gchain := resultList(g)
	if len(gchain) == 0 {
		t.Errorf("gopls returned no selection ranges")
	}
}

func TestNativeSmallSignatureHelp(t *testing.T) {
	dir, main := writeSmallFixture(t)
	d := startDual(t, dir)
	openSmall(t, d, main)

	sig := func(t *testing.T, id int, needle string, extra int) Message {
		t.Helper()
		_, n := d.request(t, id, "textDocument/signatureHelp", map[string]any{
			"textDocument": map[string]any{"uri": URI(main)},
			"position":     posAt(smallSrc, needle, extra),
		})
		if n["error"] != nil {
			t.Fatalf("native signatureHelp %q: %#v", needle, n)
		}
		return n
	}

	// Second positional argument of 绘制 -> activeParameter 1.
	n := sig(t, 14, "绘制(10, ", len("绘制(10, "))
	res := obj(n["result"])
	sigs, _ := res["signatures"].([]any)
	if len(sigs) != 1 {
		t.Fatalf("signatures = %#v, want 1", res["signatures"])
	}
	label := text(obj(sigs[0])["label"])
	if !strings.Contains(label, "func 绘制(x int, y int") || !strings.Contains(label, "{宽 int = 1, 颜色 string") {
		t.Errorf("signature label missing named group: %q", label)
	}
	if integer(res["activeParameter"]) != 1 {
		t.Errorf("activeParameter after first arg = %d, want 1", integer(res["activeParameter"]))
	}

	// Inside the named argument 颜色: "红" -> declared index of 颜色 (3),
	// so activeParameter moves as the cursor moves.
	n = sig(t, 15, "颜色: \"红\"", len("颜色: "))
	res = obj(n["result"])
	if integer(res["activeParameter"]) != 3 {
		t.Errorf("activeParameter in named arg = %d, want 3", integer(res["activeParameter"]))
	}
	sigs, _ = res["signatures"].([]any)
	if len(sigs) == 1 && !strings.Contains(text(obj(sigs[0])["label"]), "颜色 string") {
		t.Errorf("named-arg signature label lost the named group: %q", text(obj(sigs[0])["label"]))
	}

	// Plain function: after the comma in 加法(1, 2) -> activeParameter 1.
	n = sig(t, 16, "加法(1, ", len("加法(1, "))
	res = obj(n["result"])
	if integer(res["activeParameter"]) != 1 {
		t.Errorf("加法 activeParameter = %d, want 1", integer(res["activeParameter"]))
	}
	sigs, _ = res["signatures"].([]any)
	if len(sigs) != 1 || !strings.Contains(text(obj(sigs[0])["label"]), "func 加法(a int, b int) int") {
		t.Errorf("加法 signature = %#v", res["signatures"])
	}

	// Dual: gopls agrees on the plain-function case.
	g, _ := d.request(t, 17, "textDocument/signatureHelp", map[string]any{
		"textDocument": map[string]any{"uri": URI(main)},
		"position":     posAt(smallSrc, "加法(1, ", len("加法(1, ")),
	})
	if g["error"] != nil {
		t.Fatalf("gopls signatureHelp: %#v", g)
	}
	if integer(obj(g["result"])["activeParameter"]) != 1 {
		t.Errorf("gopls 加法 activeParameter = %d, want 1", integer(obj(g["result"])["activeParameter"]))
	}
}
