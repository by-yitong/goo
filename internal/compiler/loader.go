// Package loader: import path resolution and package directory discovery
// for the native (go/types-direct) type checker.
//
// This mirrors what `go list` + packages.Load do for AnalyzeContext, but
// without spawning go list per package and without parsing generated files:
// import paths under the module resolve textually from the go.mod prefix,
// anything else is asked of `go list` once (batched, cached), and package
// directories are scanned for their .go/.goo files with an incremental
// cache keyed on directory mtime plus the overlay contents.
//
// The cache strategy follows zgo's lsp/gopkg.go: a directory entry is
// fresh while the newest .go/.goo mtime in the directory (and the overlay
// fingerprint for that directory) is unchanged.
package compiler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"
	syntax "goo/internal/syntax"
)

// PackageLoader resolves import paths to directories and discovers the
// files of a package directory. It is safe for concurrent use.
type PackageLoader struct {
	root       string
	modulePath string
	goVersion  string // "go1.27" style, from the go.mod go directive ("" when unknown)
	// overlay maps absolute file paths to in-memory contents (the
	// generated runtime package, open LSP documents); it wins over
	// disk reads. It is the only per-round state: the caches below
	// live as long as the loader, so a long-lived caller reuses them
	// across analyses and only swaps the overlay in per round
	// (SetOverlay). The overlay map itself is never mutated in place,
	// only replaced, so readers holding a snapshot stay consistent.
	overlay   map[string][]byte
	overlayMu sync.RWMutex

	mu sync.Mutex
	// goList caches `go list` resolutions by import path ("" = unresolved).
	goList map[string]string
	// dirs caches directory scans by absolute directory.
	dirs map[string]*packageDir
	// checkedExt caches type-checked external (non-module) packages by
	// import path; the entry is valid while the directory fingerprint
	// (mtime + file list) matches.
	checkedExt map[string]*checkedExternal
}

// checkedExternal is a type-checked dependency outside the module.
type checkedExternal struct {
	pkg     *types.Package
	dir     string
	modTime time.Time
	files   []string
}

// packageDir is one directory's discovered package contents.
type packageDir struct {
	Dir           string
	ModTime       time.Time // latest .go/.goo mtime on disk (zero when none)
	overlayHash   string    // hash of the overlay file names+contents for this dir
	Name          string    // package name from the non-test files ("" when none)
	GoFiles       []string  // non-test .go files (absolute paths)
	GoTestFiles   []string  // _test.go files whose package clause is Name
	GoXTestFiles  []string  // _test.go files whose package clause is Name+"_test"
	GooFiles      []string  // non-test .goo files
	GooTestFiles  []string  // _test.goo files whose package clause is Name
	GooXTestFiles []string  // _test.goo files whose package clause is Name+"_test"
	Imports       []string  // sorted unique import paths of all files in the dir
	XTestName     string    // external test package name ("" when none)
	Broken        string    // non-empty when the dir cannot be a package
	nameFile      string    // first file that set Name (for the Broken message)
}

// NewPackageLoader builds a loader for the module rooted at root.
// overlay maps absolute file paths to in-memory contents (the generated
// runtime package, open LSP documents); it wins over disk reads.
func NewPackageLoader(root string, overlay map[string][]byte) (*PackageLoader, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(abs, "go.mod"))
	if err != nil {
		return nil, err
	}
	modPath := modfile.ModulePath(data)
	if modPath == "" {
		return nil, fmt.Errorf("go.mod in %s has no module line", abs)
	}
	l := &PackageLoader{
		root: abs, modulePath: modPath, overlay: overlay,
		goList: map[string]string{}, dirs: map[string]*packageDir{},
		checkedExt: map[string]*checkedExternal{},
	}
	if mf, err := modfile.Parse(filepath.Join(abs, "go.mod"), data, nil); err == nil && mf.Go != nil {
		l.goVersion = "go" + mf.Go.Version
	}
	return l, nil
}

