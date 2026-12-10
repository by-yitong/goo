package compiler_test

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"goo/internal/compiler"
	jsonrt "goo/internal/jsonrt"
	"goo/internal/project"
)

// Round 2: Route A alignment contrast tests.
//
// Each test runs the same fixture through both paths — AnalyzeContext
// (packages.Load / go list) and AnalyzeNative (direct go/types) — and
// compares. Items 4 and 6 are aligned (the native path now behaves like
// packages.Load); items 1, 2, 3, 5 and 7 are accepted differences, pinned
// here with each side's determined behaviour:
//
//  1. ListError: packages.Load also reports an aggregated `go list
//     -export` ListError ("-: # pkg" plus the same type errors at
//     generated positions) for ill-typed packages. The native path has
//     no export-data step to reproduce it from, and the ListError
//     carries no information beyond the individual type errors, which
//     both paths report at .goo positions. Accepted; the test pins that
//     the ListError exists only on the packages.Load side and that the
//     remaining errors agree.
//  2. cgo: the native path checks with FakeImportC, so C types degrade
//     to invalid (silently) and the cgo-generated scope entries
//     (_Ctype_*, _Cgo_*) are absent. Running cgo in the native path
//     would mean invoking the cgo tool and parsing its generated files.
//     Accepted; the test pins each side's scope and the type of a
//     function returning C.int.
//  3. import cycle: packages.Load reports "could not import Y (import
//     cycle: [stack])" at the import go/packages' DFS blames, plus a
//     ListError; the native path reports "could not import X (import
//     cycle not allowed)" at the import that closes the cycle in check
//     order. Replicating go/packages' DFS root order and map-iteration
//     order is fragile (partly nondeterministic for multi-import
//     packages), and the native wording matches `go build`'s. Accepted;
//     the test pins both exact messages for a deterministic fixture.
//  4. main package import: ALIGNED. A package in another directory
//     importing a main package is now rejected by the native importer
//     with go list's message ("import %q is a program, not an
//     importable package"); the same-directory import (external test
//     package, test main) stays allowed in both paths, like go list's
//     parent.Dir != p.Dir rule.
//  5. cross-module .goo dependency: a .go-only dependency resolves
//     identically in both paths. A .goo file in a (local, replace)
//     dependency IS checked by the native path (its symbols land in
//     the dep scope as Goo_*), but callers in both paths still cannot
//     use the goo names, because lowering does not rewrite selectors
//     for external packages. Making them callable would need
//     engine-level pub maps for external packages, and would diverge
//     from the CLI/packages.Load behaviour. Accepted; the test pins the
//     identical caller error and the differing dep scopes.
//  6. legacy // +build lines: ALIGNED already (the loader translates
//     them, the generated file carries them for go list). The tests
//     below are the missing contrast coverage: excluded and satisfied
//     // +build lines in .goo and .go files.
//  7. NoPos errors: a type error on a synthetic lowered node (NoPos)
//     falls back to the package clause of the first file in the native
//     path, where packages.Load reports it positionless ("-: msg").
//     The fallback is intentional — a diagnostic needs a position, and
//     the package clause anchors it in the right file. Accepted; the
//     test pins both shapes.

// round2RawErrors runs both paths on a fixture and returns the raw
// (unnormalized) error strings of each, with the temp dir replaced.
func round2RawErrors(t *testing.T, files map[string]string) (dir string, a, b []string) {
	t.Helper()
	dir, p := nativeFixture(t, files)
	_, resA, _, resB := runBothPaths(t, p)
	raw := func(errs []error) []string {
		var out []string
		for _, e := range errs {
			out = append(out, strings.ReplaceAll(e.Error(), dir, "$DIR"))
		}
		return out
	}
	return dir, raw(resA.Errors), raw(resB.Errors)
}

