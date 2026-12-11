package lsp

import (
	"bytes"
	"context"
	"go/importer"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"goo/internal/compiler"
	"goo/internal/sourcemap"
)

// Source candidates remain available before the parser has a complete package,
// and while generated formatting has removed the unfinished token at the caret.
// triggerChar is the completion trigger character the client sent ("" when
// the request was invoked manually or has no context): when it is "." but
// the server's copy of the document has no dot before the cursor, the
// document the server holds is stale (a didChange never landed), so say
// so instead of silently returning keyword completions.
func (s *Server) sourceCompletions(uri string, position sourcemap.Position, triggerChar string) *completionContext {
	source := s.source(uri)
	end := sourcemap.Offset(source, position)
	start := identifierStart(source, end)
	ctx := &completionContext{Query: source[start:end], Range: sourcemap.Range{Start: sourcemap.At(source, start), End: position}, Items: []any{}}
	if end < len(source) {
		ctx.Next = source[end]
	}
	if ictx := s.importPathCompletions(uri, source, end); ictx != nil {
		return ictx
	}
	if tctx := structTagCompletions(source, end); tctx != nil {
		return tctx
	}
	if !completionCode(source, end) {
		return ctx
	}
	if items := packageClauseCompletions(uri, source, start, ctx); items != nil {
		ctx.Items = append(ctx.Items, items...)
		return ctx
	}
	// At the start of a top-level declaration, gopls offers only
	// declaration keywords and the import snippets; checked scope
	// completions (universe builtins, locals) do not belong there.
	decl := hasPackage(source) && declContextAt(source, start)
	if !decl {
		if checked := s.completions(uri, position); checked != nil {
			ctx.Items = append(ctx.Items, checked.Items...)
		}
	}
	member := start > 0 && source[start-1] == '.'
	if triggerChar == "." && !member {
		s.logMessage("completion dot trigger but no dot in source: end=%d start=%d sourceLen=%d", end, start, len(source))
	}
	if member {
		s.packageMembers(uri, source, start, ctx)
		if item := s.varPostfixItem(uri, source, start, end, position, ctx); item != nil {
			ctx.Items = append(ctx.Items, item)
		}
		if item := s.catchPostfixItem(uri, source, start, end, position, ctx); item != nil {
			ctx.Items = append(ctx.Items, item)
		}
		return ctx
	}
	// Context-aware candidates, matching gopls: at the start of a
	// top-level declaration only declaration keywords (and the import
	// snippets) are offered; elsewhere statement keywords, universe
	// names and local packages apply, and import/package are not
	// suggested inside bodies or expressions.
	var keywords []string
	switch {
	case !hasPackage(source):
		keywords = []string{"package"}
	case decl:
		keywords = []string{"const", "func", "import", "type", "var"}
		if strings.HasSuffix(uri, ".goo") {
			keywords = append(keywords, "pub")
		}
	default:
		keywords = []string{"break", "case", "chan", "const", "continue", "default", "defer", "else", "fallthrough", "for", "func", "go", "goto", "if", "interface", "map", "range", "return", "select", "struct", "switch", "type", "var"}
		if strings.HasSuffix(uri, ".goo") {
			keywords = append(keywords, "pub", "catch", "yield", "Json", "null")
		}
	}
	// Structural snippets (the VS Code Go editor experience) replace
	// the bare keyword of the same name: func expands to a scaffold,
	// not just the word func.
	snippets := snippetItems(ctx, decl, braceDepthAt(source, start))
	snippetLabels := map[string]bool{}
	for _, item := range snippets {
		snippetLabels[text(obj(item)["label"])] = true
	}
	for _, name := range keywords {
		if strings.HasPrefix(name, ctx.Query) && !snippetLabels[name] {
			ctx.Items = append(ctx.Items, completionItem(name, name, "Go keyword", 14, ctx))
		}
	}
	if decl {
		ctx.Items = append(ctx.Items, importSnippetItems(ctx)...)
	}
	ctx.Items = append(ctx.Items, snippets...)
	if hasPackage(source) && !decl {
		for _, name := range types.Universe.Names() {
			if strings.HasPrefix(name, ctx.Query) {
				kind := 25
				switch types.Universe.Lookup(name).(type) {
				case *types.TypeName:
					kind = 7
				case *types.Builtin:
					kind = 3
				}
				ctx.Items = append(ctx.Items, completionItem(name, name, types.ObjectString(types.Universe.Lookup(name), nil), kind, ctx))
			}
		}
	}
	if !decl {
		s.localPackages(uri, source, ctx)
	}
	return ctx
}

