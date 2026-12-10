// Direct type checking for .goo: lower to Go AST in memory and run
// go/types on it, without packages.Load / go list.
//
// This is route A of the LSP rewrite: the ParseFile hook in AnalyzeContext
// already proved that a lowered AST can be checked by go/types; this file
// replaces the packages.Load call with a small package loader (loader.go)
// plus a recursive importer, and reproduces AnalyzeContext's fixed-point
// loop and result summary so the two paths are interchangeable.
//
// Package shapes mirror what packages.Load returns with Tests: true:
//   - base: the package's non-test files.
//   - augmented: non-test files plus internal _test files (only when the
//     package has internal test files; otherwise the base stands in).
//   - external test: the package's _test files in package foo_test.
//   - test main: a synthesized `package main` importing the tested package,
//     its external test package, os, reflect, testing and
//     testing/internal/testdeps (the same import list `go test` generates).
//
// A non-test importer sees the base variant; a test variant of package P
// importing P sees the augmented variant, exactly like go/packages.
//
// Known gaps vs packages.Load (see the report), pinned by the round-2
// contrast tests in native_round2_test.go:
//   - cgo packages are checked with FakeImportC, so C types degrade to
//     invalid instead of the cgo-generated declarations, and the
//     cgo-generated scope entries (_Ctype_*, _Cgo_*) are absent.
//   - import cycles report "could not import X (import cycle not
//     allowed)" at the import that closes the cycle in check order,
//     where packages.Load reports "could not import Y (import cycle:
//     [stack])" at the import go/packages' DFS blames, plus a ListError.
//   - packages.Load also reports an aggregated `go list -export`
//     ListError ("-: # pkg" plus the same type errors at generated
//     positions) for ill-typed packages; the native path reports only
//     the individual type errors at .goo positions.
//   - a NoPos type error (synthetic lowered node) falls back to the
//     package clause of the first file here, where packages.Load
//     reports it positionless ("-: msg").
//   - a cross-module .goo dependency's symbols are visible in the
//     native dep scope (local replace targets are checked as local
//     packages) but invisible to callers in both paths, because
//     lowering does not rewrite selectors for external packages.
// A main package imported from another directory IS rejected here, like
// `go list` ("import %q is a program, not an importable package"); the
// same-directory import (external test package, test main) stays
// allowed, like go list.
package compiler

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// variantKind is which test variant of a package a nativePackage is.
type variantKind string

const (
	variantBase      variantKind = "base"
	variantAugmented variantKind = "augmented"
	variantExternal  variantKind = "external"
	variantTestMain  variantKind = "testmain"
)

// nativePackage is one checked package variant, in the shape
// AnalyzeContext's summary loop consumes from packages.Package.
type nativePackage struct {
	path    string // import path (augmented shares the base path)
	pkg     *types.Package
	info    *types.Info
	syntax  []*ast.File
	imports map[string]*types.Package
	errors  []error
	variant variantKind
}

// nativeChecker type-checks one round: one token.FileSet for every file,
// a recursive importer, and per-round memoization of local packages.
// External packages are cached on the loader across rounds.
type nativeChecker struct {
	loader *PackageLoader
	engine *Engine
	ctx    context.Context
	fset   *token.FileSet
	byAST  map[*ast.File]*File

	moduleDirs map[string]string // import path -> directory (module packages)

	byVariant map[string]*nativePackage
	checking  map[string]bool
}

func newNativeChecker(loader *PackageLoader, engine *Engine, ctx context.Context) *nativeChecker {
	c := &nativeChecker{
		loader: loader, engine: engine, ctx: ctx,
		fset: token.NewFileSet(), byAST: map[*ast.File]*File{},
		moduleDirs: map[string]string{},
		byVariant:  map[string]*nativePackage{},
		checking:   map[string]bool{},
	}
	for _, dir := range loader.PackageDirs() {
		if p := loader.ImportPath(dir); p != "" {
			c.moduleDirs[p] = dir
		}
	}
	return c
}