func TestNativeRound2ListError(t *testing.T) {
	_, a, b := round2RawErrors(t, map[string]string{
		"main.goo": "package main\nimport \"fmt\"\nfunc main() {\n\tx := \"a\" + 1\n\tfmt.Println(x, 不存在)\n}\n",
	})
	// The packages.Load side reports one aggregated ListError: "-: # pkg"
	// plus the same two type errors at generated positions (temp paths).
	var listErrs []string
	for _, e := range a {
		if strings.HasPrefix(e, "-: # ") {
			listErrs = append(listErrs, e)
		}
	}
	if len(listErrs) != 1 {
		t.Fatalf("packages.Load path: want exactly one ListError, got %d:\n%s", len(listErrs), strings.Join(a, "\n"))
	}
	for _, want := range []string{
		"invalid operation: \"a\" + 1 (mismatched types untyped string and untyped int)",
		"undefined: 不存在",
	} {
		if !strings.Contains(listErrs[0], want) {
			t.Fatalf("ListError does not repeat the type error %q:\n%s", want, listErrs[0])
		}
	}
	// The native side has no ListError at all ...
	for _, e := range b {
		if strings.HasPrefix(e, "-: # ") {
			t.Fatalf("native path unexpectedly reports a ListError: %q", e)
		}
	}
	// ... and the individual errors agree exactly.
	compareStringSlices(t, "type errors without ListError", normalizeErrorsFromRaw(a), normalizeErrorsFromRaw(b))
}

// normalizeErrorsFromRaw is normalizeErrors applied to already-rendered
// error strings (dir already replaced with $DIR).
func normalizeErrorsFromRaw(errs []string) []string {
	var out []string
	for _, msg := range errs {
		if strings.HasPrefix(msg, "-: # ") {
			continue
		}
		out = append(out, msg)
	}
	sort.Strings(out)
	return out
}

func TestNativeRound2Cgo(t *testing.T) {
	dir, p := nativeFixture(t, map[string]string{
		"lib/cgo.go": "package lib\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\n\nfunc Number() C.int { return C.int(42) }\n",
		"main.goo": "package main\nimport (\"example.com/nativecheck/lib\"; \"fmt\")\nfunc main() { fmt.Println(lib.Number()) }\n",
	})
	engA, resA, engB, resB := runBothPaths(t, p)
	if errs := normalizeErrors(resA.Errors, dir); len(errs) != 0 {
		t.Fatalf("packages.Load path errors:\n%s", strings.Join(errs, "\n"))
	}
	if errs := normalizeErrors(resB.Errors, dir); len(errs) != 0 {
		t.Fatalf("native path errors:\n%s", strings.Join(errs, "\n"))
	}
	depA := engA.Imported["example.com/nativecheck/lib"]
	depB := engB.Imported["example.com/nativecheck/lib"]
	if depA == nil || depB == nil {
		t.Fatalf("missing lib package: packages.Load=%v native=%v", depA, depB)
	}
	scopeA, scopeB := depA.Scope().Names(), depB.Scope().Names()
	// The native scope holds only the Go-visible names: no cgo-generated
	// entries, because FakeImportC never runs cgo.
	if len(scopeB) != 1 || scopeB[0] != "Number" {
		t.Fatalf("native lib scope = %v, want [Number]", scopeB)
	}
	// The packages.Load scope holds the cgo-generated entries.
	for _, want := range []string{"Number", "_Ctype_int"} {
		found := false
		for _, n := range scopeA {
			if n == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("packages.Load lib scope %v missing %q", scopeA, want)
		}
	}
	// The C type itself: invalid in the native path, a real type in the
	// packages.Load path.
	numB := depB.Scope().Lookup("Number").String()
	if !strings.Contains(numB, "invalid type") {
		t.Fatalf("native lib.Number = %q, want it to degrade to invalid type", numB)
	}
	numA := depA.Scope().Lookup("Number").String()
	if !strings.Contains(numA, "_Ctype_int") {
		t.Fatalf("packages.Load lib.Number = %q, want it to return C.int (_Ctype_int)", numA)
	}
}

