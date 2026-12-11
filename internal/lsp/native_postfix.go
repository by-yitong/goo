// Postfix completions: `expr.var` expands a standalone expression
// statement into a variable declaration (`var <name> = <expr>`). The
// variable name is a snippet tabstop, inferred from the expression when
// possible (a call to 获取数据 suggests 数据); it falls back to `a`.
package lsp

import (
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"goo/internal/sourcemap"
	syntax "goo/internal/syntax"
)

// varPostfixItem returns the `.var` postfix completion item when the caret
// sits after `.var` (or a prefix of it, or just `.`) on a standalone
// expression statement, and nil otherwise. The item is a snippet whose
// text edit replaces the whole statement (expression plus `.var`) with
// `var <name> = <expression>`.
func (s *Server) varPostfixItem(uri, source string, start, end int, position sourcemap.Position, ctx *completionContext) any {
	query := ctx.Query
	if query != "" && !strings.HasPrefix("var", query) {
		return nil
	}
	// A real member named var cannot exist (`var` is a keyword), but if
	// one ever shows up in the list, the member wins over the postfix.
	for _, v := range ctx.Items {
		if text(obj(v)["label"]) == "var" {
			return nil
		}
	}
	dot := start - 1
	if dot < 0 || dot >= len(source) || source[dot] != '.' {
		return nil
	}
	expr, exprStart, exprEnd, file := varStatementExpr(source, dot, end)
	if expr == nil {
		return nil
	}
	if !s.varReceiverIsValue(uri, dot, expr, file) {
		return nil
	}
	name := inferVarName(expr)
	exprText := strings.TrimSpace(source[exprStart:exprEnd])
	sortText := "1var"
	if query != "" {
		sortText = "0var"
	}
	// A multi-value call (http.Get returns (*Response, error)) needs
	// one variable per value: `var a = http.Get("")` would not
	// compile, `var a, err = http.Get("")` does.
	names := []string{name}
	if tuple := s.varTupleTypes(uri, dot); len(tuple) > 1 {
		for _, t := range tuple[1:] {
			if types.Identical(t, types.Universe.Lookup("error").Type()) {
				names = append(names, "err")
			} else {
				names = append(names, string(rune('a'+len(names))))
			}
		}
	}
	decl := make([]string, len(names))
	for i, n := range names {
		decl[i] = "${" + strconv.Itoa(i+1) + ":" + n + "}"
	}
	item := map[string]any{
		"label":         "var",
		"kind":          15,
		"detail":        "声明变量",
		"documentation": map[string]any{"kind": "plaintext", "value": "展开为 var " + strings.Join(names, ", ") + " = " + exprText + "，名字可直接修改"},
		// VS Code filters against the text covered by the edit range
		// (the whole expression), so filterText must be that text
		// plus the label or the item is filtered out client-side.
		"filterText":       source[exprStart:dot] + ".var",
		"sortText":         sortText,
		"textEdit":         map[string]any{"range": sourcemap.Range{Start: sourcemap.At(source, exprStart), End: position}, "newText": "var " + strings.Join(decl, ", ") + " = " + exprText},
		"insertTextFormat": 2,
	}
	if edits := s.postfixImportEdits(source, expr, file); len(edits) > 0 {
		item["additionalTextEdits"] = edits
	}
	return item
}

// exprTypeAt returns the analysed type of the expression ending at
// dot, or nil when the analysis does not know it.
func (s *Server) exprTypeAt(uri string, dot int) types.Type {
	f := s.completionFile(uri)
	if f == nil || f.Info == nil || dot > f.Token.Size() {
		return nil
	}
	pos := f.Token.Pos(dot)
	for x, tv := range f.Info.Types {
		if x.End() == pos {
			return tv.Type
		}
	}
	return nil
}

// varTupleTypes returns the value types of the expression ending at
// dot when it is multi-valued, from the last analysis.
func (s *Server) varTupleTypes(uri string, dot int) []types.Type {
	tuple, ok := s.exprTypeAt(uri, dot).(*types.Tuple)
	if !ok || tuple.Len() <= 1 {
		return nil
	}
	out := make([]types.Type, tuple.Len())
	for i := range out {
		out[i] = tuple.At(i).Type()
	}
	return out
}

