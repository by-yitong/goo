// Native textDocument/codeAction: organize imports and add-missing-import
// quickfix, computed directly on .goo source positions.
//
// Only two actions are implemented (the first batch); anything else is
// answered with an empty list. All edits are in .goo source coordinates
// and only touch the file's own import declarations, never lowering's
// synthetic control flow: an edit outside the editable import range is
// not produced at all.
package lsp

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/mod/modfile"

	"goo/internal/compiler"
	"goo/internal/sourcemap"
)

func init() {
	registerNative("textDocument/codeAction", handleNativeCodeAction)
}

func handleNativeCodeAction(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	source := s.source(uri)
	if source == "" {
		return false, nil
	}
	ctx := obj(params["context"])
	only, _ := ctx["only"].([]any)
	diags, _ := ctx["diagnostics"].([]any)
	actions := []any{}
	// A JSON selection converts to a struct even when the file does
	// not analyze (the JSON itself is what breaks it).
	if wantCodeActionKind(only, "quickfix") {
		if action := jsonStructAction(source, uri, decodeRange(params["range"])); action != nil {
			actions = append(actions, action)
		}
	}
	if wantCodeActionKind(only, "refactor.rewrite") {
		actions = append(actions, jsonExpandCollapseActions(source, uri, decodeRange(params["range"]))...)
	}
	f := s.completionFile(uri)
	if f == nil {
		if len(actions) == 0 {
			return false, nil
		}
		return true, s.replyResult(m, actions)
	}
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
		// Nothing to offer: the request declines and is answered with
		// an empty list.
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
	// doc are the comment lines that preceded the spec inside the
	// import block (its doc comment, or a free-floating comment line
	// before it); line is a trailing comment on the spec's own line.
	// Both keep the original comment text verbatim, markers included,
	// so organizing imports never silently drops a comment.
	doc  []string
	line string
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

// writeComment writes one comment group (possibly multi-line) with
// prefix before every non-empty line, preserving the original text.
func writeComment(b *strings.Builder, prefix, text string) {
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			b.WriteString("\n")
		} else {
			b.WriteString(prefix + line + "\n")
		}
	}
}

// renderImportLine renders one spec with its trailing comment when the
// comment fits on the same line; a multi-line trailing comment is
// emitted underneath by the caller instead.
func renderImportLine(sp importSpec, indent string) string {
	line := indent + renderImportSpec(sp)
	if sp.line != "" && !strings.Contains(sp.line, "\n") {
		line += " " + sp.line
	}
	return line
}

// renderImportDecl renders the kept specs as one import declaration,
// stdlib group first, a blank line between groups. Comments travel with
// their spec (doc above, trailing on the same line) and comments left
// after the last spec stay at the end of the block. The result ends with
// a newline; the caller consumes the newline that follows the replaced
// span so the two do not double up.
func renderImportDecl(specs []importSpec, tail []string) string {
	if len(specs) == 0 {
		return ""
	}
	if len(specs) == 1 {
		var b strings.Builder
		for _, c := range specs[0].doc {
			writeComment(&b, "", c)
		}
		b.WriteString("import " + renderImportLine(specs[0], "") + "\n")
		if strings.Contains(specs[0].line, "\n") {
			writeComment(&b, "", specs[0].line)
		}
		for _, c := range tail {
			writeComment(&b, "", c)
		}
		return b.String()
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
		for _, c := range sp.doc {
			writeComment(&b, "\t", c)
		}
		b.WriteString(renderImportLine(sp, "\t") + "\n")
		if strings.Contains(sp.line, "\n") {
			writeComment(&b, "\t", sp.line)
		}
	}
	for _, c := range tail {
		writeComment(&b, "\t", c)
	}
	b.WriteString(")\n")
	return b.String()
}