func TestNativeRound2ImportCycle(t *testing.T) {
	dir, p := nativeFixture(t, map[string]string{
		"a/a.goo": "package a\nimport \"example.com/nativecheck/b\"\nfunc A() string { return b.B() }\n",
		"b/b.goo": "package b\nimport \"example.com/nativecheck/a\"\nfunc B() string { return a.A() }\n",
		"main.goo": "package main\nimport (\"example.com/nativecheck/a\"; \"fmt\")\nfunc main() { fmt.Println(a.A()) }\n",
	})
	_, resA, _, resB := runBothPaths(t, p)
	// packages.Load: a ListError ("-: import cycle not allowed: import
	// stack: [...]") plus the "could not import" error at a's import of b.
	// The ListError is the item-1 shape, kept here, not dropped.
	compareStringSlices(t, "import-cycle errors (packages.Load)", normalizeErrors(resA.Errors, dir), []string{
		"$DIR/a/a.goo:2:8: could not import example.com/nativecheck/b (import cycle: [example.com/nativecheck/b example.com/nativecheck/a])",
		"-: import cycle not allowed: import stack: [example.com/nativecheck example.com/nativecheck/a example.com/nativecheck/b example.com/nativecheck/a]",
	})
	// Native: the same cycle, reported at the import that closes it in
	// check order, with go build's wording.
	compareStringSlices(t, "import-cycle errors (native)", normalizeErrors(resB.Errors, dir), []string{
		"$DIR/b/b.goo:2:8: could not import example.com/nativecheck/a (import cycle not allowed)",
	})
}

// TestNativeRound2MainPackageImport pins the aligned behaviour for
// importing a main package from another directory: both paths reject it
// with go list's message. The native error is wrapped in go/types'
// "could not import" shape and points at the .goo import spec; the
// packages.Load error points at the generated file (no sourcemap
// mapping is applied to package errors there). A follow-up
// "undefined: main" is the native path's usual shape for a failed
// import (go/types keeps checking with a fake package).
func TestNativeRound2MainPackageImport(t *testing.T) {
	_, a, b := round2RawErrors(t, map[string]string{
		"main.goo": "package main\nfunc Helper() string { return \"h\" }\nfunc main() {}\n",
		"lib/lib.goo": "package lib\nimport \"example.com/nativecheck\"\nfunc Use() string { return main.Helper() }\n",
	})
	if len(a) != 1 || !strings.Contains(a[0], "import \"example.com/nativecheck\" is a program, not an importable package") {
		t.Fatalf("packages.Load path errors:\n%s", strings.Join(a, "\n"))
	}
	compareStringSlices(t, "main-package import errors (native)", normalizeErrorsFromRaw(b), []string{
		"$DIR/lib/lib.goo:2:8: could not import example.com/nativecheck (import \"example.com/nativecheck\" is a program, not an importable package)",
		"$DIR/lib/lib.goo:3:28: undefined: main",
	})
}

// TestNativeRound2MainTestImport pins the same-directory exception: an
// external test package (and the test main) may import the main package
// it tests, in both paths.
func TestNativeRound2MainTestImport(t *testing.T) {
	// Using the package's real name (`main`) as qualifier: accepted.
	_, a, b := round2RawErrors(t, map[string]string{
		"main.goo": "package main\nfunc Helper() string { return \"h\" }\nfunc main() {}\n",
		"main_test.goo": "package main_test\nimport (\"example.com/nativecheck\"; \"testing\")\nfunc TestHelper(t *testing.T) {\n\tif main.Helper() != \"h\" {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n",
	})
	if len(a) != 0 {
		t.Fatalf("packages.Load path errors:\n%s", strings.Join(a, "\n"))
	}
	if len(b) != 0 {
		t.Fatalf("native path errors:\n%s", strings.Join(b, "\n"))
	}
	// Using the path base (`nativecheck`) as qualifier: rejected
	// identically in both paths — the imported package is named "main",
	// so `nativecheck` is undefined and the import is unused.
	_, a, b = round2RawErrors(t, map[string]string{
		"main.goo": "package main\nfunc Helper() string { return \"h\" }\nfunc main() {}\n",
		"main_test.goo": "package main_test\nimport (\"example.com/nativecheck\"; \"testing\")\nfunc TestHelper(t *testing.T) {\n\tif nativecheck.Helper() != \"h\" {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n",
	})
	want := []string{
		"$DIR/main_test.goo:2:9: \"example.com/nativecheck\" imported as main and not used",
		"$DIR/main_test.goo:4:5: undefined: nativecheck",
	}
	compareStringSlices(t, "main_test qualifier errors (packages.Load)", normalizeErrorsFromRaw(a), want)
	compareStringSlices(t, "main_test qualifier errors (native)", normalizeErrorsFromRaw(b), want)
}