// braceDepthAt is the net { } depth before offset, ignoring braces in
// strings, chars and comments. It distinguishes top-level declaration
// position (depth 0) from inside a body, struct or block.
func braceDepthAt(source string, offset int) int {
	fs := token.NewFileSet()
	file := fs.AddFile("", -1, len(source))
	var scan scanner.Scanner
	scan.Init(file, []byte(source), func(token.Position, string) {}, 0)
	depth := 0
	for {
		pos, tok, _ := scan.Scan()
		if tok == token.EOF || file.Offset(pos) >= offset {
			return depth
		}
		switch tok {
		case token.LBRACE:
			depth++
		case token.RBRACE:
			depth--
		}
	}
}

// declContextAt reports whether the caret (at the query starting at
// start) is at the start of a top-level declaration, where gopls
// offers only declaration keywords: brace depth zero, the query is the
// first token on its line, and the previous line does not end with an
// operator or comma continuing an expression (var x = 1 + ...).
func declContextAt(source string, start int) bool {
	if braceDepthAt(source, start) != 0 {
		return false
	}
	lineStart := strings.LastIndex(source[:start], "\n") + 1
	if strings.TrimSpace(source[lineStart:start]) != "" {
		return false
	}
	// Previous non-empty line: a trailing operator, comma or open
	// bracket means this line continues that expression.
	prev := strings.TrimRight(source[:lineStart], " \t\r\n")
	if prev == "" {
		return true
	}
	switch prev[len(prev)-1] {
	case '+', '-', '*', '/', '%', '=', '<', '>', '!', '&', '|', '^', ',', '(', '[', '.':
		return false
	}
	return true
}

// importSnippetItems offers the import snippets the Go editor
// experience provides alongside the import keyword: "im" for a single
// import and "ims" for a grouped import block, each leaving the caret
// inside the quotes so import path completion takes over. Sort text
// interleaves them with the keyword as im, import, ims.
func importSnippetItems(ctx *completionContext) []any {
	if ctx.Query == "" {
		return nil
	}
	items := []any{}
	if strings.HasPrefix("im", ctx.Query) {
		items = append(items, map[string]any{
			"label":            "im",
			"kind":             15,
			"detail":           "single import",
			"filterText":       "im",
			"sortText":         "0im",
			"textEdit":         map[string]any{"range": ctx.Range, "newText": "import \"$1\""},
			"insertTextFormat": 2,
		})
	}
	if strings.HasPrefix("ims", ctx.Query) {
		items = append(items, map[string]any{
			"label":            "ims",
			"kind":             15,
			"detail":           "multiple imports",
			"filterText":       "ims",
			"sortText":         "0ims",
			"textEdit":         map[string]any{"range": ctx.Range, "newText": "import (\n\t\"$1\"\n)"},
			"insertTextFormat": 2,
		})
	}
	return items
}

type snippetDef struct {
	prefix, detail, body string
}

// snippetItems offers the structural snippets of the Go editor
// experience, gated by context: declaration scaffolds at the top
// level, statement scaffolds inside a body. A snippet shows when the
// query is a non-empty prefix of its trigger, like editor snippets.
func snippetItems(ctx *completionContext, decl bool, depth int) []any {
	if ctx.Query == "" {
		return nil
	}
	var defs []snippetDef
	switch {
	case decl:
		defs = []snippetDef{
			{"func", "function", "func ${1:name}(${2:params}) ${3:returns} {\n\t$0\n}"},
			{"meth", "method", "func (${1:r} ${2:Receiver}) ${3:name}(${4:params}) ${5:returns} {\n\t$0\n}"},
			{"main", "main function", "func main() {\n\t$0\n}"},
			{"test", "test function", "func Test${1:Name}(t *testing.T) {\n\t$0\n}"},
			{"bench", "benchmark function", "func Benchmark${1:Name}(b *testing.B) {\n\tfor i := 0; i < b.N; i++ {\n\t\t$0\n\t}\n}"},
			{"struct", "struct type", "struct ${1:Name} {\n\t$0\n}"},
			{"interface", "interface type", "type ${1:Name} interface {\n\t$0\n}"},
		}
	case depth > 0:
		defs = []snippetDef{
			{"iferr", "if err != nil", "if err != nil {\n\treturn ${1:err}\n}\n$0"},
			{"forr", "for range", "for ${1:i}, ${2:v} := range ${3:x} {\n\t$0\n}"},
			{"for", "for loop", "for ${1:i} := 0; ${1:i} < ${2:n}; ${1:i}++ {\n\t$0\n}"},
			{"if", "if statement", "if ${1:cond} {\n\t$0\n}"},
			{"ife", "if-else statement", "if ${1:cond} {\n\t$2\n} else {\n\t$0\n}"},
			{"switch", "switch statement", "switch ${1:x} {\ncase ${2:y}:\n\t$0\n}"},
			{"select", "select statement", "select {\ncase ${1:x}:\n\t$0\n}"},
			{"catch", "catch error", "catch (${1:err}) {\n\t$0\n}"},
		}
	default:
		return nil
	}
	items := []any{}
	for _, def := range defs {
		if !strings.HasPrefix(def.prefix, ctx.Query) {
			continue
		}
		items = append(items, map[string]any{
			"label":            def.prefix,
			"kind":             15,
			"detail":           def.detail,
			"filterText":       def.prefix,
			"sortText":         "0" + def.prefix,
			"textEdit":         map[string]any{"range": ctx.Range, "newText": def.body},
			"insertTextFormat": 2,
		})
	}
	return items
}

