// Native textDocument/codeAction: organize imports and add-missing-import
// quickfix, computed directly on .goo source positions.
//
// Only two actions are implemented (the first batch); anything else falls
// back to gopls because the handler returns false when it has no action to
// offer. All edits are in .goo source coordinates and only touch the
// file's own import declarations, never lowering's synthetic control flow
// (the same rule as imports.go's unsafeEdits: an edit outside the editable
// import range is not produced at all).
package lsp

import (
	"context"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"goo/internal/compiler"
	"goo/internal/sourcemap"
)

func init() {
	registerNative("textDocument/codeAction", handleNativeCodeAction)
}

func handleNativeCodeAction(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	f := s.completionFile(uri)
	if f == nil {
		return false, nil
	}
	source := s.source(uri)
	if source == "" {
		return false, nil
	}
	ctx := obj(params["context"])
	only, _ := ctx["only"].([]any)
	diags, _ := ctx["diagnostics"].([]any)
	actions := []any{}
	if wantCodeActionKind(only, "source.organizeImports") {
		if edits := organizeImportEdits(f, source); len(edits) > 0 {
			actions = append(actions, map[string]any{
				"title": "Organize Imports",
				"kind":  "source.organizeImports",
				"edit":  map[string]any{"changes": map[string]any{uri: edits}},
			})
		}
	}
	if wantCodeActionKind(only, "quickfix") {
		actions = append(actions, missingImportActions(f, source, uri, diags)...)
	}
	if len(actions) == 0 {
		// Nothing to offer natively: let gopls answer (it may have
		// refactorings and quickfixes this handler does not know).
		return false, nil
	}
	return true, s.replyResult(m, actions)
}

// wantCodeActionKind reports whether an action of the given kind is wanted.
// An empty "only" list means "everything"; otherwise the LSP prefix rule
// applies (asking for "source" also matches "source.organizeImports").
func wantCodeActionKind(only []any, kind string) bool {
	if len(only) == 0 {
		return true
	}
	for _, v := range only {
		req := text(v)
		if req == kind || strings.HasPrefix(kind, req+".") {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Organize imports
// ---------------------------------------------------------------------------

type importSpec struct {
	path string
	// name is the explicit local name from the source: an alias, "." or
	// "_". Empty means the package's declared name.
	name string
}

// importGroup splits imports goimports-style: standard library first
// (first path element has no dot), everything else second.
func importGroup(path string) int {
	first := path
	if i := strings.Index(path, "/"); i >= 0 {
		first = path[:i]
	}
	if strings.Contains(first, ".") {
		return 1
	}
	return 0
}

func renderImportSpec(sp importSpec) string {
	if sp.name != "" {
		return sp.name + " " + strconv.Quote(sp.path)
	}
	return strconv.Quote(sp.path)
}

// renderImportDecl renders the kept specs as one import declaration,
// stdlib group first, a blank line between groups. The result ends with a
// newline; the caller consumes the newline that follows the replaced span
// so the two do not double up.
func renderImportDecl(specs []importSpec) string {
	if len(specs) == 0 {
		return ""
	}
	if len(specs) == 1 {
		return "import " + renderImportSpec(specs[0]) + "\n"
	}
	var b strings.Builder
	b.WriteString("import (\n")
	group := -1
	for _, sp := range specs {
		if g := importGroup(sp.path); g != group {
			if group >= 0 {
				b.WriteString("\n")
			}
			group = g
		}
		b.WriteString("\t" + renderImportSpec(sp) + "\n")
	}
	b.WriteString(")\n")
	return b.String()
}

// usedSelectorNames scans the source for identifiers used as a selector
// base (x.y). Strings and comments are skipped, so a name that only shows
// up in prose is not counted as a use. A local variable shadowing an
// import name makes the import look used; that only ever keeps an import
// that could have been removed, never removes one that is needed.
func usedSelectorNames(source string) map[string]bool {
	used := map[string]bool{}
	fs := token.NewFileSet()
	file := fs.AddFile("", -1, len(source))
	var scan scanner.Scanner
	scan.Init(file, []byte(source), func(token.Position, string) {}, scanner.ScanComments)
	prevTok := token.ILLEGAL
	prevLit := ""
	for {
		_, tok, lit := scan.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.PERIOD && prevTok == token.IDENT {
			used[prevLit] = true
		}
		prevTok, prevLit = tok, lit
	}
	return used
}

// importLocalName resolves the name an import is used under when the source
// gives no alias: the package's declared name from the analysis, the
// module's package table, and finally the last path element.
func importLocalName(f *compiler.File, path string) string {
	if f != nil && f.Engine != nil {
		if pkg := f.Engine.Imported[path]; pkg != nil && pkg.Name() != "" {
			return pkg.Name()
		}
		if name := projectPackages(f.Engine)[path]; name != "" {
			return name
		}
	}
	return pathBase(path)
}

func pathBase(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[i+1:]
	}
	return path
}

// organizeImportEdits returns the single replacement edit for the file's
// import declarations (remove unused, drop duplicates, sort stdlib-first),
// or nil when nothing changes. The edit replaces the whole span from the
// first import declaration to the last, so the result is one tidy block.
func organizeImportEdits(f *compiler.File, source string) []any {
	a, fs, _ := syntaxImports(source)
	if a == nil {
		return nil
	}
	tf := fs.File(a.Pos())
	var decls []*ast.GenDecl
	for _, d := range a.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
			decls = append(decls, g)
		}
	}
	if len(decls) == 0 {
		return nil
	}
	used := usedSelectorNames(source)
	kept := []importSpec{}
	seen := map[string]bool{}
	removed := false
	for _, g := range decls {
		for _, s := range g.Specs {
			im, ok := s.(*ast.ImportSpec)
			if !ok {
				continue
			}
			p, err := strconv.Unquote(im.Path.Value)
			if err != nil {
				continue
			}
			name := ""
			if im.Name != nil {
				name = im.Name.Name
			}
			if seen[p] {
				removed = true // duplicate import
				continue
			}
			seen[p] = true
			local := name
			if local == "" {
				local = importLocalName(f, p)
			}
			// Blank and dot imports are kept: a blank import is there
			// for its side effects, and a dot import's uses have no
			// qualifier to scan for.
			if name != "_" && name != "." && !used[local] {
				removed = true
				continue
			}
			kept = append(kept, importSpec{path: p, name: name})
		}
	}
	desired := append([]importSpec{}, kept...)
	sort.SliceStable(desired, func(i, j int) bool {
		gi, gj := importGroup(desired[i].path), importGroup(desired[j].path)
		if gi != gj {
			return gi < gj
		}
		return desired[i].path < desired[j].path
	})
	sorted := true
	for i := range kept {
		if kept[i].path != desired[i].path {
			sorted = false
			break
		}
	}
	if !removed && sorted {
		return nil
	}
	start := tf.Offset(decls[0].Pos())
	declEnd := tf.Offset(decls[len(decls)-1].End())
	end := declEnd
	replacement := renderImportDecl(desired)
	if replacement == "" {
		// The whole block goes away: swallow the blank lines around it
		// (only whole blank lines, never the newline that ends the
		// previous line) and keep a single newline.
		for start >= 2 && source[start-1] == '\n' && source[start-2] == '\n' {
			start--
		}
		for end < len(source) && source[end] == '\n' {
			end++
		}
		if end > declEnd {
			end--
		}
	} else {
		if end < len(source) && source[end] == '\n' {
			end++
		}
	}
	return []any{map[string]any{
		"range":   sourcemap.Range{Start: sourcemap.At(source, start), End: sourcemap.At(source, end)},
		"newText": replacement,
	}}
}