// postfixImportEdits adds the import when a postfix expansion calls
// into an unimported standard package (`io.ReadAll(...).catch` with
// no io import yet), mirroring member auto-import.
func (s *Server) postfixImportEdits(source string, expr ast.Expr, file *ast.File) []any {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return nil
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || (file != nil && importNamesOf(file)[pkg.Name]) {
		return nil
	}
	if path, ok := s.stdPathForName(pkg.Name); ok {
		return sourceImport(source, path)
	}
	return nil
}

// catchPostfixItem returns the `.catch` postfix completion item when
// the caret sits after `.catch` (or a prefix of it, or just `.`) on a
// standalone call statement: `io.ReadAll(body).catch` expands to
// `all := io.ReadAll(body) catch (err) { ... }` with the variable
// name as first tabstop and the caret landing in the catch body.
func (s *Server) catchPostfixItem(uri, source string, start, end int, position sourcemap.Position, ctx *completionContext) any {
	query := ctx.Query
	if query != "" && !strings.HasPrefix("catch", query) {
		return nil
	}
	dot := start - 1
	if dot < 0 || dot >= len(source) || source[dot] != '.' {
		return nil
	}
	expr, exprStart, exprEnd, file := varStatementExpr(source, dot, end)
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return nil
	}
	// When the analysis knows the call's results and they are not
	// (value..., error), catch has nothing to catch. Unknown
	// (unimported package, stale analysis) still offers it.
	if t := s.exprTypeAt(uri, dot); t != nil {
		tuple, ok := t.(*types.Tuple)
		if !ok || tuple.Len() < 2 ||
			!types.Identical(tuple.At(tuple.Len()-1).Type(), types.Universe.Lookup("error").Type()) {
			return nil
		}
	}
	name := inferVarName(call)
	exprText := strings.TrimSpace(source[exprStart:exprEnd])
	sortText := "1catch"
	if query != "" {
		sortText = "0catch"
	}
	item := map[string]any{
		"label":            "catch",
		"kind":             15,
		"detail":           "catch 错误",
		"documentation":    map[string]any{"kind": "plaintext", "value": "展开为 " + name + " := " + exprText + " catch (err) { ... }"},
		"filterText":       source[exprStart:dot] + ".catch",
		"sortText":         sortText,
		"textEdit":         map[string]any{"range": sourcemap.Range{Start: sourcemap.At(source, exprStart), End: position}, "newText": "${1:" + name + "} := " + exprText + " catch (${2:err}) {\n\t$0\n}"},
		"insertTextFormat": 2,
	}
	if edits := s.postfixImportEdits(source, expr, file); len(edits) > 0 {
		item["additionalTextEdits"] = edits
	}
	return item
}

// varStatementExpr parses the source with the `.var` suffix (dot..end)
// removed and returns the expression of the standalone statement whose
// expression ends at (or just before, with only whitespace between) dot,
// along with the expression's offsets and the parsed file (for import
// lookup). It returns nil when the caret is not on a standalone
// expression statement: inside a call argument, an assignment, a return,
// an if condition, a go/defer statement, and so on.
func varStatementExpr(source string, dot, end int) (ast.Expr, int, int, *ast.File) {
	stripped := source[:dot] + source[end:]
	fset := token.NewFileSet()
	file, _, _ := syntax.Parse(fset, "var.goo", []byte(stripped))
	if file == nil {
		return nil, 0, 0, nil
	}
	tf := fset.File(file.Pos())
	if tf == nil {
		return nil, 0, 0, file
	}
	var best *ast.ExprStmt
	bestEnd := -1
	ast.Inspect(file, func(n ast.Node) bool {
		stmt, ok := n.(*ast.ExprStmt)
		if !ok {
			return true
		}
		xEnd := tf.Offset(stmt.X.End())
		if xEnd > dot || xEnd <= bestEnd {
			return true
		}
		if strings.Trim(stripped[xEnd:dot], " \t\r\n") != "" {
			return true
		}
		best = stmt
		bestEnd = xEnd
		return true
	})
	if best == nil {
		return nil, 0, 0, file
	}
	return best.X, tf.Offset(best.X.Pos()), tf.Offset(best.X.End()), file
}