// packageClauseCompletions offers gopls-style package clause suggestions
// at the top of a file: while the clause is being typed it offers the
// whole clause ("package <dirname>", "package <dirname>_test",
// "package main"); once "package " is written it completes just the
// name. It returns nil when the caret is not in the package clause.
func packageClauseCompletions(uri, source string, start int, ctx *completionContext) []any {
	before := stripCommentsAndSpace(source[:start])
	dir := packageDirName(uri)
	names := []string{}
	seen := map[string]bool{}
	for _, name := range []string{dir, dir + "_test", "main"} {
		if name == "" || name == "_test" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	switch before {
	case "":
		// Typing the clause itself: the query must be a prefix of
		// "package" (or empty, in a fresh file).
		if !strings.HasPrefix("package", ctx.Query) {
			return nil
		}
		items := []any{}
		for i, name := range names {
			clause := "package " + name
			items = append(items, packageClauseItem(clause, i, ctx))
		}
		return items
	case "package":
		// "package " is written; complete the name.
		items := []any{}
		for i, name := range names {
			if strings.HasPrefix(name, ctx.Query) {
				items = append(items, packageClauseItem(name, i, ctx))
			}
		}
		if len(items) == 0 {
			return nil
		}
		return items
	}
	return nil
}

// packageClauseItem is a package clause suggestion whose sortText keeps
// the gopls order (directory name, its _test variant, then main)
// instead of alphabetical order, which would put main first.
func packageClauseItem(text string, order int, ctx *completionContext) any {
	item := obj(completionItem(text, text, "", 15, ctx))
	item["sortText"] = "0" + strconv.Itoa(order)
	return item
}

// packageDirName is the sanitized base name of the file's directory,
// the name gopls suggests for the package clause ("gopls-test" becomes
// "goplstest"). It is empty when nothing usable remains.
func packageDirName(uri string) string {
	dir := filepath.Base(filepath.Dir(Path(uri)))
	var b strings.Builder
	for _, r := range dir {
		if r == '_' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' {
			b.WriteRune(r)
		}
	}
	// A package name cannot start with a digit.
	return strings.TrimLeft(b.String(), "0123456789")
}

// stripCommentsAndSpace removes comments and whitespace, leaving only
// the code characters. It decides whether the caret is still in the
// package clause: nothing (or only comments) before it, or just the
// "package" keyword.
func stripCommentsAndSpace(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '/' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			i += 2
			if i > len(s) {
				i = len(s)
			}
			continue
		}
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' {
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
func completionCode(source string, end int) bool {
	fs := token.NewFileSet()
	file := fs.AddFile("", -1, len(source))
	var scan scanner.Scanner
	scan.Init(file, []byte(source), func(token.Position, string) {}, scanner.ScanComments)
	for {
		pos, tok, lit := scan.Scan()
		if tok == token.EOF {
			return true
		}
		off := file.Offset(pos)
		if off >= end {
			return true
		}
		if (tok == token.COMMENT || tok == token.STRING || tok == token.CHAR) && end <= off+len(lit) {
			if end < off+len(lit) {
				return false
			}
			// The caret sits exactly at the end of the token. A line
			// comment is still being typed there, and an unterminated
			// string or char literal is still open; a closed string, a
			// closed char, or a block comment is already behind us.
			if tok == token.COMMENT && strings.HasPrefix(lit, "//") {
				return false
			}
			if (tok == token.STRING || tok == token.CHAR) && !terminatedLiteral(lit) {
				return false
			}
		}
	}
}