// AnalyzeNative runs the same fixed-point loop as AnalyzeContext, but the
// per-round type information comes from direct go/types checking instead
// of packages.Load. The default path (AnalyzeContext) is untouched; this
// is a separate entry point for the native LSP backend.
func (e *Engine) AnalyzeNative(ctx context.Context, dir string, base map[string][]byte) (*Result, error) {
	loader, err := NewPackageLoader(dir, base)
	if err != nil {
		return nil, err
	}
	return e.analyzeNative(ctx, loader)
}

// AnalyzeNativeWithLoader is AnalyzeNative over a caller-owned loader.
// The loader's caches (checked external packages, go list resolutions,
// directory scans) survive across calls, so a long-lived caller such as
// the LSP pays the fmt type-check once instead of once per analysis.
// The caller swaps the per-round overlay in with SetOverlay before
// calling; the loader itself is safe for concurrent use.
func (e *Engine) AnalyzeNativeWithLoader(ctx context.Context, loader *PackageLoader) (*Result, error) {
	return e.analyzeNative(ctx, loader)
}

func (e *Engine) analyzeNative(ctx context.Context, loader *PackageLoader) (*Result, error) {
	var final *Result
	previous := ""
	for round := 0; round < 6; round++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e.Round = round
		out := &Result{Files: map[string]*Output{}}
		for _, in := range e.Inputs {
			f, err := e.Parse(token.NewFileSet(), in)
			if err != nil {
				out.Errors = append(out.Errors, err)
			}
			if f == nil {
				continue
			}
			f.Lower()
			gen, err := f.Print()
			if err != nil {
				return nil, err
			}
			name := GeneratedName(in.Name)
			out.Files[name] = &Output{in.Name, gen, f}
			out.Errors = append(out.Errors, f.Errors...)
		}
		checker := newNativeChecker(loader, e, ctx)
		pkgs, err := checker.checkAll()
		if err != nil {
			return nil, err
		}
		checker.summarize(out, pkgs)
		fingerprint := ""
		names := make([]string, 0, len(out.Files))
		for name := range out.Files {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fingerprint += name + out.Files[name].Generated
		}
		stable := round >= 1 && fingerprint == previous
		previous = fingerprint
		if round == 5 || stable {
			for _, pkg := range pkgs {
				out.Errors = append(out.Errors, pkg.errors...)
			}
		}
		final = out
		if stable {
			break
		}
	}
	// Validate default expressions in declaration scope, never at the caller.
	for _, function := range e.Functions {
		for _, field := range function.Decl.Type.Params.List {
			value, named := function.File.Ext.Named[field]
			if !named || value == nil {
				continue
			}
			if id, ok := value.(*ast.Ident); ok && id.Name == "nil" {
				continue
			}
			if e.Defaults[function.File.exprKey(value)] == "" {
				final.Errors = append(final.Errors, fmt.Errorf("%s: default value must be a constant expression or nil", function.File.Fset.Position(value.Pos())))
			}
		}
	}
	return final, nil
}

// checkAll checks every module package in canonical order: all base
// variants first, then augmented, external test, and test main variants.
// Base writes land before augmented writes, so the summary's
// last-write-wins matches packages.Load's order.
func (c *nativeChecker) checkAll() ([]*nativePackage, error) {
	type dirInfo struct {
		dir, path string
		pd        *packageDir
	}
	var infos []dirInfo
	var roots []*nativePackage
	for _, dir := range c.loader.PackageDirs() {
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		pd := c.loader.Dir(dir)
		path := c.loader.ImportPath(dir)
		if path == "" {
			continue
		}
		if len(pd.GoFiles)+len(pd.GooFiles)+len(pd.GoTestFiles)+len(pd.GooTestFiles)+len(pd.GoXTestFiles)+len(pd.GooXTestFiles) == 0 {
			continue
		}
		infos = append(infos, dirInfo{dir, path, pd})
	}
	// Warm the `go list` cache for every import of every module package in
	// one batched call, so the per-package checks below do not each spawn
	// their own `go list` for the same paths.
	var pds []*packageDir
	for _, in := range infos {
		pds = append(pds, in.pd)
	}
	c.warmup(pds)
	for _, in := range infos {
		if np, err := c.checkLocal(in.dir, in.path, variantBase); err == nil && np != nil {
			roots = append(roots, np)
		}
	}
	for _, in := range infos {
		if len(in.pd.GoTestFiles)+len(in.pd.GooTestFiles) == 0 {
			continue
		}
		if np, err := c.checkLocal(in.dir, in.path, variantAugmented); err == nil && np != nil {
			roots = append(roots, np)
		}
	}
	for _, in := range infos {
		if len(in.pd.GoXTestFiles)+len(in.pd.GooXTestFiles) == 0 {
			continue
		}
		if np, err := c.checkLocal(in.dir, in.path+"_test", variantExternal); err == nil && np != nil {
			roots = append(roots, np)
		}
	}
	for _, in := range infos {
		if len(in.pd.GoTestFiles)+len(in.pd.GooTestFiles)+len(in.pd.GoXTestFiles)+len(in.pd.GooXTestFiles) == 0 {
			continue
		}
		if np, err := c.checkTestMain(in.dir, in.path, in.pd); err == nil && np != nil {
			roots = append(roots, np)
		}
	}
	return roots, nil
}