// ---------------------------------------------------------------------------
// Quickfix: add missing import
// ---------------------------------------------------------------------------

type importCandidate struct {
	path string
	name string // declared package name
}

// validIdent reports whether name is a single identifier (letters, digits,
// underscore; may be Chinese).
func validIdent(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r == '_' || unicode.IsLetter(r) {
			continue
		}
		if i > 0 && unicode.IsDigit(r) {
			continue
		}
		return false
	}
	return true
}

// importCandidates finds every importable package whose declared name is
// `name`: module packages (the same data source_completion uses for import
// paths), packages already imported somewhere in the module, and the
// standard library. The caller only offers a fix when exactly one
// candidate comes back.
func importCandidates(f *compiler.File, name string) []importCandidate {
	byPath := map[string]importCandidate{}
	if f != nil && f.Engine != nil {
		for path, pkgName := range projectPackages(f.Engine) {
			if pkgName == name && path != f.PackagePath {
				byPath[path] = importCandidate{path: path, name: pkgName}
			}
		}
		for path, pkg := range f.Engine.Imported {
			if pkg != nil && pkg.Name() == name && path != f.PackagePath {
				byPath[path] = importCandidate{path: path, name: pkg.Name()}
			}
		}
	}
	for _, cand := range stdlibCandidates(name) {
		byPath[cand.path] = cand
	}
	out := make([]importCandidate, 0, len(byPath))
	for _, cand := range byPath {
		out = append(out, cand)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

// missingImportActions offers "add import" for diagnostics of the form
// "undefined: X" where X is used as a selector base (X.Y) in the source
// and exactly one importable package is named X. The selector check is
// what makes the offer sound: a package is only ever used qualified, so a
// bare undefined identifier (a missing variable or function) never gets
// an import offered for it, and a stale diagnostic for a name that no
// longer appears as X.Y is ignored.
func missingImportActions(f *compiler.File, source, uri string, diags []any) []any {
	used := usedSelectorNames(source)
	actions := []any{}
	for _, d := range diags {
		dm := obj(d)
		msg := text(dm["message"])
		if !strings.HasPrefix(msg, "undefined: ") {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(msg, "undefined: "))
		if !validIdent(name) || !used[name] {
			continue
		}
		// Already imported under this name in this file: the diagnostic
		// is stale (or the name means something else now).
		if path := f.ImportNames[name]; path != "" {
			continue
		}
		candidates := importCandidates(f, name)
		if len(candidates) != 1 {
			continue
		}
		cand := candidates[0]
		edits := addImportEdit(source, cand.path, cand.name)
		if len(edits) == 0 {
			continue
		}
		actions = append(actions, map[string]any{
			"title":       fmt.Sprintf("Add import %q", cand.path),
			"kind":        "quickfix",
			"diagnostics": []any{dm},
			"edit":        map[string]any{"changes": map[string]any{uri: edits}},
		})
	}
	return actions
}

// addImportEdit inserts an import of path (with an explicit alias when the
// declared name differs from the last path element) into the source:
// inside an existing parenthesized block at the sorted position, after the
// last single-line import, or after the package clause when the file has
// no imports yet. It returns nil when the path is already imported.
func addImportEdit(source, path, name string) []any {
	spec := strconv.Quote(path)
	if name != "" && name != pathBase(path) {
		spec = name + " " + spec
	}
	a, fs, _ := syntaxImports(source)
	if a == nil || a.Name == nil {
		return nil
	}
	tf := fs.File(a.Pos())
	for _, im := range a.Imports {
		if p, _ := strconv.Unquote(im.Path.Value); p == path {
			return nil
		}
	}
	for _, d := range a.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.IMPORT || !g.Lparen.IsValid() {
			continue
		}
		insertAt := tf.Offset(g.Rparen)
		for _, s := range g.Specs {
			im := s.(*ast.ImportSpec)
			p, _ := strconv.Unquote(im.Path.Value)
			if p > path {
				insertAt = tf.Offset(im.Pos())
				break
			}
		}
		text := "\t" + spec + "\n"
		if insertAt == 0 || source[insertAt-1] != '\n' {
			text = "\n" + text
		}
		return []any{editAt(source, insertAt, text)}
	}
	for _, d := range a.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
			return []any{editAt(source, tf.Offset(g.End()), "\nimport "+spec)}
		}
	}
	at := sourcemap.At(source, tf.Offset(a.Name.End()))
	return []any{map[string]any{"range": sourcemap.Range{Start: at, End: at}, "newText": "\n\nimport " + spec + "\n"}}
}