// varReceiverIsValue reports whether the expression ending at dot is a
// value (not a package or a type). It uses the last analysis when it can
// find the expression there, and falls back to syntactic rules.
func (s *Server) varReceiverIsValue(uri string, dot int, expr ast.Expr, file *ast.File) bool {
	f := s.completionFile(uri)
	if f != nil && f.Info != nil && dot <= f.Token.Size() {
		pos := f.Token.Pos(dot)
		isValue, isType := false, false
		for x, tv := range f.Info.Types {
			if x.End() == pos {
				if tv.IsValue() {
					isValue = true
				}
				if tv.IsType() {
					isType = true
				}
			}
		}
		if isValue {
			return true
		}
		if isType {
			return false
		}
	}
	switch x := expr.(type) {
	case *ast.CallExpr:
		return true
	case *ast.Ident:
		if f != nil {
			if _, ok := f.ImportNames[x.Name]; ok {
				return false
			}
			if f.Package != nil {
				if obj := f.Package.Scope().Lookup(x.Name); obj != nil {
					if _, isType := obj.(*types.TypeName); isType {
						return false
					}
				}
			}
		} else if file != nil && importNamesOf(file)[x.Name] {
			return false
		}
		return true
	default:
		return true
	}
}

// importNamesOf returns the local names of the packages imported by file
// (explicit alias, or the last path element). It is a fallback for when
// no analysis is available yet.
func importNamesOf(file *ast.File) map[string]bool {
	names := map[string]bool{}
	if file == nil {
		return names
	}
	for _, im := range file.Imports {
		if im.Name != nil {
			if im.Name.Name != "_" && im.Name.Name != "." {
				names[im.Name.Name] = true
			}
			continue
		}
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		if i := strings.LastIndex(p, "/"); i >= 0 {
			p = p[i+1:]
		}
		if p != "" {
			names[p] = true
		}
	}
	return names
}

// inferVarName derives a variable name from an expression: a call
// suggests its function name with a leading verb stripped (获取数据 ->
// 数据, getData -> data); a field access suggests the field name; anything
// else falls back to `a`.
func inferVarName(expr ast.Expr) string {
	switch x := expr.(type) {
	case *ast.CallExpr:
		name := callFuncName(x.Fun)
		if name == "" {
			return "a"
		}
		if stripped := stripVarVerb(name); stripped != "" {
			return lowerFirst(stripped)
		}
		return "a"
	case *ast.SelectorExpr:
		return lowerFirst(x.Sel.Name)
	default:
		return "a"
	}
}

// callFuncName returns the function name of a call: `f` for f(),
// `g` for pkg.g() and `m` for v.m().
func callFuncName(fun ast.Expr) string {
	switch x := fun.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	default:
		return ""
	}
}

// varNameVerbsCN / varNameVerbsEN are leading verbs stripped from a called
// function name when inferring a variable name. The longest match wins.
var varNameVerbsCN = []string{
	"获取", "生成", "创建", "计算", "查找", "加载", "查询", "构建", "解析", "转换", "获得", "得到",
	"取", "读", "拿", "查", "搜",
}

var varNameVerbsEN = []string{
	"generate", "compute", "create", "fetch", "query", "build", "parse",
	"load", "find", "read", "make", "get",
}

// stripVarVerb strips a leading verb from a function name (获取数据 ->
// 数据, getData -> data). It returns the name unchanged when it has no
// verb prefix, and "" when the name is just a verb.
func stripVarVerb(name string) string {
	best := 0
	for _, v := range varNameVerbsCN {
		if strings.HasPrefix(name, v) && len(v) > best {
			best = len(v)
		}
	}
	if best > 0 {
		return name[best:]
	}
	lower := strings.ToLower(name)
	best = 0
	for _, v := range varNameVerbsEN {
		if strings.HasPrefix(lower, v) && len(v) > best {
			best = len(v)
		}
	}
	if best > 0 {
		return name[best:]
	}
	return name
}

// lowerFirst lowercases the first rune (Go local-variable convention;
// a no-op for Chinese).
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToLower(r)) + s[n:]
}
