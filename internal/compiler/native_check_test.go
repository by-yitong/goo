package compiler_test

import (
	"context"
	"fmt"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"goo/internal/compiler"
	jsonrt "goo/internal/jsonrt"
	"goo/internal/project"
)

// comparisonFiles is the shared fixture module for the two-path comparison.
// It must contain: a local package import, a standard library import,
// generics, a _test.goo file (internal and external), and a mixed .go file.
var comparisonFiles = map[string]string{
	"lib/lib.goo": `package lib
import ("fmt"; "strings")
pub type 栈[T any] struct { 元素 []T }
pub func (s 栈[T]) 长度() int { return len(s.元素) }
pub func 新建栈[T any]() 栈[T] { return 栈[T]{} }
pub func 取首[T any](xs []T) (T, bool) {
	if len(xs) == 0 {
		var 零 T
		return 零, false
	}
	return xs[0], true
}
pub func 问好({名字 string = "世界"}) string {
	return fmt.Sprintf("你好，%s", strings.ToUpper(名字))
}
func 内部() string { return "lib" }
pub func 帮手() string { return 辅助() }
pub func 取问候() string { return 问候语 }
`,
	"lib/helper.go": `package lib

// 辅助 is a plain Go file mixed into the .goo package.
func 辅助() string { return "helper" }
`,
	"lib/embed.goo": `package lib
import _ "embed"
//go:embed testdata/hello.txt
var 问候语 string
`,
	"lib/testdata/hello.txt": "hello\n",
	// Build-tagged files: both declare 辅助 again, so including one by
	// mistake is a loud redeclaration error in both paths.
	"lib/ignored.go":        "//go:build ignore\n\npackage lib\n\nfunc 辅助() string { return \"ignored\" }\n",
	"lib/unused_windows.go": "//go:build windows\n\npackage lib\n\nfunc 辅助() string { return \"windows\" }\n",
	"lib/internal_test.goo": `package lib
import "testing"
func Test取首(t *testing.T) {
	v, ok := 取首([]int{1, 2})
	if !ok || v != 1 {
		t.Fatalf("want 1, got %v", v)
	}
}
`,
	"lib/external_test.goo": `package lib_test
import ("example.com/nativecheck/lib"; "testing")
func Test问好(t *testing.T) {
	if lib.问好() == "" {
		t.Fatal("empty")
	}
}
`,
	"other/other.goo": `package other
pub func 打招呼() string { return "hi" }
`,
	"other/external_test.goo": `package other_test
import ("example.com/nativecheck/other"; "testing")
func Test打招呼(t *testing.T) {
	if other.打招呼() != "hi" {
		t.Fatal("bad")
	}
}
`,
	"main.goo": `package main
import ("example.com/nativecheck/lib"; "example.com/nativecheck/other"; "fmt")
func main() {
	s := lib.新建栈[int]()
	fmt.Println(s.长度())
	v, ok := lib.取首([]string{"a", "b"})
	fmt.Println(v, ok, lib.问好(名字: "阿伟"), lib.帮手(), lib.取问候(), other.打招呼())
	data := {"name": "goo", "n": 1}
	fmt.Println(data["name"])
}
`,
	"main_test.goo": `package main
import "testing"
func TestMain包(t *testing.T) {}
`,
}

func nativeFixture(t *testing.T, files map[string]string) (string, *project.Project) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/nativecheck\n\ngo 1.27\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for name, src := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	p, err := project.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return dir, p
}

func runBothPaths(t *testing.T, p *project.Project) (engA *compiler.Engine, resA *compiler.Result, engB *compiler.Engine, resB *compiler.Result) {
	t.Helper()
	overlay := map[string][]byte{
		filepath.Join(p.Root, "internal", "gooruntime", "goo_runtime_gen.go"): []byte(compiler.Header + jsonrt.Source),
	}
	ctx := context.Background()
	engA = compiler.New(p.RuntimePath, p.Inputs)
	var err error
	resA, err = engA.AnalyzeContext(ctx, p.Root, overlay)
	if err != nil {
		t.Fatalf("AnalyzeContext: %v", err)
	}
	engB = compiler.New(p.RuntimePath, p.Inputs)
	resB, err = engB.AnalyzeNative(ctx, p.Root, overlay)
	if err != nil {
		t.Fatalf("AnalyzeNative: %v", err)
	}
	return engA, resA, engB, resB
}

