package lsp

import (
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"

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
	if ictx := s.importPathCompletions(uri, source, end); ictx != nil {
		return ictx
	}
	if !completionCode(source, end) {
		return ctx
	}
	if checked := s.completions(uri, position); checked != nil {
		ctx.Items = append(ctx.Items, checked.Items...)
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
		return ctx
	}
	keywords := []string{"break", "case", "chan", "const", "continue", "default", "defer", "else", "fallthrough", "for", "func", "go", "goto", "if", "import", "interface", "map", "package", "range", "return", "select", "struct", "switch", "type", "var"}
	if strings.HasSuffix(uri, ".goo") {
		keywords = append(keywords, "pub", "catch", "yield", "Json", "null")
	}
	if !hasPackage(source) {
		keywords = []string{"package"}
	}
	for _, name := range keywords {
		if strings.HasPrefix(name, ctx.Query) {
			ctx.Items = append(ctx.Items, completionItem(name, name, "Go keyword", 14, ctx))
		}
	}
	if hasPackage(source) {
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
	s.localPackages(uri, source, ctx)
	return ctx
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
	f := s.completionFile(uri)
	if f == nil {
		return nil
	}
	paths := map[string]bool{}
	names := projectPackages(f.Engine)
	for path := range names {
		paths[path] = true
	}
	for path := range f.Engine.Imported {
		paths[path] = true
	}
	sorted := []string{}
	for path := range paths {
		if path == f.PackagePath {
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
		name := names[path]
		if name == "" {
			if pkg := f.Engine.Imported[path]; pkg != nil {
				name = pkg.Name()
			}
		}
		ctx.Items = append(ctx.Items, completionItem(path, path, name, 9, ctx))
	}
	return ctx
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
	before := len(ctx.Items)
	var f *compiler.File
	var path string
	var pkg *types.Package
	var receiver string
	defer func() {
		if len(ctx.Items) != before {
			return
		}
		infoNil := f == nil || f.Info == nil
		packageNil := f == nil || f.Package == nil
		pkgNil := pkg == nil
		scopeNames := -1
		if pkg != nil {
			scopeNames = len(pkg.Scope().Names())
		}
		importedCount := -1
		if f != nil && f.Engine != nil {
			importedCount = len(f.Engine.Imported)
		}
		s.logMessage("packageMembers empty: receiver=%q path=%q fileNil=%v infoNil=%v packageNil=%v pkgNil=%v scopeNames=%d importedCount=%d", receiver, path, f == nil, infoNil, packageNil, pkgNil, scopeNames, importedCount)
	}()
	dot := start - 1
	recvStart := identifierStart(source, dot)
	receiver = source[recvStart:dot]
	if receiver == "" {
		return
	}
	f = s.completionFile(uri)
	if f == nil {
		return
	}
	path = f.ImportNames[receiver]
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
			return
		}
		importEdits = sourceImport(source, path)
		if len(importEdits) == 0 {
			return
		}
	}
	pkg = f.Engine.Imported[path]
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
func sourceImport(source, path string) []any {
	fs := token.NewFileSet()
	a, _ := parser.ParseFile(fs, "source.goo", source, parser.ImportsOnly)
	if a == nil || a.Name == nil || !a.Name.End().IsValid() {
		return nil
	}
	for _, im := range a.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		if p == path {
			return nil
		}
	}
	at := sourcemap.At(source, fs.File(a.Pos()).Offset(a.Name.End()))
	return []any{map[string]any{"range": sourcemap.Range{Start: at, End: at}, "newText": "\n\nimport " + strconv.Quote(path) + "\n"}}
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