// terminatedLiteral reports whether a scanned string or char literal has its
// closing quote. An unterminated literal runs to end of file, so the caret at
// its end is still inside it.
func terminatedLiteral(lit string) bool {
	if len(lit) < 2 {
		return false
	}
	quote := lit[0]
	if quote != '"' && quote != '\'' && quote != '`' {
		return false
	}
	if lit[len(lit)-1] != quote {
		return false
	}
	if quote == '`' {
		return true
	}
	slashes := 0
	for i := len(lit) - 2; i >= 0 && lit[i] == '\\'; i-- {
		slashes++
	}
	return slashes%2 == 0
}

// importPathCompletions offers module package paths while the caret is inside
// an import path string. The local list is instant, which is what makes a
// wrong path visible before the user commits it.
func (s *Server) importPathCompletions(uri, source string, end int) *completionContext {
	query, rng, ok := importStringAt(source, end)
	if !ok {
		return nil
	}
	// Offer the whole standard library (like gopls), plus project
	// packages, dependency packages and anything the engine has
	// already loaded. Standard library paths are offered even before
	// the file has an analysis.
	names := map[string]string{}
	for path, name := range s.stdImportNames() {
		names[path] = name
	}
	for path, name := range s.depImportNames() {
		if names[path] == "" {
			names[path] = name
		}
	}
	paths := map[string]bool{}
	for path := range names {
		paths[path] = true
	}
	ownPath := ""
	if f := s.completionFile(uri); f != nil {
		ownPath = f.PackagePath
		for path, name := range projectPackages(f.Engine) {
			paths[path] = true
			if names[path] == "" {
				names[path] = name
			}
		}
		for path, pkg := range f.Engine.Imported {
			paths[path] = true
			if names[path] == "" && pkg != nil {
				names[path] = pkg.Name()
			}
		}
	}
	sorted := []string{}
	for path := range paths {
		// The goo runtime shim is generated-code plumbing, not a
		// package users import themselves.
		if path == ownPath || strings.HasSuffix(path, "/internal/gooruntime") {
			continue
		}
		sorted = append(sorted, path)
	}
	sort.Strings(sorted)
	ctx := &completionContext{Query: query, Range: rng, Items: []any{}}
	for _, path := range sorted {
		if query != "" && !strings.HasPrefix(path, query) && !strings.Contains(path, query) {
			continue
		}
		ctx.Items = append(ctx.Items, completionItem(path, path, names[path], 9, ctx))
	}
	return ctx
}

// stdImportNames returns the standard library import paths mapped to
// package names, from `go list std`, cached for the server's lifetime.
// Internal and vendor packages the user's code cannot import are left
// out. Without a go toolchain it returns an empty map and import
// completion falls back to project and already-loaded packages.
func (s *Server) stdImportNames() map[string]string {
	if s.stdImportsLoaded {
		return s.stdImports
	}
	s.stdImportsLoaded = true
	s.stdImports = map[string]string{}
	if _, err := exec.LookPath("go"); err != nil {
		return s.stdImports
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-f", "{{.ImportPath}}\t{{.Name}}", "std")
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return s.stdImports
	}
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		path, name, ok := strings.Cut(line, "\t")
		path, name = strings.TrimSpace(path), strings.TrimSpace(name)
		if !ok || path == "" || path == "builtin" || strings.HasPrefix(path, "internal/") || strings.HasPrefix(path, "vendor/") || strings.Contains(path, "/internal/") || strings.HasSuffix(path, "/internal") {
			continue
		}
		s.stdImports[path] = name
	}
	return s.stdImports
}

// stdPathForName returns the standard library import path for a package
// name when exactly one std package has that name (fmt -> fmt,
// http -> net/http). Ambiguous names (rand, template) report false:
// auto-importing either would guess, so the user imports manually and
// member completion then works through the written import.
func (s *Server) stdPathForName(name string) (string, bool) {
	found := ""
	for path, pkgName := range s.stdImportNames() {
		if pkgName != name {
			continue
		}
		if found != "" {
			return "", false
		}
		found = path
	}
	return found, found != ""
}