// SetOverlay replaces the per-round overlay (open documents, generated
// runtime) while keeping the loader's caches: type-checked external
// packages, `go list` resolutions and directory scans stay warm. The
// map is copied, so the caller keeps owning the one it passed in.
func (l *PackageLoader) SetOverlay(overlay map[string][]byte) {
	next := make(map[string][]byte, len(overlay))
	for k, v := range overlay {
		next[k] = v
	}
	l.overlayMu.Lock()
	l.overlay = next
	l.overlayMu.Unlock()
}

// getOverlay returns the current overlay snapshot. The map is never
// mutated after publication, so the caller may read it without holding
// the lock.
func (l *PackageLoader) getOverlay() map[string][]byte {
	l.overlayMu.RLock()
	defer l.overlayMu.RUnlock()
	return l.overlay
}

// Root returns the module root directory.
func (l *PackageLoader) Root() string { return l.root }

// ModulePath returns the module path from go.mod.
func (l *PackageLoader) ModulePath() string { return l.modulePath }

// GoVersion returns the module's go directive as "go1.27" ("" when unknown).
func (l *PackageLoader) GoVersion() string { return l.goVersion }

// GetCheckedExternal returns a cached type-checked external package when
// the directory fingerprint (directory + mtime + file list) still matches.
func (l *PackageLoader) GetCheckedExternal(path, dir string, modTime time.Time, files []string) (*types.Package, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.checkedExt[path]
	if !ok || e.dir != dir || !e.modTime.Equal(modTime) || !equalStrings(e.files, files) {
		return nil, false
	}
	return e.pkg, true
}