func objectString(obj types.Object) string {
	if obj == nil {
		return "<nil>"
	}
	return obj.String()
}

func typeString(typ types.Type) string {
	if typ == nil {
		return "<nil>"
	}
	return types.TypeString(typ, nil)
}

// dumpFileInfo renders one file's *types.Info as comparable lines
// (offsets are within the file, so they agree across runs).
// dumpFileInfo renders one file's type info as comparable lines. types.Info
// is package-wide (Defs/Uses/Types/Selections/Instances cover every file
// of the package), so only entries whose ident belongs to THIS file are
// dumped: an ident from another file would get a clamped offset from this
// file's token.File (0, or the file size) and poison the comparison.
func dumpFileInfo(f *compiler.File) []string {
	if f == nil {
		return []string{"<nil file>"}
	}
	if f.Info == nil {
		return []string{"<nil info>"}
	}
	base := f.Token.Base()
	end := base + f.Token.Size()
	inFile := func(p token.Pos) bool { return int(p) >= base && int(p) < end }
	var out []string
	for id, obj := range f.Info.Defs {
		if inFile(id.Pos()) {
			out = append(out, fmt.Sprintf("def %d %s %s", f.Token.Offset(id.Pos()), id.Name, objectString(obj)))
		}
	}
	for id, obj := range f.Info.Uses {
		if inFile(id.Pos()) {
			out = append(out, fmt.Sprintf("use %d %s %s", f.Token.Offset(id.Pos()), id.Name, objectString(obj)))
		}
	}
	for x, tv := range f.Info.Types {
		if inFile(x.Pos()) {
			out = append(out, fmt.Sprintf("type %d %T %s", f.Token.Offset(x.Pos()), x, typeString(tv.Type)))
		}
	}
	for sel, s := range f.Info.Selections {
		if inFile(sel.Pos()) {
			out = append(out, fmt.Sprintf("sel %d %s", f.Token.Offset(sel.Pos()), s.String()))
		}
	}
	for id, inst := range f.Info.Instances {
		if inFile(id.Pos()) {
			out = append(out, fmt.Sprintf("inst %d %s <%s>", f.Token.Offset(id.Pos()), typeString(inst.Type), inst.TypeArgs.String()))
		}
	}
	sort.Strings(out)
	return out
}