// stdPackage loads a standard library package's types on demand for
// auto-import member completion, cached for the server's lifetime.
// Non-std paths and load failures return nil.
func (s *Server) stdPackage(path string) *types.Package {
	if _, ok := s.stdImportNames()[path]; !ok {
		return nil
	}
	if s.stdPackages == nil {
		s.stdPackages = map[string]*types.Package{}
	}
	if pkg, ok := s.stdPackages[path]; ok {
		return pkg
	}
	if s.stdImporter == nil {
		s.stdImporter = importer.Default()
	}
	pkg, err := s.stdImporter.Import(path)
	if err != nil {
		s.stdPackages[path] = nil
		return nil
	}
	s.stdPackages[path] = pkg
	return pkg
}

// importStringAt returns the partial import path under the caret and the range
// of the string contents, when the caret is inside an import path literal.
func importStringAt(source string, end int) (string, sourcemap.Range, bool) {
	fs := token.NewFileSet()
	file := fs.AddFile("", -1, len(source))
	var scan scanner.Scanner
	scan.Init(file, []byte(source), func(token.Position, string) {}, scanner.ScanComments)
	// 0 = ordinary code, 1 = just saw `import`, 2 = `import <name>`,
	// 3 = inside `import (...)`.
	state := 0
	for {
		pos, tok, lit := scan.Scan()
		if tok == token.EOF {
			return "", sourcemap.Range{}, false
		}
		off := file.Offset(pos)
		if off > end {
			return "", sourcemap.Range{}, false
		}
		switch tok {
		case token.IMPORT:
			state = 1
		case token.LPAREN:
			if state == 1 {
				state = 3
			} else if state != 3 {
				state = 0
			}
		case token.RPAREN:
			if state == 3 {
				state = 0
			}
		case token.IDENT:
			if state == 1 || state == 3 {
				state = 2
			} else if state == 2 {
				state = 0
			}
		case token.PERIOD:
			if state == 1 || state == 3 {
				state = 2
			}
		case token.STRING:
			if state == 1 || state == 2 || state == 3 {
				if end >= off && end <= off+len(lit) {
					contentStart := off + 1
					contentEnd := off + len(lit)
					if terminatedLiteral(lit) {
						contentEnd = off + len(lit) - 1
					}
					if end < contentStart || end > contentEnd {
						return "", sourcemap.Range{}, false
					}
					rng := sourcemap.Range{Start: sourcemap.At(source, contentStart), End: sourcemap.At(source, contentEnd)}
					return source[contentStart:end], rng, true
				}
				if state != 3 {
					state = 0
				}
			} else {
				state = 0
			}
		case token.SEMICOLON:
			if state == 1 || state == 2 {
				state = 0
			}
		case token.COMMENT:
		default:
			if state == 1 || state == 2 {
				state = 0
			}
		}
	}
}
func (s *Server) packageMembers(uri, source string, start int, ctx *completionContext) {
	dot := start - 1
	recvStart := identifierStart(source, dot)
	receiver := source[recvStart:dot]
	if receiver == "" {
		return
	}
	f := s.completionFile(uri)
	if f == nil {
		return
	}
	path := f.ImportNames[receiver]
	if f.Info != nil && f.Package != nil {
		pos := f.Token.Pos(min(start, f.Token.Size()))
		scope := f.Package.Scope().Innermost(pos)
		for _, sc := range f.Info.Scopes {
			if inner := sc.Innermost(pos); inner != nil && (scope == nil || inner.Pos() >= scope.Pos() && inner.End() <= scope.End()) {
				scope = inner
			}
		}
		if scope != nil {
			if _, o := scope.LookupParent(receiver, pos); o != nil {
				if imported, ok := o.(*types.PkgName); ok {
					path = imported.Imported().Path()
				} else {
					return
				}
			}
		}
	}
	var importEdits []any
	if path == "" {
		for candidate, name := range projectPackages(f.Engine) {
			if candidate != f.PackagePath && name == receiver {
				if path != "" {
					return
				}
				path = candidate
			}
		}
		if path == "" {
			// Standard library auto-import, like gopls: an unimported
			// selector whose name unambiguously names a std package
			// (fmt, http, os, ...) completes its members and adds the
			// import on accept.
			if stdPath, ok := s.stdPathForName(receiver); ok {
				path = stdPath
			}
		}
		if path == "" {
			return
		}
		importEdits = sourceImport(source, path)
		if len(importEdits) == 0 {
			return
		}
	}
	pkg := f.Engine.Imported[path]
	if pkg == nil || len(pkg.Scope().Names()) == 0 {
		if stdPkg := s.stdPackage(path); stdPkg != nil {
			pkg = stdPkg
		}
	}
	if path != "" && (pkg == nil || len(pkg.Scope().Names()) == 0) {
		// The import is written but resolves to nothing (usually a wrong
		// path for a local package; an unresolvable import still leaves an
		// empty placeholder in the engine). Fall back to a local package
		// with the same name and offer to fix the import instead of going
		// silent.
		fallback := ""
		for candidate, name := range projectPackages(f.Engine) {
			if candidate != f.PackagePath && name == receiver {
				if fallback != "" {
					fallback = ""
					break
				}
				fallback = candidate
			}
		}
		if fallback == "" || fallback == path {
			return
		}
		importEdits = replaceImport(source, path, fallback)
		if len(importEdits) == 0 {
			return
		}
		path = fallback
		pkg = f.Engine.Imported[path]
	}
	if pkg == nil {
		return
	}
	for _, name := range pkg.Scope().Names() {
		o := pkg.Scope().Lookup(name)
		if !o.Exported() {
			continue
		}
		original := sourceName(f, o, name)
		if !strings.HasPrefix(original, ctx.Query) && !strings.HasPrefix(name, ctx.Query) && !(hasChinese(original) && MatchPinyin(original, ctx.Query)) {
			continue
		}
		kind := 6
		if _, ok := o.(*types.Func); ok {
			kind = 3
		}
		item := obj(completionItem(original, insertionName(uri, name, original), types.ObjectString(o, func(p *types.Package) string { return p.Name() }), kind, ctx))
		if len(importEdits) > 0 {
			item["additionalTextEdits"] = importEdits
		}
		ctx.Items = append(ctx.Items, item)
	}
}

