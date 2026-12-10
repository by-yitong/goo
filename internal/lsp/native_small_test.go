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

func openSmall(t *testing.T, c *nativeTestClient, main string) {
	t.Helper()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": smallSrc}})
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
	c := startNativeTestServer(t, dir)
	defer c.close()
	openSmall(t, c, main)
	n := c.request(t, 11, "textDocument/foldingRange", map[string]any{"textDocument": map[string]any{"uri": URI(main)}})
	if n["error"] != nil {
		t.Fatalf("native=%#v", n)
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
}

func TestNativeSmallDocumentHighlight(t *testing.T) {
	dir, main := writeSmallFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	openSmall(t, c, main)
	pos := posAt(smallSrc, "结果, strings", 0)
	params := map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "position": pos}
	n := c.request(t, 12, "textDocument/documentHighlight", params)
	if n["error"] != nil {
		t.Fatalf("native=%#v", n)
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
}

func TestNativeSmallSelectionRange(t *testing.T) {
	dir, main := writeSmallFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	openSmall(t, c, main)
	// Cursor on the literal 1 in 加法(1, 2).
	off := strings.Index(smallSrc, "加法(1, 2)") + len("加法(1, ")
	params := map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "positions": []any{sourcemap.At(smallSrc, off)}}
	n := c.request(t, 13, "textDocument/selectionRange", params)
	if n["error"] != nil {
		t.Fatalf("native=%#v", n)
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
}

const smallRound2Src = `package main

import (
	"fmt"
	"example.com/dual/lib"
)

type 盒子 struct {
	值 int
}

func 取首[T any](xs []T) T {
	return xs[0]
}

func identity[T any](v T) T {
	return v
}

func 配对[A any, B any](a A, b B) (A, B) {
	return a, b
}

func 取值(ok bool) (string, error) {
	if ok {
		return "好", nil
	}
	return "", fmt.Errorf("坏")
}

func 包装() (string, error) {
	v := 取值(true) catch(err) {
		if err != nil {
			return "备用", err
		}
		return "备用", nil
	}
	return v, nil
}

func main() {
	计数 := 0
	计数 += 5
	计数++
	fmt.Println(计数)
	盒 := 盒子{值: 1}
	盒.值 = 5
	盒.值 += 2
	盒.值++
	fmt.Println(盒.值)
	列表 := []int{1, 2}
	列表[0] += 3
	列表[0]++
	指针 := &计数
	*指针 += 4
	*指针++
	fmt.Println(*指针)
	已有 := 0
	for 已有 = range 列表 {
		fmt.Println(已有)
	}
	首 := 取首[int](列表)
	首2 := identity[string]("x")
	甲, 乙 := 配对[int, string](1, "x")
	首3 := lib.首个[int](列表)
	fmt.Println(首, 首2, 甲, 乙, 首3)
	w, _ := 包装()
	fmt.Println(w)
}
`

const smallRound2LibSrc = `package lib

pub func 首个[T any](xs []T) T {
	return xs[0]
}
`

func writeRound2Fixture(t *testing.T) (dir, main string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/dual\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lib", "lib.goo"), []byte(smallRound2LibSrc), 0644); err != nil {
		t.Fatal(err)
	}
	main = filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(smallRound2Src), 0644); err != nil {
		t.Fatal(err)
	}
	return dir, main
}

func openRound2(t *testing.T, c *nativeTestClient, dir, main string) {
	t.Helper()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(filepath.Join(dir, "lib", "lib.goo")), "languageId": "goo", "version": 1, "text": smallRound2LibSrc}})
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": smallRound2Src}})
}