// SetCheckedExternal caches a type-checked external package.
func (l *PackageLoader) SetCheckedExternal(path string, pkg *types.Package, dir string, modTime time.Time, files []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.checkedExt[path] = &checkedExternal{pkg: pkg, dir: dir, modTime: modTime, files: files}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ReadFile returns a file's contents; overlay entries win over disk.
func (l *PackageLoader) ReadFile(name string) ([]byte, error) {
	if src, ok := l.getOverlay()[filepath.Clean(name)]; ok {
		return src, nil
	}
	return os.ReadFile(name)
}

// ImportPath returns the import path of a directory inside the module
// ("" when the directory is outside the module).
func (l *PackageLoader) ImportPath(dir string) string {
	rel, err := filepath.Rel(l.root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	if rel == "." {
		return l.modulePath
	}
	return l.modulePath + "/" + filepath.ToSlash(rel)
}

// Resolve maps an import path to a directory. Paths under the module
// resolve textually (fromDir must be inside the module); anything else is
// asked of `go list` in the module's context. "" means unresolved.
func (l *PackageLoader) Resolve(importPath, fromDir string) string {
	if isWithinDir(fromDir, l.root) {
		if dir, ok := l.ModuleDir(importPath, fromDir); ok {
			return dir
		}
	}
	return l.GoListDir(importPath)
}

// ResolveMany resolves several import paths, batching the `go list` call
// for the ones that are not module-local. Results are cached.
func (l *PackageLoader) ResolveMany(importPaths []string, fromDir string) map[string]string {
	out := map[string]string{}
	var external []string
	l.mu.Lock()
	for _, p := range importPaths {
		if d, ok := l.goList[p]; ok {
			out[p] = d
		}
	}
	l.mu.Unlock()
	for _, p := range importPaths {
		if _, done := out[p]; done {
			continue
		}
		if isWithinDir(fromDir, l.root) {
			if dir, ok := l.ModuleDir(p, fromDir); ok {
				l.mu.Lock()
				l.goList[p] = dir
				l.mu.Unlock()
				out[p] = dir
				continue
			}
		}
		external = append(external, p)
	}
	if len(external) > 0 {
		for p, d := range goListDirs(external, l.root) {
			l.mu.Lock()
			l.goList[p] = d
			l.mu.Unlock()
			out[p] = d
		}
	}
	return out
}

// ModuleDir resolves an import path inside the module that contains
// fromDir: walk up to the nearest go.mod and strip its module prefix.
// A path that lands inside a nested module (a directory below the root
// with its own go.mod) is not part of this module.
func (l *PackageLoader) ModuleDir(importPath, fromDir string) (string, bool) {
	dir := fromDir
	for {
		modPath, ok := readModulePath(filepath.Join(dir, "go.mod"))
		if ok {
			if importPath == modPath {
				return dir, true
			}
			if strings.HasPrefix(importPath, modPath+"/") {
				cand := filepath.Join(dir, strings.TrimPrefix(importPath, modPath+"/"))
				if l.hasNestedModule(cand) {
					return "", false
				}
				return cand, true
			}
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// hasNestedModule reports whether cand itself, or any directory between
// cand and the module root, holds a go.mod (i.e. cand is a nested module,
// not part of this module).
func (l *PackageLoader) hasNestedModule(cand string) bool {
	d := cand
	for {
		if d == l.root {
			return false
		}
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return false
		}
		d = parent
	}
}

// GoListDir asks `go list` for one import path's directory (cached).
func (l *PackageLoader) GoListDir(importPath string) string {
	l.mu.Lock()
	if d, ok := l.goList[importPath]; ok {
		l.mu.Unlock()
		return d
	}
	l.mu.Unlock()
	d := goListDirs([]string{importPath}, l.root)[importPath]
	l.mu.Lock()
	l.goList[importPath] = d
	l.mu.Unlock()
	return d
}

// PackageDirs lists every directory in the module that holds .go/.goo
// files, sorted by import path, plus directories synthesized from overlay
// files (e.g. the generated runtime package, which has no disk directory).
// It mirrors what `go list ./...` walks: version control, vendor,
// node_modules, testdata and dot/underscore directories are skipped, as
// are nested modules.
func (l *PackageLoader) PackageDirs() []string {
	seen := map[string]bool{}
	var dirs []string
	add := func(dir string) {
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	_ = filepath.WalkDir(l.root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if name != l.root {
				switch d.Name() {
				case ".git", ".goo", "node_modules", "vendor", "testdata":
					return filepath.SkipDir
				}
				if strings.HasPrefix(d.Name(), ".") || strings.HasPrefix(d.Name(), "_") {
					return filepath.SkipDir
				}
				if _, err := os.Stat(filepath.Join(name, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if strings.HasSuffix(name, ".go") || strings.HasSuffix(name, ".goo") {
			add(filepath.Dir(name))
		}
		return nil
	})
	for path := range l.getOverlay() {
		if (strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".goo")) && isWithinDir(path, l.root) {
			add(filepath.Dir(path))
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return l.ImportPath(dirs[i]) < l.ImportPath(dirs[j]) })
	return dirs
}

// Dir returns the cached scan of a directory, re-scanning when the
// directory mtime or the overlay fingerprint changed.
func (l *PackageLoader) Dir(dir string) *packageDir {
	mt, oh := l.dirFingerprint(dir)
	l.mu.Lock()
	defer l.mu.Unlock()
	if d, ok := l.dirs[dir]; ok && d.ModTime.Equal(mt) && d.overlayHash == oh {
		return d
	}
	d := l.scanDir(dir, mt, oh)
	l.dirs[dir] = d
	return d
}

// dirFingerprint is the cache key for a directory scan: the newest
// .go/.goo mtime on disk, plus a hash of the overlay files in the dir.
func (l *PackageLoader) dirFingerprint(dir string) (time.Time, string) {
	var latest time.Time
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, ".goo") {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().After(latest) {
				latest = info.ModTime()
			}
		}
	}
	h := sha256.New()
	var names []string
	overlay := l.getOverlay()
	for path := range overlay {
		if filepath.Dir(path) == dir {
			names = append(names, path)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(overlay[name]))
		h.Write(overlay[name])
	}
	return latest, fmt.Sprintf("%x", h.Sum(nil))
}

// scanDir classifies one directory's files. Files the go tool ignores
// (dot/underscore names, goo-generated artifacts) are skipped; .go files
// are filtered by build constraints, .goo files by their leading
// //go:build lines (the generated file carries those, while the generated
// name hides any GOOS/GOARCH filename suffix).
func (l *PackageLoader) scanDir(dir string, mt time.Time, oh string) *packageDir {
	d := &packageDir{Dir: dir, ModTime: mt, overlayHash: oh}
	names := map[string]bool{}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				names[e.Name()] = true
			}
		}
	}
	for path := range l.getOverlay() {
		if filepath.Dir(path) == dir {
			names[filepath.Base(path)] = true
		}
	}
	var sorted []string
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	imports := map[string]bool{}
	for _, name := range sorted {
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		full := filepath.Join(dir, name)
		// A generated file left on disk is goo-managed, never user source:
		// the overlay (or a fresh lowering) already stands for it.
		if strings.HasSuffix(name, "_goo_gen.go") || strings.HasSuffix(name, "_goo_gen_test.go") {
			continue
		}
		switch {
		case strings.HasSuffix(name, ".go"):
			l.scanGoFile(d, full, name, imports)
		case strings.HasSuffix(name, ".goo"):
			l.scanGooFile(d, full, name, imports)
		}
	}
	for p := range imports {
		d.Imports = append(d.Imports, p)
	}
	sort.Strings(d.Imports)
	return d
}

// scanGoFile classifies one .go file: build constraints first, then the
// package clause and import table.
func (l *PackageLoader) scanGoFile(d *packageDir, full, name string, imports map[string]bool) {
	src, err := l.ReadFile(full)
	if err != nil {
		return
	}
	if _, inOverlay := l.getOverlay()[filepath.Clean(full)]; inOverlay {
		if !matchGoSource(name, src) {
			return
		}
	} else if match, err := build.Default.MatchFile(d.Dir, name); err == nil && !match {
		return
	}
	pkgName, fileImports := parseGoHeader(src, full)
	l.classify(d, full, name, pkgName, fileImports, imports, false)
}

// scanGooFile classifies one .goo file: leading //go:build lines first
// (evaluated like the generated file's constraints), then the package
// clause and import table from the goo parser.
func (l *PackageLoader) scanGooFile(d *packageDir, full, name string, imports map[string]bool) {
	src, err := l.ReadFile(full)
	if err != nil {
		return
	}
	if !matchGooBuildTags(src) {
		return
	}
	pkgName, fileImports := parseGooHeader(src, full)
	l.classify(d, full, name, pkgName, fileImports, imports, true)
}

// classify puts one file into the packageDir buckets by its test suffix
// and package clause. A clause that fits neither the package name nor
// name+"_test" (or files that disagree on the package name) marks the
// directory Broken, like `go list` does — but the file still lands in its
// bucket, so the checker runs go/types over it and reports the mismatch
// ("package X; expected package Y") exactly like packages.Load does.
func (l *PackageLoader) classify(d *packageDir, full, name, pkgName string, fileImports []string, imports map[string]bool, goo bool) {
	for _, p := range fileImports {
		imports[p] = true
	}
	isTest := strings.HasSuffix(strings.TrimSuffix(name, ".go"), "_test") ||
		strings.HasSuffix(strings.TrimSuffix(name, ".goo"), "_test")
	put := func(bucket *[]string) { *bucket = append(*bucket, full) }
	if !isTest {
		if pkgName != "" {
			if d.Name == "" {
				d.Name = pkgName
				d.nameFile = name
			} else if d.Name != pkgName && d.Broken == "" {
				d.Broken = fmt.Sprintf("found packages %s (%s) and %s (%s) in %s", d.Name, d.nameFile, pkgName, name, d.Dir)
			}
		}
		if goo {
			put(&d.GooFiles)
		} else {
			put(&d.GoFiles)
		}
		return
	}
	// Test file: clause decides internal vs external. With no package name
	// known yet, remember the clause and sort it out below.
	if d.Name == "" {
		if strings.HasSuffix(pkgName, "_test") {
			d.Name = strings.TrimSuffix(pkgName, "_test")
			d.XTestName = pkgName
			d.nameFile = name
		} else if pkgName != "" {
			d.Name = pkgName
			d.nameFile = name
		}
	}
	if d.Name != "" {
		switch pkgName {
		case d.Name:
			if goo {
				put(&d.GooTestFiles)
			} else {
				put(&d.GoTestFiles)
			}
			return
		case d.Name + "_test":
			d.XTestName = pkgName
			if goo {
				put(&d.GooXTestFiles)
			} else {
				put(&d.GoXTestFiles)
			}
			return
		}
	}
	// Clause fits neither the package nor its external test package.
	if pkgName != "" && d.Broken == "" {
		d.Broken = fmt.Sprintf("found packages %s (%s) and %s (%s) in %s", d.Name, d.nameFile, pkgName, name, d.Dir)
	}
	// Keep the file as an internal test file so the checker still runs
	// go/types over it (and reports the mismatch).
	if goo {
		put(&d.GooTestFiles)
	} else {
		put(&d.GoTestFiles)
	}
}

// parseGoHeader reads a .go file's package clause and imports without a
// full parse. On failure it falls back to a line scan for the package
// clause and reports no imports.
func parseGoHeader(src []byte, name string) (string, []string) {
	fset := token.NewFileSet()
	// ImportsOnly parses the package clause and the imports, then stops.
	// (PackageClauseOnly would stop before the imports.)
	f, err := parser.ParseFile(fset, name, src, parser.ImportsOnly)
	if err == nil && f != nil {
		return f.Name.Name, importPaths(f.Imports)
	}
	return scanPackageClause(string(src)), nil
}

// parseGooHeader reads a .goo file's package clause and imports with the
// goo parser. On failure it falls back to a line scan for the package
// clause and reports no imports.
func parseGooHeader(src []byte, name string) (string, []string) {
	fset := token.NewFileSet()
	f, _, err := syntax.Parse(fset, name, src)
	if err == nil && f != nil {
		return f.Name.Name, importPaths(f.Imports)
	}
	return scanPackageClause(string(src)), nil
}

func importPaths(specs []*ast.ImportSpec) []string {
	var out []string
	for _, im := range specs {
		if p, err := strconv.Unquote(im.Path.Value); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// scanPackageClause finds the first `package <name>` line outside comments
// and strings; a fallback for files too broken to parse.
func scanPackageClause(src string) string {
	for _, line := range strings.Split(src, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "/*") {
			continue
		}
		if strings.HasPrefix(line, "package ") {
			if fields := strings.Fields(strings.TrimPrefix(line, "package ")); len(fields) > 0 {
				return fields[0]
			}
		}
		return ""
	}
	return ""
}

// readModulePath reads the module line of a go.mod file.
func readModulePath(goModPath string) (string, bool) {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "module "))
			if rest == "" {
				return "", false
			}
			return strings.Fields(rest)[0], true
		}
	}
	return "", false
}