func projectPackages(engine *compiler.Engine) map[string]string {
	packages := map[string]string{}
	for _, in := range engine.Inputs {
		a, _ := parser.ParseFile(token.NewFileSet(), in.Name, in.Source, parser.PackageClauseOnly)
		if a != nil && a.Name != nil && a.Name.Name != "" && a.Name.Name != "main" && a.Name.Name != "_" {
			packages[in.PackagePath] = a.Name.Name
		}
	}
	for _, f := range engine.CheckedFiles {
		if f.PackagePath != engine.RuntimePath && f.Package != nil && f.Package.Name() != "main" {
			packages[f.PackagePath] = f.Package.Name()
		}
	}
	return packages
}

// sourceImport is the auto-import edit for completion: it adds path
// through the same grouped-block rendering as the add-import quickfix,
// so repeated auto-imports merge into one import ( ... ) block
// instead of stacking single-line imports.
func sourceImport(source, path string) []any {
	return addImportEdit(source, path, "")
}

// replaceImport rewrites the path of the import spec that brings in `bad` to
// `good`, so accepting a member completion can fix a wrong import instead of
// adding a second import next to the broken one.
func replaceImport(source, bad, good string) []any {
	fs := token.NewFileSet()
	a, err := parser.ParseFile(fs, "source.goo", source, parser.ImportsOnly)
	if err != nil || a == nil {
		return nil
	}
	for _, im := range a.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		if p != bad {
			continue
		}
		tf := fs.File(a.Pos())
		start := tf.Offset(im.Path.Pos())
		end := tf.Offset(im.Path.End())
		return []any{map[string]any{"range": sourcemap.Range{Start: sourcemap.At(source, start), End: sourcemap.At(source, end)}, "newText": strconv.Quote(good)}}
	}
	return nil
}
func (s *Server) localPackages(uri, source string, ctx *completionContext) {
	if ctx.Query == "" {
		return
	}
	f := s.completionFile(uri)
	if f == nil {
		return
	}
	packages := projectPackages(f.Engine)
	paths := []string{}
	for path := range packages {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		name := packages[path]
		if path == f.PackagePath || !strings.HasPrefix(name, ctx.Query) {
			continue
		}
		imported := false
		for _, p := range f.ImportNames {
			if path == p {
				imported = true
				break
			}
		}
		if imported {
			continue
		}
		edits := sourceImport(source, path)
		if len(edits) == 0 {
			continue
		}
		item := obj(completionItem(name, name, path, 9, ctx))
		item["additionalTextEdits"] = edits
		ctx.Items = append(ctx.Items, item)
	}
}