// TestNativeSmallSignatureHelpGenerics covers explicit generic
// instantiation: F[T](...), F[A, B](...) and pkg.F[T](...). Before the
// round-2 fix the native handler declined these (callSource only
// understood a bare Ident/SelectorExpr) and declined.
func TestNativeSmallSignatureHelpGenerics(t *testing.T) {
	dir, main := writeRound2Fixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	openRound2(t, c, dir, main)

	sig := func(t *testing.T, id int, needle string, extra int) Message {
		t.Helper()
		n := c.request(t, id, "textDocument/signatureHelp", map[string]any{
			"textDocument": map[string]any{"uri": URI(main)},
			"position":     posAt(smallRound2Src, needle, extra),
		})
		if n["error"] != nil {
			t.Fatalf("native signatureHelp %q: %#v", needle, n)
		}
		return n
	}
	label := func(n Message) string {
		res := obj(n["result"])
		sigs, _ := res["signatures"].([]any)
		if len(sigs) != 1 {
			t.Fatalf("signatures = %#v, want 1", res["signatures"])
		}
		return text(obj(sigs[0])["label"])
	}
	active := func(n Message) int { return integer(obj(n["result"])["activeParameter"]) }

	// Explicit instantiation, local generic func: the instantiated
	// parameter type replaces T, and the native label keeps the name.
	n := sig(t, 21, "取首[int](列表)", len("取首[int]("))
	if got := label(n); got != "func 取首(xs []int) int" {
		t.Errorf("取首[int] label = %q, want %q", got, "func 取首(xs []int) int")
	}
	if active(n) != 0 {
		t.Errorf("取首[int] activeParameter = %d, want 0", active(n))
	}

	// Bare type parameter with a string-literal argument.
	n = sig(t, 23, "identity[string](\"x\")", len("identity[string]("))
	if got := label(n); got != "func identity(v string) string" {
		t.Errorf("identity[string] label = %q, want %q", got, "func identity(v string) string")
	}
	if active(n) != 0 {
		t.Errorf("identity[string] activeParameter = %d, want 0", active(n))
	}

	// Multiple type arguments (IndexListExpr): after the first argument
	// the cursor is on the second parameter.
	n = sig(t, 24, "配对[int, string](1, ", len("配对[int, string](1, "))
	if got := label(n); got != "func 配对(a int, b string) (int, string)" {
		t.Errorf("配对[int, string] label = %q, want %q", got, "func 配对(a int, b string) (int, string)")
	}
	if active(n) != 1 {
		t.Errorf("配对 activeParameter after first arg = %d, want 1", active(n))
	}

	// Generic function from another package, via selector.
	n = sig(t, 25, "lib.首个[int](列表)", len("lib.首个[int]("))
	if got := label(n); got != "func 首个(xs []int) int" {
		t.Errorf("lib.首个[int] label = %q, want %q", got, "func 首个(xs []int) int")
	}
	if active(n) != 0 {
		t.Errorf("lib.首个[int] activeParameter = %d, want 0", active(n))
	}
}

// TestNativeSmallSelectionRangeCatch covers a cursor inside a catch
// block. The catch body lives in Ext.Catch, outside the main tree,
// and lowering consumes the ParenExpr that owns the catch, so without
// the round-2 traversal the chain jumps from the inner if straight to
// the enclosing function body.
func TestNativeSmallSelectionRangeCatch(t *testing.T) {
	dir, main := writeRound2Fixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	openRound2(t, c, dir, main)
	off := strings.Index(smallRound2Src, `"备用"`)
	params := map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "positions": []any{sourcemap.At(smallRound2Src, off)}}
	n := c.request(t, 26, "textDocument/selectionRange", params)
	if n["error"] != nil {
		t.Fatalf("native=%#v", n)
	}
	chain := resultList(n)
	if len(chain) != 1 {
		t.Fatalf("native selectionRange returned %d top ranges, want 1", len(chain))
	}
	seen := []sourcemap.Range{}
	cur, _ := chain[0].(map[string]any)
	for cur != nil {
		seen = append(seen, decodeRange(cur["range"]))
		p, ok := cur["parent"]
		if !ok {
			break
		}
		cur, _ = p.(map[string]any)
		if len(seen) > 64 {
			t.Fatal("selectionRange parent chain too deep / cyclic")
		}
	}
	if len(seen) < 6 {
		t.Fatalf("selection chain in catch too short (%d): %v", len(seen), seen)
	}
	at := func(o int) sourcemap.Position { return sourcemap.At(smallRound2Src, o) }
	inner := sourcemap.Range{Start: at(off), End: at(off + len(`"备用"`))}
	if seen[0] != inner {
		t.Errorf("innermost range = %v, want the literal %v", seen[0], inner)
	}
	for i, r := range seen {
		if i > 0 {
			prev := seen[i-1]
			if r.Start.Line > prev.Start.Line || (r.Start.Line == prev.Start.Line && r.Start.Character > prev.Start.Character) ||
				r.End.Line < prev.End.Line || (r.End.Line == prev.End.Line && r.End.Character < prev.End.Character) {
				t.Errorf("chain[%d] %v does not contain inner range %v", i, r, prev)
			}
		}
	}
	// The catch body block { ... } and the catch ParenExpr
	// (from 取值(true) to the body's closing brace) must be in the chain.
	catchOpen := strings.Index(smallRound2Src, "catch(err) {") + len("catch(err) ")
	catchClose := strings.Index(smallRound2Src, "\t}\n\treturn v, nil") + 1 // offset of '}'
	bodyBlock := sourcemap.Range{Start: at(catchOpen), End: at(catchClose + 1)}
	parenStart := strings.Index(smallRound2Src, "v := 取值(true) catch(err)") + len("v := ")
	paren := sourcemap.Range{Start: at(parenStart), End: at(catchClose + 1)}
	contains := func(r sourcemap.Range) bool {
		for _, s := range seen {
			if s == r {
				return true
			}
		}
		return false
	}
	if !contains(bodyBlock) {
		t.Errorf("chain missing catch body block %v: %v", bodyBlock, seen)
	}
	if !contains(paren) {
		t.Errorf("chain missing catch ParenExpr %v: %v", paren, seen)
	}
	last := seen[len(seen)-1]
	lastLine := len(strings.Split(strings.TrimRight(smallRound2Src, "\n"), "\n")) - 1
	if last.Start.Line != 0 || last.End.Line != lastLine {
		t.Errorf("outermost range = %v, want the whole file (ends line %d)", last, lastLine)
	}

	// Cursor on the catch variable itself: innermost is the err ident.
	off = strings.Index(smallRound2Src, "catch(err)") + len("catch(")
	params = map[string]any{"textDocument": map[string]any{"uri": URI(main)}, "positions": []any{sourcemap.At(smallRound2Src, off)}}
	n = c.request(t, 27, "textDocument/selectionRange", params)
	if n["error"] != nil {
		t.Fatalf("native selectionRange catch(err): %#v", n)
	}
	chain = resultList(n)
	if len(chain) != 1 {
		t.Fatalf("native selectionRange returned %d top ranges, want 1", len(chain))
	}
	first := decodeRange(obj(chain[0])["range"])
	if first != (sourcemap.Range{Start: at(off), End: at(off + len("err"))}) {
		t.Errorf("innermost range on catch variable = %v, want the err ident", first)
	}
}