// goListDirs asks `go list` for several import paths' directories in one
// invocation. Missing paths map to "". No network, no toolchain download.
func goListDirs(importPaths []string, dir string) map[string]string {
	out := map[string]string{}
	for _, p := range importPaths {
		out[p] = ""
	}
	if _, err := exec.LookPath("go"); err != nil {
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := append([]string{"list", "-e", "-f", "{{.ImportPath}}\t{{.Dir}}"}, importPaths...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return out
	}
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		if d := strings.TrimSpace(parts[1]); d != "" {
			out[strings.TrimSpace(parts[0])] = d
		}
	}
	return out
}

func isWithinDir(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// sameDir reports whether two directory paths name the same directory
// (after cleaning; no symlink resolution, matching isWithinDir).
func sameDir(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}

// matchGooBuildTags evaluates the leading //go:build lines of a .goo
// source (the generated file carries them, so `go list` applies them).
// A file with no build lines, or with satisfied constraints, is included.
func matchGooBuildTags(src []byte) bool {
	exprs := leadingBuildExprs(string(src))
	for _, e := range exprs {
		if !e.Eval(matchBuildTag) {
			return false
		}
	}
	return true
}

// leadingBuildExprs collects the //go:build (or legacy // +build)
// constraint lines at the top of a file, before the package clause.
func leadingBuildExprs(src string) []constraint.Expr {
	var out []constraint.Expr
	var plusBuild []string
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "//go:build ") {
			if e, err := constraint.Parse(trimmed); err == nil {
				out = append(out, e)
			}
			continue
		}
		if strings.HasPrefix(trimmed, "// +build ") {
			plusBuild = append(plusBuild, strings.TrimSpace(strings.TrimPrefix(trimmed, "// +build ")))
			continue
		}
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		break
	}
	if len(out) == 0 && len(plusBuild) > 0 {
		if e, err := constraint.Parse("//go:build " + plusBuildToGoBuild(plusBuild)); err == nil {
			out = append(out, e)
		}
	}
	return out
}