// crossModuleFixture builds a module whose main package imports a
// dependency module via replace (depFiles live in ./dep).
func crossModuleFixture(t *testing.T, depFiles map[string]string, mainSrc string) (string, *project.Project) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, src string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/nativecheck\n\ngo 1.27\n\nrequire example.com/dep v1.0.0\n\nreplace example.com/dep => ./dep\n")
	write("dep/go.mod", "module example.com/dep\n\ngo 1.27\n")
	for name, src := range depFiles {
		write("dep/"+name, src)
	}
	write("main.goo", mainSrc)
	p, err := project.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return dir, p
}

func runBothPathsOn(t *testing.T, p *project.Project) (engA *compiler.Engine, resA *compiler.Result, engB *compiler.Engine, resB *compiler.Result) {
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

// TestNativeRound2CrossModuleGoOnly: a cross-module dependency with only
// .go files resolves identically in both paths.
func TestNativeRound2CrossModuleGoOnly(t *testing.T) {
	dir, p := crossModuleFixture(t,
		map[string]string{"helper.go": "package dep\nfunc Helper() string { return \"dep go\" }\n"},
		"package main\nimport (\"example.com/dep\"; \"fmt\")\nfunc main() { fmt.Println(dep.Helper()) }\n")
	engA, resA, engB, resB := runBothPathsOn(t, p)
	if errs := normalizeErrors(resA.Errors, dir); len(errs) != 0 {
		t.Fatalf("packages.Load path errors:\n%s", strings.Join(errs, "\n"))
	}
	if errs := normalizeErrors(resB.Errors, dir); len(errs) != 0 {
		t.Fatalf("native path errors:\n%s", strings.Join(errs, "\n"))
	}
	scopeA := engA.Imported["example.com/dep"].Scope().Names()
	scopeB := engB.Imported["example.com/dep"].Scope().Names()
	compareStringSlices(t, "dep scope", scopeA, scopeB)
	if len(scopeA) != 1 || scopeA[0] != "Helper" {
		t.Fatalf("dep scope = %v, want [Helper]", scopeA)
	}
}

// TestNativeRound2CrossModuleGoo: a .goo file in a cross-module (replace)
// dependency. Both paths report the same caller error — the goo names
// are not callable from the main module, because lowering does not
// rewrite selectors for external packages — while the dep scopes differ:
// the native path checks the local replace target's .goo files (so
// Goo_问好 is in scope), packages.Load only sees the .go files.
func TestNativeRound2CrossModuleGoo(t *testing.T) {
	dir, p := crossModuleFixture(t,
		map[string]string{
			"dep.goo":      "package dep\npub func 问好() string { return \"dep goo\" }\n",
			"helper.go":    "package dep\nfunc 辅助() string { return \"dep go\" }\n",
			"dep_test.goo": "package dep\nimport \"testing\"\nfunc Test问好(t *testing.T) {}\n",
		},
		"package main\nimport (\"example.com/dep\"; \"fmt\")\nfunc main() { fmt.Println(dep.问好()) }\n")
	engA, resA, engB, resB := runBothPathsOn(t, p)
	want := []string{"$DIR/main.goo:3:31: undefined: dep.问好"}
	compareStringSlices(t, "cross-module goo caller errors (packages.Load)", normalizeErrors(resA.Errors, dir), want)
	compareStringSlices(t, "cross-module goo caller errors (native)", normalizeErrors(resB.Errors, dir), want)
	compareStringSlices(t, "dep scope (packages.Load)", engA.Imported["example.com/dep"].Scope().Names(), []string{"辅助"})
	compareStringSlices(t, "dep scope (native)", engB.Imported["example.com/dep"].Scope().Names(), []string{"Goo_问好", "辅助"})
}

// TestNativeRound2PlusBuild: legacy // +build lines in .goo and .go
// files, contrasted between both paths. Excluded files redeclare a
// function, so including one by mistake is a loud error; the satisfied
// file is called from main, so excluding it by mistake is a loud error.
func TestNativeRound2PlusBuild(t *testing.T) {
	cases := map[string]map[string]string{
		"ignore-goo": {
			"lib/lib.goo":     "package lib\n\nfunc 内部() string { return \"lib\" }\n",
			"lib/ignored.goo": "// +build ignore\n\npackage lib\n\nfunc 内部() string { return \"ignored\" }\n",
			"main.goo":        "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"hi\") }\n",
		},
		"unsatisfied-goo": {
			"lib/lib.goo":   "package lib\n\nfunc 内部() string { return \"lib\" }\n",
			"lib/win.goo":   "// +build windows\n\npackage lib\n\nfunc 内部() string { return \"windows\" }\n",
			"main.goo":      "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"hi\") }\n",
		},
		"satisfied-goo": {
			"lib/lib.goo":   "package lib\n\nfunc 内部() string { return \"lib\" }\n",
			"lib/linux.goo": "// +build linux\n\npackage lib\n\npub func 平台() string { return \"linux\" }\n",
			"main.goo":      "package main\nimport (\"example.com/nativecheck/lib\"; \"fmt\")\nfunc main() { fmt.Println(lib.平台()) }\n",
		},
		"ignore-go": {
			"lib/lib.goo":    "package lib\n\nfunc 内部() string { return \"lib\" }\n",
			"lib/ignored.go": "// +build ignore\n\npackage lib\n\nfunc 内部() string { return \"ignored\" }\n",
			"main.goo":       "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"hi\") }\n",
		},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			dir, p := nativeFixture(t, files)
			_, resA, _, resB := runBothPaths(t, p)
			if errs := normalizeErrors(resA.Errors, dir); len(errs) != 0 {
				t.Fatalf("packages.Load path errors:\n%s", strings.Join(errs, "\n"))
			}
			if errs := normalizeErrors(resB.Errors, dir); len(errs) != 0 {
				t.Fatalf("native path errors:\n%s", strings.Join(errs, "\n"))
			}
			for gen, outA := range resA.Files {
				outB, ok := resB.Files[gen]
				if !ok || outA.Generated != outB.Generated {
					t.Fatalf("generated source differs for %s", gen)
				}
			}
		})
	}
}