// warmup resolves every import of every module package in one batched
// `go list` call, so the per-package checks do not each spawn their own.
func (c *nativeChecker) warmup(dirs []*packageDir) {
	seen := map[string]bool{}
	var paths []string
	for _, pd := range dirs {
		for _, p := range pd.Imports {
			if !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}
	if len(paths) > 0 {
		c.loader.ResolveMany(paths, c.loader.Root())
	}
}

// checkLocal checks one variant of a module package, recursing through the
// importer for its dependencies. Results are memoized per round.
func (c *nativeChecker) checkLocal(dir, path string, variant variantKind) (*nativePackage, error) {
	pd := c.loader.Dir(dir)
	// Without internal test files the augmented variant is the base.
	if variant == variantAugmented && len(pd.GoTestFiles)+len(pd.GooTestFiles) == 0 {
		return c.checkLocal(dir, path, variantBase)
	}
	key := string(variant) + "|" + path
	if np, ok := c.byVariant[key]; ok {
		return np, nil
	}
	if c.checking[key] {
		return nil, fmt.Errorf("import cycle not allowed")
	}
	var files []string
	var testOf string
	switch variant {
	case variantBase:
		files = append(append([]string{}, pd.GoFiles...), pd.GooFiles...)
	case variantAugmented:
		files = append(append(append(append([]string{}, pd.GoFiles...), pd.GooFiles...), pd.GoTestFiles...), pd.GooTestFiles...)
	case variantExternal:
		files = append(append([]string{}, pd.GoXTestFiles...), pd.GooXTestFiles...)
		testOf = strings.TrimSuffix(path, "_test")
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no Go files in %s", dir)
	}
	c.checking[key] = true
	defer delete(c.checking, key)
	np, err := c.checkFiles(dir, path, variant, testOf, files)
	if err != nil {
		return nil, err
	}
	// A directory whose files disagree on the package name is still
	// checked (go/types reports "package X; expected package Y"); the
	// `go list` error is attached to the base variant, like packages.Load.
	if pd.Broken != "" && variant == variantBase {
		np.errors = append(np.errors, fmt.Errorf("-: %s", pd.Broken))
	}
	c.byVariant[key] = np
	return np, nil
}

// checkFiles parses (and lowers) one package's files and runs
// types.Config.Check on them.
func (c *nativeChecker) checkFiles(dir, path string, variant variantKind, testOf string, files []string) (*nativePackage, error) {
	// Order files the way `go list` orders CompiledGoFiles (alphabetical
	// by the name it sees: the generated name for .goo files). The order
	// decides which package name go/types treats as expected when files
	// disagree, and the order type errors are reported in.
	sort.Slice(files, func(i, j int) bool { return goListName(files[i]) < goListName(files[j]) })
	var astFiles []*ast.File
	var errs []error
	var firstPos token.Pos
	for _, name := range files {
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		src, err := c.loader.ReadFile(name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var f *File
		if strings.HasSuffix(name, ".goo") {
			f, err = c.parseGoo(name, src, dir)
		} else {
			f, err = c.parseGo(name, src)
		}
		if err != nil {
			errs = append(errs, err)
		}
		if f == nil {
			continue
		}
		if firstPos == token.NoPos {
			firstPos = f.AST.Package
		}
		astFiles = append(astFiles, f.AST)
	}
	if len(astFiles) == 0 {
		np := &nativePackage{path: path, variant: variant, imports: map[string]*types.Package{}, errors: errs}
		return np, nil
	}
	// Warm the `go list` cache for the package's direct imports in one call.
	var importPaths []string
	seen := map[string]bool{}
	for _, a := range astFiles {
		for _, im := range a.Imports {
			if p, err := strconv.Unquote(im.Path.Value); err == nil && !seen[p] {
				seen[p] = true
				importPaths = append(importPaths, p)
			}
		}
	}
	c.loader.ResolveMany(importPaths, dir)
	imp := &nativeImporter{checker: c, testOf: testOf, fromDir: dir}
	info := newNativeTypesInfo()
	conf := &types.Config{
		Importer:         imp,
		FakeImportC:      true,
		Sizes:            types.SizesFor("gc", runtime.GOARCH),
		GoVersion:        c.loader.GoVersion(),
		IgnoreFuncBodies: false,
		Error: func(err error) {
			errs = append(errs, c.formatError(err, firstPos))
		},
	}
	pkg, _ := conf.Check(path, c.fset, astFiles, info)
	imports := map[string]*types.Package{}
	for _, p := range importPaths {
		if p == "C" || p == "unsafe" {
			continue
		}
		if resolved, ok := imp.resolved[p]; ok && resolved != nil {
			imports[p] = resolved
		}
	}
	return &nativePackage{path: path, pkg: pkg, info: info, syntax: astFiles, imports: imports, errors: errs, variant: variant}, nil
}

// parseGoo parses and lowers one .goo file with the checker's FileSet.
// Files already known to the engine reuse their input (source and package
// path); others are read from the loader and get a computed package path.
func (c *nativeChecker) parseGoo(name string, src []byte, dir string) (*File, error) {
	in, ok := c.engine.Inputs[filepath.Clean(name)]
	if !ok {
		in = Input{Name: name, Source: string(src), PackagePath: c.loader.ImportPath(dir)}
		if c.engine.Public[in.PackagePath] == nil {
			c.engine.Public[in.PackagePath] = map[string]string{}
		}
	}
	f, err := c.engine.Parse(c.fset, in)
	if f == nil {
		return nil, err
	}
	f.Lower()
	c.byAST[f.AST] = f
	return f, err
}

// parseGo parses one in-module .go file with the goo parser (no lowering),
// exactly like AnalyzeContext's ParseFile hook does.
func (c *nativeChecker) parseGo(name string, src []byte) (*File, error) {
	f, err := c.engine.Parse(c.fset, Input{Name: name, Source: string(src)})
	if f == nil {
		return nil, err
	}
	c.byAST[f.AST] = f
	return f, err
}

// checkTestMain synthesizes the `package main` test binary package for a
// package with test files, mirroring the import list `go test` generates.
// The file itself is blank imports only: nothing consumes this package's
// scope, only its import paths (Engine.Imported) matter.
func (c *nativeChecker) checkTestMain(dir, path string, pd *packageDir) (*nativePackage, error) {
	testPath := path + ".test"
	key := string(variantTestMain) + "|" + testPath
	if np, ok := c.byVariant[key]; ok {
		return np, nil
	}
	if c.checking[key] {
		return nil, fmt.Errorf("import cycle not allowed")
	}
	var buf bytes.Buffer
	buf.WriteString("package main\n\nimport (\n")
	for _, p := range []string{"os", "reflect", "testing", "testing/internal/testdeps", path} {
		fmt.Fprintf(&buf, "\t_ %q\n", p)
	}
	if len(pd.GoXTestFiles)+len(pd.GooXTestFiles) > 0 {
		fmt.Fprintf(&buf, "\t_ %q\n", path+"_test")
	}
	buf.WriteString(")\n")
	f, err := parser.ParseFile(c.fset, filepath.Join(dir, "_testmain.go"), buf.Bytes(), parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	c.checking[key] = true
	defer delete(c.checking, key)
	imp := &nativeImporter{checker: c, testOf: path, fromDir: dir}
	var errs []error
	info := newNativeTypesInfo()
	conf := &types.Config{
		Importer:         imp,
		FakeImportC:      true,
		Sizes:            types.SizesFor("gc", runtime.GOARCH),
		GoVersion:        c.loader.GoVersion(),
		IgnoreFuncBodies: false,
		Error: func(err error) {
			errs = append(errs, c.formatError(err, f.Package))
		},
	}
	pkg, _ := conf.Check(testPath, c.fset, []*ast.File{f}, info)
	imports := map[string]*types.Package{}
	for _, im := range f.Imports {
		if p, err := strconv.Unquote(im.Path.Value); err == nil {
			if resolved, ok := imp.resolved[p]; ok && resolved != nil {
				imports[p] = resolved
			}
		}
	}
	np := &nativePackage{path: testPath, pkg: pkg, info: info, syntax: []*ast.File{f}, imports: imports, errors: errs, variant: variantTestMain}
	c.byVariant[key] = np
	return np, nil
}

// checkExternal type-checks a dependency outside the module (standard
// library, module cache, vendor, replace target) from its sources, with
// the loader's incremental cache. Only non-test .go files are checked;
// no type info is kept (only the *types.Package is needed).
func (c *nativeChecker) checkExternal(path, fromDir string) (*types.Package, error) {
	dir := c.loader.Resolve(path, fromDir)
	if dir == "" {
		return nil, fmt.Errorf("could not import %s (no directory found)", path)
	}
	if isWithinDir(dir, c.loader.Root()) {
		// A replace directive pointing back into the module: a local package.
		return c.checkLocalPackage(path, dir)
	}
	pd := c.loader.Dir(dir)
	if pd.Broken != "" {
		return nil, fmt.Errorf("%s", pd.Broken)
	}
	if len(pd.GoFiles) == 0 {
		return nil, fmt.Errorf("no Go files in %s", dir)
	}
	if pkg, ok := c.loader.GetCheckedExternal(path, dir, pd.ModTime, pd.GoFiles); ok {
		return pkg, nil
	}
	var astFiles []*ast.File
	for _, name := range pd.GoFiles {
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		src, err := c.loader.ReadFile(name)
		if err != nil {
			continue
		}
		f, err := parser.ParseFile(c.fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			// A single unparsable file must not fail the whole package:
			// go/types reports the file's absence as an import error
			// upstream, and the file is skipped here.
			continue
		}
		astFiles = append(astFiles, f)
	}
	if len(astFiles) == 0 {
		return nil, fmt.Errorf("no Go files in %s", dir)
	}
	// Batch-resolve the package's direct imports in one `go list` call.
	var importPaths []string
	seen := map[string]bool{}
	for _, a := range astFiles {
		for _, im := range a.Imports {
			if p, err := strconv.Unquote(im.Path.Value); err == nil && !seen[p] {
				seen[p] = true
				importPaths = append(importPaths, p)
			}
		}
	}
	c.loader.ResolveMany(importPaths, dir)
	imp := &nativeImporter{checker: c, fromDir: dir}
	// External packages only contribute their exported API (signatures,
	// types) to completion, hover and signature help; their function
	// bodies are never needed and their type errors are discarded
	// below. Skipping bodies keeps the first `fmt.` completion from
	// re-type-checking every body in fmt and its transitive deps.
	conf := &types.Config{
		Importer:         imp,
		FakeImportC:      true,
		Sizes:            types.SizesFor("gc", runtime.GOARCH),
		GoVersion:        c.loader.GoVersion(),
		IgnoreFuncBodies: true,
		Error:            func(error) {},
	}
	pkg, _ := conf.Check(path, c.fset, astFiles, nil)
	if pkg == nil {
		return nil, fmt.Errorf("could not import %s", path)
	}
	c.loader.SetCheckedExternal(path, pkg, dir, pd.ModTime, pd.GoFiles)
	return pkg, nil
}

// checkLocalPackage resolves an in-module import path to its local
// variant (base, or augmented when the importer is a test variant of it).
func (c *nativeChecker) checkLocalPackage(path, dir string) (*types.Package, error) {
	np, err := c.checkLocal(dir, path, variantBase)
	if err != nil {
		return nil, err
	}
	if np == nil || np.pkg == nil {
		return nil, fmt.Errorf("could not import %s", path)
	}
	return np.pkg, nil
}

// goListName is the file name `go list` sees for a package file: the
// generated name for .goo files, the real name for .go files.
func goListName(name string) string {
	if strings.HasSuffix(name, ".goo") {
		return GeneratedName(name)
	}
	return name
}

// nativeImporter resolves imports for one package being checked. testOf
// is the tested package path when the importer belongs to a test variant
// of it (external test package or test main), "" otherwise.
type nativeImporter struct {
	checker *nativeChecker
	testOf  string
	fromDir string
	// resolved records every successfully imported package by path, so
	// the checked package can report its import map.
	resolved map[string]*types.Package
}

func (imp *nativeImporter) Import(path string) (*types.Package, error) {
	if imp.resolved == nil {
		imp.resolved = map[string]*types.Package{}
	}
	if pkg, ok := imp.resolved[path]; ok {
		return pkg, nil
	}
	if path == "unsafe" {
		imp.resolved[path] = types.Unsafe
		return types.Unsafe, nil
	}
	if imp.testOf != "" && path == imp.testOf+"_test" {
		// The external test package lives in the tested package's directory.
		dir := imp.checker.moduleDirs[imp.testOf]
		if dir == "" {
			return nil, fmt.Errorf("could not import %s", path)
		}
		np, err := imp.checker.checkLocal(dir, path, variantExternal)
		if err != nil {
			return nil, err
		}
		if np == nil || np.pkg == nil {
			return nil, fmt.Errorf("could not import %s", path)
		}
		imp.resolved[path] = np.pkg
		return np.pkg, nil
	}
	dir := imp.checker.loader.Resolve(path, imp.fromDir)
	if dir == "" {
		return nil, fmt.Errorf("could not import %s", path)
	}
	// A main package is not importable from another directory, mirroring
	// `go list` ("import %q is a program, not an importable package").
	// The same directory is exempt, exactly like go list's
	// parent.Dir != p.Dir rule: the external test package and the test
	// main both import the tested package from its own directory.
	if imp.checker.loader.Dir(dir).Name == "main" && !sameDir(dir, imp.fromDir) {
		return nil, fmt.Errorf("import %q is a program, not an importable package", path)
	}
	if isWithinDir(dir, imp.checker.loader.Root()) {
		variant := variantBase
		if imp.testOf == path {
			variant = variantAugmented
		}
		np, err := imp.checker.checkLocal(dir, path, variant)
		if err != nil {
			return nil, err
		}
		if np == nil || np.pkg == nil {
			return nil, fmt.Errorf("could not import %s", path)
		}
		imp.resolved[path] = np.pkg
		return np.pkg, nil
	}
	pkg, err := imp.checker.checkExternal(path, imp.fromDir)
	if err != nil {
		return nil, err
	}
	imp.resolved[path] = pkg
	return pkg, nil
}

// formatError renders a go/types error at its lowered-AST position. Most
// lowered nodes keep their original (.goo) position, so the error already
// points at the right place. A synthetic node carries NoPos, which has no
// offset to map from: those errors fall back to the package clause of the
// first file, i.e. the file the error belongs to. (Pinpointing the
// nearest original node for a NoPos error needs provenance recorded at
// lowering time, which lowering does not keep today.)
func (c *nativeChecker) formatError(err error, fallback token.Pos) error {
	if terr, ok := err.(types.Error); ok {
		if terr.Pos.IsValid() {
			return fmt.Errorf("%s: %s", c.fset.Position(terr.Pos), terr.Msg)
		}
		if fallback.IsValid() {
			return fmt.Errorf("%s: %s", c.fset.Position(fallback), terr.Msg)
		}
		return fmt.Errorf("%s", terr.Msg)
	}
	return err
}

// summarize writes the checked packages back into the engine, mirroring
// AnalyzeContext's summary loop exactly: File.Info/File.Package per file,
// Engine.Types/Objects/Signatures/Imported/Defaults.
func (c *nativeChecker) summarize(out *Result, pkgs []*nativePackage) {
	e := c.engine
	nextTypes := map[string]types.Type{}
	nextObjects := map[string]types.Object{}
	nextSigs := map[string]*Signature{}
	for _, pkg := range pkgs {
		if pkg.pkg != nil {
			e.Imported[pkg.path] = pkg.pkg
		}
		for path, p := range pkg.imports {
			if p != nil {
				e.Imported[path] = p
			}
		}
		for _, a := range pkg.syntax {
			f := c.byAST[a]
			if f == nil {
				continue
			}
			info := pkg.info
			f.Info = info
			f.Package = pkg.pkg
			if strings.HasSuffix(f.Name, ".go") {
				f.PackagePath = pkg.path
			}
			if strings.HasSuffix(f.Name, ".go") {
				e.CheckedFiles[filepath.Clean(f.Name)] = f
			}
			if printed := out.Files[GeneratedName(f.Name)]; printed != nil {
				f.Info = info
				f.Package = pkg.pkg
				printed.File = f
			}
			if info == nil {
				continue
			}
			for field, value := range f.Ext.Named {
				if value == nil {
					continue
				}
				var b bytes.Buffer
				printer.Fprint(&b, f.Fset, value)
				tv, err := types.Eval(f.Fset, pkg.pkg, field.Pos(), b.String())
				if err == nil && tv.Value != nil {
					e.Defaults[nativeExprKey(f, value)] = constantSourceNative(tv.Value)
				}
			}
			for _, x := range f.Original {
				if t := info.TypeOf(x); t != nil {
					nextTypes[nativeExprKey(f, x)] = t
				}
				if id, ok := x.(*ast.Ident); ok {
					obj := info.ObjectOf(id)
					if obj != nil {
						nextObjects[nativeFileKey(f, id.Pos())] = obj
					}
				}
				if call, ok := x.(*ast.CallExpr); ok {
					var sig *types.Signature
					if t := instantiatedTypeNative(info, call.Fun); t != nil {
						sig, _ = t.(*types.Signature)
					}
					if sig != nil {
						model := &Signature{Results: sig.Results(), Variadic: sig.Variadic(), TypeParams: sig.TypeParams()}
						for v := range sig.Params().Variables() {
							model.Params = append(model.Params, Param{Name: v.Name(), Type: v.Type()})
						}
						nextSigs[nativeExprKey(f, call)] = model
						nextTypes[nativeExprKey(f, call.Fun)] = sig
					}
				}
			}
			for key, x := range f.Captures {
				if t := info.TypeOf(x); t != nil {
					nextTypes[key] = t
				}
			}
		}
	}
	e.Types = nextTypes
	e.Objects = nextObjects
	e.Signatures = nextSigs
}

func newNativeTypesInfo() *types.Info {
	return &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Implicits:  map[ast.Node]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Scopes:     map[ast.Node]*types.Scope{},
		Instances:  map[*ast.Ident]types.Instance{},
	}
}

// The three helpers below duplicate the tiny pure helpers from analyze.go
// / model.go (same computation) so this file does not need new exports
// from them.
func nativeFileKey(f *File, pos token.Pos) string {
	return f.Name + ":" + strconv.Itoa(f.Token.Offset(pos))
}

func nativeExprKey(f *File, x ast.Expr) string {
	return nativeFileKey(f, x.Pos()) + ":" + reflect.TypeOf(x).String()
}

func instantiatedTypeNative(info *types.Info, x ast.Expr) types.Type {
	if id, ok := x.(*ast.Ident); ok {
		if instance, yes := info.Instances[id]; yes {
			return instance.Type
		}
	}
	if sel, ok := x.(*ast.SelectorExpr); ok {
		if instance, yes := info.Instances[sel.Sel]; yes {
			return instance.Type
		}
	}
	return info.TypeOf(x)
}

func constantSourceNative(v constant.Value) string {
	switch v.Kind() {
	case constant.Float:
		s := v.ExactString()
		if parts := strings.Split(s, "/"); len(parts) == 2 {
			return "(" + parts[0] + ".0/" + parts[1] + ".0)"
		}
		return s + ".0"
	case constant.Complex:
		return "(" + constantSourceNative(constant.Real(v)) + "+(" + constantSourceNative(constant.Imag(v)) + " * 1i))"
	}
	return v.ExactString()
}
