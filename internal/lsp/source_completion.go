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
func (s *Server) sourceCompletions(uri string, position sourcemap.Position) *completionContext {
	source := s.source(uri)
	end := sourcemap.Offset(source, position)
	start := identifierStart(source, end)
	ctx := &completionContext{Query: source[start:end], Range: sourcemap.Range{Start: sourcemap.At(source, start), End: position}, Items: []any{}}
	if !completionCode(source, end) {
		return ctx
	}
	if checked := s.completions(uri, position); checked != nil {
		ctx.Items = append(ctx.Items, checked.Items...)
	}
	member := start > 0 && source[start-1] == '.'
	if member {
		s.packageMembers(uri, source, start, ctx)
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
			return false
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
			return
		}
		importEdits = sourceImport(source, path)
		if len(importEdits) == 0 {
			return
		}
	}
	pkg := f.Engine.Imported[path]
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