// TestNativeSmallDocumentHighlightWrites covers write positions beyond
// a bare identifier on the left of := or =: writes through a pointer,
// a range variable assigned with =, and a struct field (selector,
// composite-literal key). It also pins the reads that must stay Read:
// an index base and a selector base.
func TestNativeSmallDocumentHighlightWrites(t *testing.T) {
	dir, main := writeRound2Fixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	openRound2(t, c, dir, main)

	highlights := func(t *testing.T, id int, needle string, extra int) []any {
		t.Helper()
		n := c.request(t, id, "textDocument/documentHighlight", map[string]any{
			"textDocument": map[string]any{"uri": URI(main)},
			"position":     posAt(smallRound2Src, needle, extra),
		})
		if n["error"] != nil {
			t.Fatalf("native documentHighlight %q: %#v", needle, n)
		}
		return resultList(n)
	}
	kindsByLine := func(list []any) map[int]map[int]bool {
		out := map[int]map[int]bool{}
		for _, v := range list {
			o := obj(v)
			line := decodeRange(o["range"]).Start.Line
			if out[line] == nil {
				out[line] = map[int]bool{}
			}
			out[line][integer(o["kind"])] = true
		}
		return out
	}
	// wantKind asserts that some highlight on the needle's line has kind;
	// wantOnlyKind asserts that every highlight on that line has kind.
	wantKind := func(t *testing.T, kinds map[int]map[int]bool, needle string, kind int) {
		t.Helper()
		line := lineOf(smallRound2Src, needle)
		if !kinds[line][kind] {
			t.Errorf("line %q (line %d): kinds = %v, want kind %d", needle, line+1, kinds[line], kind)
		}
	}
	wantOnlyKind := func(t *testing.T, kinds map[int]map[int]bool, needle string, kind int) {
		t.Helper()
		line := lineOf(smallRound2Src, needle)
		if len(kinds[line]) != 1 || !kinds[line][kind] {
			t.Errorf("line %q (line %d): kinds = %v, want only kind %d", needle, line+1, kinds[line], kind)
		}
	}

	// *指针 += 4 and *指针++ write through the pointer.
	list := highlights(t, 31, "*指针 += 4", len("*"))
	kinds := kindsByLine(list)
	wantKind(t, kinds, "指针 := &计数", 3)
	wantOnlyKind(t, kinds, "*指针 += 4", 3)
	wantOnlyKind(t, kinds, "*指针++", 3)
	wantOnlyKind(t, kinds, "fmt.Println(*指针)", 2)

	// for 已有 = range ... assigns to 已有 on every iteration.
	list = highlights(t, 32, "for 已有 = range", len("for "))
	kinds = kindsByLine(list)
	wantKind(t, kinds, "已有 := 0", 3)
	wantOnlyKind(t, kinds, "for 已有 = range 列表 {", 3)
	wantOnlyKind(t, kinds, "fmt.Println(已有)", 2)

	// Struct field 值: selector assignment, compound assignment,
	// ++, and the composite-literal key are all writes; a plain use
	// is a read. (The field declaration itself is reported as
	// Write(3), the native declaration convention, so the decl line is
	// not kind-checked here.)
	list = highlights(t, 33, "值 += 2", 0)
	kinds = kindsByLine(list)
	if len(list) != 6 {
		t.Fatalf("field highlight count = %d, want 6: %#v", len(list), list)
	}
	wantOnlyKind(t, kinds, "盒 := 盒子{值: 1}", 3)
	wantOnlyKind(t, kinds, "盒.值 = 5", 3)
	wantOnlyKind(t, kinds, "盒.值 += 2", 3)
	wantOnlyKind(t, kinds, "盒.值++", 3)
	wantOnlyKind(t, kinds, "fmt.Println(盒.值)", 2)

	// Reads that must stay Read: the index base in 列表[0] += 3 and
	// the selector base in 盒.值 += 2.
	list = highlights(t, 34, "列表[0] += 3", 0)
	kinds = kindsByLine(list)
	wantKind(t, kinds, "列表 := []int{1, 2}", 3)
	wantOnlyKind(t, kinds, "列表[0] += 3", 2)
	wantOnlyKind(t, kinds, "列表[0]++", 2)
	list = highlights(t, 35, "盒.值 += 2", 0)
	kinds = kindsByLine(list)
	wantKind(t, kinds, "盒 := 盒子{值: 1}", 3)
	wantOnlyKind(t, kinds, "盒.值 += 2", 2)
	wantOnlyKind(t, kinds, "盒.值++", 2)

	// Compound assignment / ++ on a bare identifier (regression: the
	// old code already covered these).
	list = highlights(t, 36, "计数 += 5", 0)
	kinds = kindsByLine(list)
	wantOnlyKind(t, kinds, "计数 += 5", 3)
	wantOnlyKind(t, kinds, "计数++", 3)
	wantOnlyKind(t, kinds, "fmt.Println(计数)", 2)
}