// plusBuildToGoBuild translates legacy // +build lines into a //go:build
// expression: space-separated terms are OR, commas inside a term are AND,
// multiple lines are AND.
func plusBuildToGoBuild(lines []string) string {
	var groups []string
	for _, line := range lines {
		var terms []string
		for _, term := range strings.Fields(line) {
			parts := strings.Split(term, ",")
			if len(parts) == 1 {
				terms = append(terms, parts[0])
				continue
			}
			terms = append(terms, "("+strings.Join(parts, " && ")+")")
		}
		groups = append(groups, "("+strings.Join(terms, " || ")+")")
	}
	return strings.Join(groups, " && ")
}

// matchGoSource evaluates build constraints for a .go file from its name
// and contents (used when the contents come from the overlay, so
// build.Context.MatchFile cannot read them from disk).
func matchGoSource(name string, src []byte) bool {
	if !goodGoOSArchFile(name) {
		return false
	}
	for _, e := range leadingBuildExprs(string(src)) {
		if !e.Eval(matchBuildTag) {
			return false
		}
	}
	return true
}

// goodGoOSArchFile mirrors go/build's filename GOOS/GOARCH suffix rule.
func goodGoOSArchFile(name string) bool {
	base := name
	if i := strings.LastIndex(base, "."); i >= 0 {
		base = base[:i]
	}
	i := strings.Index(base, "_")
	if i < 0 {
		return true
	}
	parts := strings.Split(base[i:], "_")
	if n := len(parts); n > 0 && parts[n-1] == "test" {
		parts = parts[:n-1]
	}
	n := len(parts)
	if n >= 2 && knownGOOS[parts[n-2]] && knownGOARCH[parts[n-1]] {
		return matchBuildTag(parts[n-1]) && matchBuildTag(parts[n-2])
	}
	if n >= 1 && (knownGOOS[parts[n-1]] || knownGOARCH[parts[n-1]]) {
		return matchBuildTag(parts[n-1])
	}
	return true
}

var knownGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "netbsd": true, "openbsd": true,
	"plan9": true, "solaris": true, "wasip1": true, "windows": true,
}

var knownGOARCH = map[string]bool{
	"386": true, "amd64": true, "arm": true, "arm64": true,
	"loong64": true, "mips": true, "mipsle": true, "mips64": true,
	"mips64le": true, "ppc64": true, "ppc64le": true, "riscv64": true,
	"s390x": true, "sparc64": true, "wasm": true,
}

// matchBuildTag reports whether a build tag is satisfied in this build
// context, mirroring go/build's matchTag for the common tags.
func matchBuildTag(tag string) bool {
	switch {
	case tag == runtime.GOOS || tag == runtime.GOARCH:
		return true
	case tag == "cgo":
		return build.Default.CgoEnabled
	case tag == "gc":
		return true
	case tag == "unix":
		return runtime.GOOS != "windows"
	case strings.HasPrefix(tag, "go1."):
		if minor, err := strconv.Atoi(strings.TrimPrefix(tag, "go1.")); err == nil {
			return minor <= goMinorVersion()
		}
		return false
	default:
		for _, t := range build.Default.BuildTags {
			if t == tag {
				return true
			}
		}
		return false
	}
}

func goMinorVersion() int {
	v := runtime.Version() // "go1.27.4"
	v = strings.TrimPrefix(v, "go")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) >= 2 {
		if minor, err := strconv.Atoi(parts[1]); err == nil {
			return minor
		}
	}
	return 0
}