// importComments splits the comment groups inside the import span into
// the comments that travel with each spec and the comments left after
// the last spec (kept at the end of the block). A comment on the same
// line as a spec, after it, is that spec's trailing comment; any other
// comment before a spec is that spec's doc comment (a comment on the
// `import (` line lands here too, above the first spec). Comments
// outside the replaced span are skipped: they survive untouched because
// the edit never covers them. Text is sliced from the source, so markers
// and formatting stay verbatim.
func importComments(source string, tf *token.File, a *ast.File, decls []*ast.GenDecl, specs []*ast.ImportSpec) (docOf map[*ast.ImportSpec][]string, lineOf map[*ast.ImportSpec]string, tail []string) {
	docOf = map[*ast.ImportSpec][]string{}
	lineOf = map[*ast.ImportSpec]string{}
	spanStart := tf.Offset(decls[0].Pos())
	spanEnd := tf.Offset(decls[len(decls)-1].End())
	if a == nil {
		return docOf, lineOf, nil
	}
	for _, g := range a.Comments {
		gStart := tf.Offset(g.Pos())
		gEnd := tf.Offset(g.End())
		if gStart < spanStart || gEnd > spanEnd {
			continue
		}
		text := source[gStart:gEnd]
		trailing := false
		for _, s := range specs {
			if tf.Line(g.Pos()) == tf.Line(s.End()) && gStart > tf.Offset(s.End()) {
				lineOf[s] = text
				trailing = true
				break
			}
		}
		if trailing {
			continue
		}
		attached := false
		for _, s := range specs {
			if gEnd < tf.Offset(s.Pos()) {
				docOf[s] = append(docOf[s], text)
				attached = true
				break
			}
		}
		if !attached {
			tail = append(tail, text)
		}
	}
	return docOf, lineOf, tail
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
// Comments inside the block travel with their spec (doc above, trailing
// on the same line) or stay at the end of the block; a comment attached
// to a removed spec goes away with it, like goimports.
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
	var allSpecs []*ast.ImportSpec
	for _, g := range decls {
		for _, s := range g.Specs {
			if im, ok := s.(*ast.ImportSpec); ok {
				allSpecs = append(allSpecs, im)
			}
		}
	}
	docOf, lineOf, tail := importComments(source, tf, a, decls, allSpecs)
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
			kept = append(kept, importSpec{path: p, name: name, doc: docOf[im], line: lineOf[im]})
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
	replacement := withLineEnding(renderImportDecl(desired, tail), lineEndingOf(source))
	if replacement == "" {
		// The whole block goes away: swallow the blank lines around it
		// (only whole blank lines, never the newline that ends the
		// previous line) and keep a single newline.
		for {
			i := start
			if i >= 2 && source[i-2:i] == "\r\n" {
				i -= 2
			} else if i >= 1 && source[i-1] == '\n' {
				i--
			} else {
				break
			}
			j := i
			if j >= 2 && source[j-2:j] == "\r\n" {
				j -= 2
			} else if j >= 1 && source[j-1] == '\n' {
				j--
			} else {
				break
			}
			start = i
		}
		for end < len(source) {
			next := consumeNewline(source, end)
			if next == end {
				break
			}
			end = next
		}
		if end > declEnd {
			if end >= 2 && source[end-2:end] == "\r\n" {
				end -= 2
			} else {
				end--
			}
		}
	} else {
		end = consumeNewline(source, end)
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
// paths), packages already imported somewhere in the module, required
// third-party dependencies even when nothing in the module imports them
// yet, and the standard library. The caller only offers a fix when
// exactly one candidate comes back.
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
	for _, cand := range thirdPartyCandidates(moduleRootForFile(f), name) {
		byPath[cand.path] = cand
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
	seen := map[string]bool{}
	for _, d := range diags {
		dm := obj(d)
		msg := text(dm["message"])
		if !strings.HasPrefix(msg, "undefined: ") {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(msg, "undefined: "))
		if seen[name] {
			continue
		}
		seen[name] = true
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

// lineEndingOf returns the file's line ending. Import edits must speak
// the file's own ending: on Windows (CRLF) an LF-only edit leaves the
// original CRLF behind and grows a blank line on every import.
func lineEndingOf(source string) string {
	if strings.Contains(source, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

func withLineEnding(text, eol string) string {
	if eol == "\n" {
		return text
	}
	return strings.ReplaceAll(text, "\n", eol)
}

// consumeNewline advances end past one line ending (LF or CRLF) at end.
func consumeNewline(source string, end int) int {
	if end+1 < len(source) && source[end] == '\r' && source[end+1] == '\n' {
		return end + 2
	}
	if end < len(source) && source[end] == '\n' {
		return end + 1
	}
	return end
}

// addImportEdit inserts an import of path (with an explicit alias when the
// declared name differs from the last path element) into the source.
// Multiple imports always live in one parenthesized block: an existing
// block gains the spec in sorted position, existing single-line imports
// are converted to a block, and only a file with no imports yet gets a
// single-line import. Existing specs keep their aliases and comments;
// the block is rendered the same way organize-imports renders it
// (stdlib group first, blank line between groups). It returns nil when
// the path is already imported.
func addImportEdit(source, path, name string) []any {
	alias := ""
	if name != "" && name != pathBase(path) {
		alias = name
	}
	a, fs, _ := syntaxImports(source)
	if a == nil || a.Name == nil {
		return nil
	}
	tf := fs.File(a.Pos())
	var decls []*ast.GenDecl
	for _, d := range a.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
			decls = append(decls, g)
		}
	}
	var allSpecs []*ast.ImportSpec
	for _, g := range decls {
		for _, s := range g.Specs {
			if im, ok := s.(*ast.ImportSpec); ok {
				allSpecs = append(allSpecs, im)
			}
		}
	}
	for _, im := range allSpecs {
		if p, _ := strconv.Unquote(im.Path.Value); p == path {
			return nil
		}
	}
	if len(decls) == 0 {
		nameEnd := tf.Offset(a.Name.End())
		at := sourcemap.At(source, nameEnd)
		eol := lineEndingOf(source)
		rendered := withLineEnding(renderImportDecl([]importSpec{{path: path, name: alias}}, nil), eol)
		// Keep exactly one blank line around the new import: when the
		// source already has a blank line after the package clause, it
		// becomes the blank line after the import.
		text := eol + eol + rendered
		if strings.HasPrefix(source[nameEnd:], eol+eol) {
			text = eol + eol + strings.TrimSuffix(rendered, eol)
		}
		return []any{map[string]any{"range": sourcemap.Range{Start: at, End: at}, "newText": text}}
	}
	docOf, lineOf, tail := importComments(source, tf, a, decls, allSpecs)
	specs := []importSpec{}
	for _, im := range allSpecs {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		specName := ""
		if im.Name != nil {
			specName = im.Name.Name
		}
		specs = append(specs, importSpec{path: p, name: specName, doc: docOf[im], line: lineOf[im]})
	}
	specs = append(specs, importSpec{path: path, name: alias})
	sort.SliceStable(specs, func(i, j int) bool {
		gi, gj := importGroup(specs[i].path), importGroup(specs[j].path)
		if gi != gj {
			return gi < gj
		}
		return specs[i].path < specs[j].path
	})
	start := tf.Offset(decls[0].Pos())
	end := consumeNewline(source, tf.Offset(decls[len(decls)-1].End()))
	return []any{map[string]any{
		"range":   sourcemap.Range{Start: sourcemap.At(source, start), End: sourcemap.At(source, end)},
		"newText": withLineEnding(renderImportDecl(specs, tail), lineEndingOf(source)),
	}}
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

// ---------------------------------------------------------------------------
// Third-party dependency index (for the missing-import candidates)
// ---------------------------------------------------------------------------

// Packages from the module's go.mod require list that no file in the
// module imports yet are invisible to both projectPackages and
// Engine.Imported, so they need their own index: one background
// `go list <mod>/...` per module root, keyed by the go.mod mtime so an
// edited require list refreshes it. GOPROXY=off keeps a module that is
// not in the cache from stalling on the network; -e still lists the
// modules that are cached.
var thirdPartyIndex struct {
	sync.Mutex
	byRoot map[string]*thirdPartyEntry
}

type thirdPartyEntry struct {
	started bool
	ready   bool
	modTime time.Time
	byName  map[string][]importCandidate
}

func ensureThirdPartyIndex(root string) {
	if root == "" {
		return
	}
	fi, err := os.Stat(filepath.Join(root, "go.mod"))
	if err != nil {
		return
	}
	modTime := fi.ModTime()
	thirdPartyIndex.Lock()
	if thirdPartyIndex.byRoot == nil {
		thirdPartyIndex.byRoot = map[string]*thirdPartyEntry{}
	}
	if e := thirdPartyIndex.byRoot[root]; e != nil && e.started && e.modTime.Equal(modTime) {
		thirdPartyIndex.Unlock()
		return
	}
	e := &thirdPartyEntry{started: true, modTime: modTime}
	thirdPartyIndex.byRoot[root] = e
	thirdPartyIndex.Unlock()
	go loadThirdPartyIndex(root, modTime, e)
}

func loadThirdPartyIndex(root string, modTime time.Time, entry *thirdPartyEntry) {
	byName := map[string][]importCandidate{}
	if mods := goModRequires(root); len(mods) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		args := []string{"list", "-e", "-f", "{{.ImportPath}} {{.Name}}"}
		for _, m := range mods {
			args = append(args, m+"/...")
		}
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOPROXY=off")
		if out, err := cmd.Output(); err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				fields := strings.Fields(line)
				if len(fields) != 2 || fields[1] == "" || fields[1] == "main" {
					continue
				}
				if isInternalPath(fields[0]) {
					continue
				}
				byName[fields[1]] = append(byName[fields[1]], importCandidate{path: fields[0], name: fields[1]})
			}
		}
	}
	thirdPartyIndex.Lock()
	// A newer go.mod may have replaced this entry while loading; only
	// publish into the entry this load belongs to.
	if entry.modTime.Equal(modTime) {
		entry.byName = byName
		entry.ready = true
	}
	thirdPartyIndex.Unlock()
}

func thirdPartyIndexReady(root string) bool {
	thirdPartyIndex.Lock()
	defer thirdPartyIndex.Unlock()
	if e := thirdPartyIndex.byRoot[root]; e != nil {
		return e.ready
	}
	return false
}

func thirdPartyCandidates(root, name string) []importCandidate {
	ensureThirdPartyIndex(root)
	thirdPartyIndex.Lock()
	defer thirdPartyIndex.Unlock()
	if e := thirdPartyIndex.byRoot[root]; e != nil {
		return e.byName[name]
	}
	return nil
}

// goModRequires returns every module path in the root go.mod's require
// list (direct and indirect), except the main module itself.
func goModRequires(root string) []string {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil
	}
	mf, err := modfile.Parse(filepath.Join(root, "go.mod"), data, nil)
	if err != nil {
		return nil
	}
	mods := []string{}
	main := ""
	if mf.Module != nil {
		main = mf.Module.Mod.Path
	}
	for _, r := range mf.Require {
		if r.Mod.Path != "" && r.Mod.Path != main {
			mods = append(mods, r.Mod.Path)
		}
	}
	return mods
}

// moduleRootForFile walks up from the file's directory to the module root
// (the directory holding go.mod). The engine does not record it, and the
// file name is the absolute on-disk path.
func moduleRootForFile(f *compiler.File) string {
	if f == nil || f.Name == "" {
		return ""
	}
	dir := filepath.Dir(f.Name)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func isInternalPath(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		if seg == "internal" || seg == "vendor" || seg == "testdata" {
			return true
		}
	}
	return false
}

// syntaxImports parses just the import declarations of a source file
// (with comments, so organize-imports can keep them).
func syntaxImports(source string) (*ast.File, *token.FileSet, error) {
	fs := token.NewFileSet()
	a, err := parser.ParseFile(fs, "source.goo", source, parser.ImportsOnly|parser.ParseComments)
	return a, fs, err
}