// TestNativeRound2NoPos: a type error on a synthetic lowered node carries
// NoPos. The native path falls back to the package clause of the first
// file (main.goo:1:1); packages.Load reports the same messages
// positionless ("-: msg").
func TestNativeRound2NoPos(t *testing.T) {
	dir, p := nativeFixture(t, map[string]string{
		"main.goo": "package main\nimport \"fmt\"\nfunc 取() (int, string, error) { return 1, \"a\", nil }\nfunc main() {\n\ts := (取())?\n\tfmt.Println(s)\n}\n",
	})
	_, resA, _, resB := runBothPaths(t, p)
	common := "$DIR/main.goo:5:7: ? requires an enclosing function ending in error"
	compareStringSlices(t, "NoPos errors (packages.Load)", normalizeErrors(resA.Errors, dir), []string{
		common,
		"-: assignment mismatch: 1 variable but (func() (int, string) literal) returns 2 values",
		"-: declared and not used: _goo_101_resultc",
	})
	compareStringSlices(t, "NoPos errors (native)", normalizeErrors(resB.Errors, dir), []string{
		"$DIR/main.goo:1:1: assignment mismatch: 1 variable but (func() (int, string) literal) returns 2 values",
		"$DIR/main.goo:1:1: declared and not used: _goo_101_resultc",
		common,
	})
}