func TestNativeSmallSignatureHelp(t *testing.T) {
	dir, main := writeSmallFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	openSmall(t, c, main)

	sig := func(t *testing.T, id int, needle string, extra int) Message {
		t.Helper()
		n := c.request(t, id, "textDocument/signatureHelp", map[string]any{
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

}

func TestNativeSmallSignatureHelpDecline(t *testing.T) {
	// Regression: a signatureHelp request with no call at the cursor
	// (here, inside the declaration `func aaaa()`) used to come back
	// as -32601 "method not found", because the declining handler was
	// not in unhandledReply's null-result list. It must answer with a
	// null result and no error.
	src := "package main\n\nfunc aaaa() {}\n\nfunc main() { aaaa() }\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/dual\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(dir, "main.goo")
	if err := os.WriteFile(main, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	c := startNativeTestServer(t, dir)
	defer c.close()
	c.send(0, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": URI(main), "languageId": "goo", "version": 1, "text": src}})
	n := c.request(t, 21, "textDocument/signatureHelp", map[string]any{
		"textDocument": map[string]any{"uri": URI(main)},
		"position":     posAt(src, "func aaaa(", len("func aaaa(")),
	})
	if n["error"] != nil {
		t.Fatalf("signatureHelp in declaration: %#v", n)
	}
	if n["result"] != nil {
		t.Fatalf("signatureHelp in declaration: result = %#v, want null", n["result"])
	}
}

func TestNativeSmallSignatureHelpStdlib(t *testing.T) {
	// A standard library call (fmt.Println) is not a goo function, so
	// callSource cannot resolve it; the types.Info fallback must still
	// answer with the fmt signature instead of declining (-32601).
	dir, main := writeSmallFixture(t)
	c := startNativeTestServer(t, dir)
	defer c.close()
	openSmall(t, c, main)
	n := c.request(t, 22, "textDocument/signatureHelp", map[string]any{
		"textDocument": map[string]any{"uri": URI(main)},
		"position":     posAt(smallSrc, "fmt.Println(", len("fmt.Println(")),
	})
	if n["error"] != nil {
		t.Fatalf("native signatureHelp fmt.Println: %#v", n)
	}
	res := obj(n["result"])
	sigs, _ := res["signatures"].([]any)
	if len(sigs) != 1 {
		t.Fatalf("signatures = %#v, want 1", res["signatures"])
	}
	if label := text(obj(sigs[0])["label"]); label != "func fmt.Println(a ...any) (n int, err error)" {
		t.Errorf("stdlib signature label = %q", label)
	}
	if integer(res["activeParameter"]) != 0 {
		t.Errorf("activeParameter = %d, want 0", integer(res["activeParameter"]))
	}
}