// dumpEngine renders the engine's summarized type maps as comparable lines.
func dumpEngine(e *compiler.Engine) map[string][]string {
	out := map[string][]string{}
	for k, v := range e.Types {
		out["types"] = append(out["types"], k+" = "+typeString(v))
	}
	for k, v := range e.Objects {
		out["objects"] = append(out["objects"], k+" = "+objectString(v))
	}
	for k, v := range e.Signatures {
		var params []string
		for _, p := range v.Params {
			params = append(params, p.Name+":"+typeString(p.Type))
		}
		results := "<nil>"
		if v.Results != nil {
			results = v.Results.String()
		}
		typeParams := "<nil>"
		if v.TypeParams != nil {
			typeParams = v.TypeParams.String()
		}
		out["signatures"] = append(out["signatures"], fmt.Sprintf("%s = (%s) %s variadic=%v typeparams=%s", k, strings.Join(params, ","), results, v.Variadic, typeParams))
	}
	for k, v := range e.Imported {
		// The synthetic test main's scope is empty (blank imports only);
		// the real test main declares tests/benchmarks/main. Nothing can
		// import a *.test package, so only its path and name are compared.
		if strings.HasSuffix(k, ".test") {
			out["imported"] = append(out["imported"], fmt.Sprintf("%s = %s %s <testmain-scope>", k, v.Path(), v.Name()))
			continue
		}
		out["imported"] = append(out["imported"], fmt.Sprintf("%s = %s %s %v", k, v.Path(), v.Name(), v.Scope().Names()))
	}
	for k, v := range e.Defaults {
		out["defaults"] = append(out["defaults"], k+" = "+v)
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

func normalizeErrors(errs []error, dir string) []string {
	var out []string
	for _, e := range errs {
		msg := strings.ReplaceAll(e.Error(), dir, "$DIR")
		// Drop the `go list -export` artifact: when packages.Load checks
		// an ill-typed package it ALSO reports the export-data compilation
		// errors as one aggregated ListError ("-: # pkg\n/tmp/gocommand-…:
		// …"), with random temp paths. It carries no information beyond
		// the individual TypeErrors (which both paths report at .goo
		// positions), and the native path has no reason to reproduce it.
		if strings.HasPrefix(msg, "-: # ") {
			continue
		}
		out = append(out, msg)
	}
	sort.Strings(out)
	return out
}

// diffStrings reports lines only in a or only in b (first 20 each).
func diffStrings(a, b []string) string {
	inB := map[string]int{}
	for _, s := range b {
		inB[s]++
	}
	inA := map[string]int{}
	for _, s := range a {
		inA[s]++
	}
	var onlyA, onlyB []string
	for _, s := range a {
		if inB[s] == 0 {
			onlyA = append(onlyA, s)
		} else {
			inB[s]--
		}
	}
	for _, s := range b {
		if inA[s] == 0 {
			onlyB = append(onlyB, s)
		} else {
			inA[s]--
		}
	}
	var sb strings.Builder
	if len(onlyA) > 0 {
		fmt.Fprintf(&sb, "only in first (%d):\n", len(onlyA))
		for i, s := range onlyA {
			if i >= 20 {
				break
			}
			sb.WriteString("  - " + s + "\n")
		}
	}
	if len(onlyB) > 0 {
		fmt.Fprintf(&sb, "only in second (%d):\n", len(onlyB))
		for i, s := range onlyB {
			if i >= 20 {
				break
			}
			sb.WriteString("  + " + s + "\n")
		}
	}
	return sb.String()
}

func compareStringSlices(t *testing.T, what string, a, b []string) {
	t.Helper()
	if len(a) != len(b) {
		t.Fatalf("%s: length %d vs %d\n%s", what, len(a), len(b), diffStrings(a, b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("%s differs:\n%s", what, diffStrings(a, b))
		}
	}
}

func compareFileInfo(t *testing.T, name string, fA, fB *compiler.File) {
	t.Helper()
	compareStringSlices(t, "Info for "+name, dumpFileInfo(fA), dumpFileInfo(fB))
}

func compareEngine(t *testing.T, engA, engB *compiler.Engine) {
	t.Helper()
	dA, dB := dumpEngine(engA), dumpEngine(engB)
	for _, key := range []string{"types", "objects", "signatures", "imported", "defaults"} {
		compareStringSlices(t, "Engine."+key, dA[key], dB[key])
	}
}

func TestNativeCheckComparison(t *testing.T) {
	dir, p := nativeFixture(t, comparisonFiles)
	engA, resA, engB, resB := runBothPaths(t, p)

	errA := normalizeErrors(resA.Errors, dir)
	errB := normalizeErrors(resB.Errors, dir)
	if len(errA) != 0 {
		t.Fatalf("packages.Load path errors:\n%s", strings.Join(errA, "\n"))
	}
	if len(errB) != 0 {
		t.Fatalf("native path errors:\n%s", strings.Join(errB, "\n"))
	}
	if engA.Round != engB.Round {
		t.Fatalf("rounds differ: packages.Load=%d native=%d", engA.Round, engB.Round)
	}
	if len(resA.Files) != len(resB.Files) {
		t.Fatalf("generated file count: %d vs %d", len(resA.Files), len(resB.Files))
	}
	for name, outA := range resA.Files {
		outB, ok := resB.Files[name]
		if !ok {
			t.Fatalf("native path missing generated file %s", name)
		}
		if outA.Generated != outB.Generated {
			t.Fatalf("generated source differs for %s:\n--- packages.Load ---\n%s\n--- native ---\n%s", name, outA.Generated, outB.Generated)
		}
	}
	for _, in := range p.Inputs {
		gen := compiler.GeneratedName(in.Name)
		outA, okA := resA.Files[gen]
		outB, okB := resB.Files[gen]
		if !okA || !okB || outA.File == nil || outB.File == nil {
			t.Fatalf("missing output file for %s", in.Name)
		}
		compareFileInfo(t, in.Name, outA.File, outB.File)
	}
	if len(engA.CheckedFiles) != len(engB.CheckedFiles) {
		t.Fatalf("CheckedFiles count: %d vs %d", len(engA.CheckedFiles), len(engB.CheckedFiles))
	}
	for name, fA := range engA.CheckedFiles {
		fB, ok := engB.CheckedFiles[name]
		if !ok {
			t.Fatalf("native path missing CheckedFile %s", name)
		}
		compareFileInfo(t, name, fA, fB)
	}
	compareEngine(t, engA, engB)
}

func TestNativeCheckTypeErrors(t *testing.T) {
	dir, p := nativeFixture(t, map[string]string{
		"main.goo": "package main\nimport \"fmt\"\nfunc main() {\n\tx := \"a\" + 1\n\tfmt.Println(x, 不存在)\n}\n",
	})
	_, resA, _, resB := runBothPaths(t, p)
	errA := normalizeErrors(resA.Errors, dir)
	errB := normalizeErrors(resB.Errors, dir)
	if len(errA) == 0 {
		t.Fatal("expected type errors from the packages.Load path, got none")
	}
	t.Logf("type errors (%d):\n%s", len(errA), strings.Join(errA, "\n"))
	compareStringSlices(t, "type errors", errA, errB)
}

// TestNativeCheckGooBuildTag checks whether a //go:build line in a .goo
// file excludes it from the package in both paths. The file redeclares a
// non-public function, so including it by mistake is a loud error.
func TestNativeCheckGooBuildTag(t *testing.T) {
	dir, p := nativeFixture(t, map[string]string{
		"lib/lib.goo":     "package lib\n\nfunc 内部() string { return \"lib\" }\n",
		"lib/ignored.goo": "//go:build ignore\n\npackage lib\n\nfunc 内部() string { return \"ignored\" }\n",
		"main.goo":        "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"hi\") }\n",
	})
	_, resA, _, resB := runBothPaths(t, p)
	errA := normalizeErrors(resA.Errors, dir)
	errB := normalizeErrors(resB.Errors, dir)
	t.Logf("packages.Load errors: %v", errA)
	t.Logf("native errors: %v", errB)
	compareStringSlices(t, "goo build-tag errors", errA, errB)
	for name, outA := range resA.Files {
		if outB, ok := resB.Files[name]; !ok || outA.Generated != outB.Generated {
			t.Fatalf("generated source differs for %s", name)
		}
	}
}

// TestNativeCheckBrokenDir checks a directory with two different package
// clauses: both paths must report the same `go list` error.
// TestNativeCheckTestOnlyDir checks a directory holding only an internal
// test file (no non-test files): packages.Load returns just the augmented
// variant and the test main for it.
func TestNativeCheckTestOnlyDir(t *testing.T) {
	dir, p := nativeFixture(t, map[string]string{
		"only/only_test.goo": `package only
import "testing"
func TestOnly(t *testing.T) {}
`,
		"main.goo": "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"hi\") }\n",
	})
	engA, resA, engB, resB := runBothPaths(t, p)
	errA := normalizeErrors(resA.Errors, dir)
	errB := normalizeErrors(resB.Errors, dir)
	t.Logf("packages.Load errors: %v", errA)
	t.Logf("native errors: %v", errB)
	compareStringSlices(t, "test-only-dir errors", errA, errB)
	for name, outA := range resA.Files {
		if outB, ok := resB.Files[name]; !ok || outA.Generated != outB.Generated {
			t.Fatalf("generated source differs for %s", name)
		}
	}
	for _, in := range p.Inputs {
		gen := compiler.GeneratedName(in.Name)
		compareFileInfo(t, in.Name, resA.Files[gen].File, resB.Files[gen].File)
	}
	compareEngine(t, engA, engB)
}

func TestNativeCheckBrokenDir(t *testing.T) {
	dir, p := nativeFixture(t, map[string]string{
		"lib/a.go": "package a\n\nfunc A() {}\n",
		"lib/b.go": "package b\n\nfunc B() {}\n",
		"main.goo": "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"hi\") }\n",
	})
	_, resA, _, resB := runBothPaths(t, p)
	errA := normalizeErrors(resA.Errors, dir)
	errB := normalizeErrors(resB.Errors, dir)
	t.Logf("packages.Load errors: %v", errA)
	t.Logf("native errors: %v", errB)
	if len(errA) == 0 {
		t.Fatal("expected a broken-package error from the packages.Load path, got none")
	}
	compareStringSlices(t, "broken-dir errors", errA, errB)
}
