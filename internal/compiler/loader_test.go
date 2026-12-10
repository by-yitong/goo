package compiler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeLoaderFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n\ngo 1.27\n"), 0644); err != nil {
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
	return dir
}

func TestLoaderResolve(t *testing.T) {
	dir := writeLoaderFixture(t, map[string]string{
		"lib/lib.goo":     "package lib\n",
		"localdep/go.mod": "module example.com/dep\n\ngo 1.27\n",
		"localdep/dep.go": "package dep\n",
	})
	// Add a replace directive pointing at the local dir.
	gomod := "module example.com/x\n\ngo 1.27\n\nrequire example.com/dep v1.0.0\n\nreplace example.com/dep => ./localdep\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0644); err != nil {
		t.Fatal(err)
	}
	loader, err := NewPackageLoader(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := loader.Resolve("fmt", dir); d == "" || !strings.HasSuffix(d, filepath.Join("src", "fmt")) {
		t.Fatalf("stdlib resolve: got %q", d)
	}
	if d := loader.Resolve("example.com/x/lib", dir); d != filepath.Join(dir, "lib") {
		t.Fatalf("module-local resolve: got %q", d)
	}
	if d := loader.Resolve("example.com/dep", dir); d != filepath.Join(dir, "localdep") {
		t.Fatalf("replace resolve: got %q", d)
	}
	if d := loader.Resolve("example.com/nope", dir); d != "" {
		t.Fatalf("nonexistent resolve: got %q", d)
	}
	// Batched resolution returns the same answers.
	got := loader.ResolveMany([]string{"fmt", "example.com/x/lib", "example.com/nope"}, dir)
	if got["fmt"] == "" || got["example.com/x/lib"] != filepath.Join(dir, "lib") || got["example.com/nope"] != "" {
		t.Fatalf("ResolveMany: got %v", got)
	}
}