func editAt(source string, offset int, newText string) map[string]any {
	at := sourcemap.At(source, offset)
	return map[string]any{"range": sourcemap.Range{Start: at, End: at}, "newText": newText}
}

// ---------------------------------------------------------------------------
// Standard library index (for the missing-import candidates)
// ---------------------------------------------------------------------------

// The stdlib name -> path index is loaded once, in the background, from
// `go list std` (declared names, so packages whose name differs from their
// last path element are handled). Until it is ready, only module packages
// and already-imported packages are candidates; the handler never blocks
// on it. Internal packages are excluded: importing one from outside its
// parent tree does not compile, so they must never be offered.
var stdlibIndex struct {
	sync.Mutex
	started bool
	ready   bool
	byName  map[string][]importCandidate
}

func ensureStdlibIndex() {
	stdlibIndex.Lock()
	if stdlibIndex.started {
		stdlibIndex.Unlock()
		return
	}
	stdlibIndex.started = true
	stdlibIndex.Unlock()
	go loadStdlibIndex()
}

func loadStdlibIndex() {
	byName := map[string][]importCandidate{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "go", "list", "-e", "-f", "{{.ImportPath}} {{.Name}}", "std").Output()
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || fields[1] == "" {
				continue
			}
			if isInternalPath(fields[0]) {
				continue
			}
			byName[fields[1]] = append(byName[fields[1]], importCandidate{path: fields[0], name: fields[1]})
		}
	}
	stdlibIndex.Lock()
	stdlibIndex.byName = byName
	stdlibIndex.ready = true
	stdlibIndex.Unlock()
}

func stdlibIndexReady() bool {
	stdlibIndex.Lock()
	defer stdlibIndex.Unlock()
	return stdlibIndex.ready
}

func stdlibCandidates(name string) []importCandidate {
	ensureStdlibIndex()
	stdlibIndex.Lock()
	defer stdlibIndex.Unlock()
	return stdlibIndex.byName[name]
}

func isInternalPath(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		if seg == "internal" || seg == "vendor" || seg == "testdata" {
			return true
		}
	}
	return false
}
