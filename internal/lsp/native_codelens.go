package lsp

// Code lenses: a references count above top-level functions, methods
// and types (clicking opens the references view through the
// extension's goo.showReferences command), and a run lens above
// test/benchmark/example/fuzz functions in _test.goo files (the
// extension runs `goo test` in a terminal). Mirrors gopls' default
// lenses; debug lenses are left out (no debug adapter for .goo).

import (
	"fmt"
	"go/ast"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"goo/internal/sourcemap"
)

func init() {
	registerNative("textDocument/codeLens", nativeCodeLens)
}

func nativeCodeLens(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	f := s.completionFile(uri)
	if f == nil || f.AST == nil || f.Token == nil || f.Engine == nil {
		return false, nil
	}
	idx := s.refIndex()
	isTestFile := strings.HasSuffix(Path(uri), "_test.goo")
	dir := filepath.Dir(Path(uri))
	lenses := []any{}

	nameRange := func(id *ast.Ident) (sourcemap.Range, string, bool) {
		off, ok := fileOffset(f.Token, id.Pos())
		if !ok {
			return sourcemap.Range{}, "", false
		}
		name, ok := sourceIdentAt(f.Source, off)
		if !ok {
			return sourcemap.Range{}, "", false
		}
		return sourcemap.Range{Start: sourcemap.At(f.Source, off), End: sourcemap.At(f.Source, off+len(name))}, name, true
	}
	objectOf := func(id *ast.Ident) (objKey string, ok bool) {
		off, ok := fileOffset(f.Token, id.Pos())
		if !ok {
			return "", false
		}
		return f.Name + ":" + strconv.Itoa(off), true
	}
	referencesLens := func(id *ast.Ident) {
		rng, _, ok := nameRange(id)
		if !ok {
			return
		}
		key, ok := objectOf(id)
		if !ok {
			return
		}
		target := f.Engine.Objects[key]
		if target == nil {
			return
		}
		target = originFunc(target)
		locs := []any{}
		occs := append(append([]refOcc{}, idx.byObj[target]...), idx.goByObj[target]...)
		sort.Slice(occs, func(i, j int) bool {
			if occs[i].uri != occs[j].uri {
				return occs[i].uri < occs[j].uri
			}
			a, b := occs[i].rng.Start, occs[j].rng.Start
			return a.Line < b.Line || a.Line == b.Line && a.Character < b.Character
		})
		for _, o := range occs {
			if o.decl {
				continue
			}
			locs = append(locs, map[string]any{"uri": o.uri, "range": o.rng})
		}
		title := fmt.Sprintf("%d references", len(locs))
		if len(locs) == 1 {
			title = "1 reference"
		} else if len(locs) == 0 {
			title = "no references"
		}
		lenses = append(lenses, map[string]any{
			"range": rng,
			"command": map[string]any{
				"title":     title,
				"command":   "goo.showReferences",
				"arguments": []any{uri, rng.Start, locs},
			},
		})
	}

	for _, decl := range f.AST.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			rng, name, ok := nameRange(d.Name)
			if !ok {
				continue
			}
			if isTestFile && d.Recv == nil {
				if args, title, isTest := testRunArgs(name); isTest {
					lenses = append(lenses, map[string]any{
						"range": rng,
						"command": map[string]any{
							"title":     title,
							"command":   "goo.runTest",
							"arguments": []any{dir, args},
						},
					})
					continue
				}
			}
			if d.Recv == nil && (name == "main" || name == "init") {
				continue
			}
			referencesLens(d.Name)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					referencesLens(ts.Name)
				}
			}
		}
	}
	return true, s.replyResult(m, lenses)
}

// testRunArgs returns the `goo test` arguments and lens title for a
// test-like function name, or isTest=false for ordinary functions.
func testRunArgs(name string) (args []string, title string, isTest bool) {
	switch {
	case strings.HasPrefix(name, "Test"):
		return []string{"test", "-run", "^" + name + "$", "-v", "."}, "run test", true
	case strings.HasPrefix(name, "Benchmark"):
		return []string{"test", "-run", "^$", "-bench", "^" + name + "$", "."}, "run benchmark", true
	case strings.HasPrefix(name, "Example"):
		return []string{"test", "-run", "^" + name + "$", "-v", "."}, "run example", true
	case strings.HasPrefix(name, "Fuzz"):
		return []string{"test", "-run", "^" + name + "$", "-v", "."}, "run fuzz seed corpus", true
	}
	return nil, "", false
}