func TestLoaderDirScan(t *testing.T) {
	dir := writeLoaderFixture(t, map[string]string{
		"lib/a.go":        "package lib\n\nimport \"fmt\"\n\nfunc A() string { return fmt.Sprint(1) }\n",
		"lib/b.goo":       "package lib\n\nimport \"strings\"\n\nfunc B() string { return strings.ToUpper(\"b\") }\n",
		"lib/c_test.go":   "package lib\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
		"lib/d_test.goo":  "package lib_test\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
		"lib/ignored.go":  "//go:build ignore\n\npackage lib\n\nfunc Ignored() {}\n",
		"lib/win.go":      "//go:build windows\n\npackage lib\n\nfunc Win() {}\n",
		"lib/ignored.goo": "//go:build ignore\n\npackage lib\n\nfunc IgnoredGoo() {}\n",
	})
	loader, err := NewPackageLoader(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	pd := loader.Dir(filepath.Join(dir, "lib"))
	if pd.Name != "lib" {
		t.Fatalf("Name = %q", pd.Name)
	}
	if pd.XTestName != "lib_test" {
		t.Fatalf("XTestName = %q", pd.XTestName)
	}
	if len(pd.GoFiles) != 1 || !strings.HasSuffix(pd.GoFiles[0], "a.go") {
		t.Fatalf("GoFiles = %v", pd.GoFiles)
	}
	if len(pd.GooFiles) != 1 || !strings.HasSuffix(pd.GooFiles[0], "b.goo") {
		t.Fatalf("GooFiles = %v", pd.GooFiles)
	}
	if len(pd.GoTestFiles) != 1 || !strings.HasSuffix(pd.GoTestFiles[0], "c_test.go") {
		t.Fatalf("GoTestFiles = %v", pd.GoTestFiles)
	}
	if len(pd.GooXTestFiles) != 1 || !strings.HasSuffix(pd.GooXTestFiles[0], "d_test.goo") {
		t.Fatalf("GooXTestFiles = %v", pd.GooXTestFiles)
	}
	if len(pd.GoFiles)+len(pd.GooFiles)+len(pd.GoTestFiles)+len(pd.GooXTestFiles) != 4 {
		t.Fatalf("build-tagged files leaked into the scan: %+v", pd)
	}
	for _, want := range []string{"fmt", "strings", "testing"} {
		found := false
		for _, p := range pd.Imports {
			if p == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("Imports %v missing %q", pd.Imports, want)
		}
	}
	if pd.Broken != "" {
		t.Fatalf("Broken = %q", pd.Broken)
	}
}

func TestLoaderCacheInvalidation(t *testing.T) {
	dir := writeLoaderFixture(t, map[string]string{
		"lib/a.goo": "package lib\n\nimport \"fmt\"\n\nfunc A() string { return fmt.Sprint(1) }\n",
	})
	loader, err := NewPackageLoader(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	libDir := filepath.Join(dir, "lib")
	first := loader.Dir(libDir)
	if len(first.Imports) != 1 || first.Imports[0] != "fmt" {
		t.Fatalf("first scan Imports = %v", first.Imports)
	}
	// Rewrite with a new import but keep the old mtime: the cache must
	// still serve the old entry (mtime is the invalidation signal).
	now := time.Now()
	if err := os.WriteFile(filepath.Join(libDir, "a.goo"), []byte("package lib\n\nimport (\"fmt\"; \"strings\")\n\nfunc A() string { return fmt.Sprint(1) + strings.ToUpper(\"b\") }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(libDir, "a.goo"), now, first.ModTime); err != nil {
		t.Fatal(err)
	}
	stale := loader.Dir(libDir)
	if len(stale.Imports) != 1 {
		t.Fatalf("mtime-unchanged scan should stay cached, Imports = %v", stale.Imports)
	}
	// Bump the mtime: the scan must refresh.
	if err := os.Chtimes(filepath.Join(libDir, "a.goo"), now, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	refreshed := loader.Dir(libDir)
	if len(refreshed.Imports) != 2 {
		t.Fatalf("mtime-bumped scan Imports = %v, want [fmt strings]", refreshed.Imports)
	}
}

func TestLoaderBrokenDir(t *testing.T) {
	dir := writeLoaderFixture(t, map[string]string{
		"lib/a.go": "package a\n\nfunc A() {}\n",
		"lib/b.go": "package b\n\nfunc B() {}\n",
	})
	loader, err := NewPackageLoader(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	pd := loader.Dir(filepath.Join(dir, "lib"))
	want := "found packages a (a.go) and b (b.go) in " + filepath.Join(dir, "lib")
	if pd.Broken != want {
		t.Fatalf("Broken = %q, want %q", pd.Broken, want)
	}
}

func TestLoaderPackageDirs(t *testing.T) {
	dir := writeLoaderFixture(t, map[string]string{
		"lib/a.goo":     "package lib\n",
		"other/b.go":    "package other\n",
		"vendor/v/v.go": "package v\n",
		"nested/go.mod": "module example.com/nested\n\ngo 1.27\n",
		"nested/c.goo":  "package c\n",
	})
	loader, err := NewPackageLoader(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	dirs := loader.PackageDirs()
	want := []string{filepath.Join(dir, "lib"), filepath.Join(dir, "other")}
	if len(dirs) != len(want) {
		t.Fatalf("PackageDirs = %v, want %v", dirs, want)
	}
	for i := range want {
		if dirs[i] != want[i] {
			t.Fatalf("PackageDirs = %v, want %v", dirs, want)
		}
	}
	// Overlay-synthesized directory (the generated runtime package).
	overlay := map[string][]byte{
		filepath.Join(dir, "internal", "gooruntime", "goo_runtime_gen.go"): []byte("package gooruntime\n"),
	}
	loader2, err := NewPackageLoader(dir, overlay)
	if err != nil {
		t.Fatal(err)
	}
	dirs2 := loader2.PackageDirs()
	found := false
	for _, d := range dirs2 {
		if d == filepath.Join(dir, "internal", "gooruntime") {
			found = true
		}
	}
	if !found {
		t.Fatalf("PackageDirs with overlay = %v, missing internal/gooruntime", dirs2)
	}
	pd := loader2.Dir(filepath.Join(dir, "internal", "gooruntime"))
	if pd.Name != "gooruntime" || len(pd.GoFiles) != 1 {
		t.Fatalf("runtime dir scan: %+v", pd)
	}
}

func TestLoaderSetOverlay(t *testing.T) {
	// SetOverlay swaps the per-round overlay without dropping the
	// loader's caches: a later overlay's contents win for reads, and
	// the loader stays usable afterwards.
	dir := writeLoaderFixture(t, map[string]string{
		"main.goo": "package main\n",
	})
	loader, err := NewPackageLoader(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Warm a cache entry first: resolving fmt populates goList.
	if d := loader.Resolve("fmt", dir); d == "" {
		t.Fatal("fmt did not resolve")
	}
	overlayFile := filepath.Join(dir, "main.go")
	loader.SetOverlay(map[string][]byte{overlayFile: []byte("package main\n// v1\n")})
	src, err := loader.ReadFile(overlayFile)
	if err != nil || string(src) != "package main\n// v1\n" {
		t.Fatalf("overlay read after SetOverlay: %q, %v", src, err)
	}
	loader.SetOverlay(map[string][]byte{overlayFile: []byte("package main\n// v2\n")})
	src, err = loader.ReadFile(overlayFile)
	if err != nil || string(src) != "package main\n// v2\n" {
		t.Fatalf("overlay read after second SetOverlay: %q, %v", src, err)
	}
	// The goList cache survived the overlay swaps.
	if d := loader.Resolve("fmt", dir); d == "" {
		t.Fatal("fmt resolution lost after SetOverlay")
	}
	// Dropping the overlay falls back to disk (main.go is not there).
	loader.SetOverlay(nil)
	if _, err := loader.ReadFile(overlayFile); err == nil {
		t.Fatal("expected missing file after overlay cleared")
	}
}
