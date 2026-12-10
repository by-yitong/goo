// Native implementations of the small LSP methods: foldingRange,
// documentHighlight, selectionRange and signatureHelp.
//
// These work directly on the .goo analysis (AST + types.Info + Engine),
// so positions are source positions and need no sourcemap round trip.
// A handler returns false whenever it cannot answer, and the request is
// answered with the method-appropriate empty result.
package lsp

import (
	"bytes"
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

func init() {
	registerNative("textDocument/foldingRange", nativeFoldingRange)
	registerNative("textDocument/documentHighlight", nativeDocumentHighlight)
	registerNative("textDocument/selectionRange", nativeSelectionRange)
	registerNative("textDocument/signatureHelp", nativeSignatureHelp)
}

// nativeDoc is the shared input of the small native handlers: the analysed
// file plus the document text the client sent (which may be newer than the
// last analysis, but handle() already waited for a fresh analysis).
type nativeDoc struct {
	f      *compiler.File
	source string
}

func nativeDocOf(s *Server, m Message) (nativeDoc, bool) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	if uri == "" {
		return nativeDoc{}, false
	}
	f := s.completionFile(uri)
	if f == nil || f.AST == nil || f.Token == nil {
		return nativeDoc{}, false
	}
	source := s.Documents[Path(uri)]
	if source == "" {
		source = f.Source
	}
	return nativeDoc{f: f, source: source}, true
}

func (d nativeDoc) at(pos token.Pos) sourcemap.Position {
	return sourcemap.At(d.source, d.f.Token.Offset(pos))
}

func (d nativeDoc) rng(start, end token.Pos) sourcemap.Range {
	return sourcemap.Range{Start: d.at(start), End: d.at(end)}
}

// identEndOff returns the end offset of the identifier starting at start.
// Lowering may have renamed the identifier in the AST (Goo_ prefix), so the
// AST node's End() overshoots the source spelling; scanning the source text
// gives the real span.
func identEndOff(source string, start int) int {
	end := start
	for end < len(source) {
		r, n := utf8.DecodeRuneInString(source[end:])
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			end += n
		} else {
			break
		}
	}
	return end
}

func identSpan(d nativeDoc, id *ast.Ident) (int, int) {
	start := d.f.Token.Offset(id.Pos())
	return start, identEndOff(d.source, start)
}

// nodeOffsets returns the source byte range of n, or ok=false when the node
// is synthetic (NoPos) or outside the source text.
func nodeOffsets(d nativeDoc, n ast.Node) (int, int, bool) {
	if n == nil || !n.Pos().IsValid() || !n.End().IsValid() {
		return 0, 0, false
	}
	start := d.f.Token.Offset(n.Pos())
	end := d.f.Token.Offset(n.End())
	if start < 0 || end < start || end > len(d.source) {
		return 0, 0, false
	}
	if _, ok := n.(*ast.Ident); ok {
		end = identEndOff(d.source, start)
	}
	return start, end, true
}

// ---------------------------------------------------------------------------
// foldingRange
// ---------------------------------------------------------------------------

func nativeFoldingRange(s *Server, m Message) (bool, error) {
	d, ok := nativeDocOf(s, m)
	if !ok {
		return false, nil
	}
	type fold struct {
		start, end int
		kind       string
	}
	seen := map[[2]int]bool{}
	folds := []fold{}
	add := func(startPos, endPos token.Pos, kind string) {
		if !startPos.IsValid() || !endPos.IsValid() {
			return
		}
		sl := d.f.Token.Position(startPos).Line - 1
		el := d.f.Token.Position(endPos).Line - 1
		if el <= sl {
			return
		}
		if key := [2]int{sl, el}; seen[key] {
			return
		} else {
			seen[key] = true
		}
		folds = append(folds, fold{sl, el, kind})
	}
	ast.Inspect(d.f.AST, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BlockStmt:
			add(n.Lbrace, n.Rbrace, "")
		case *ast.StructType:
			if n.Fields != nil {
				add(n.Fields.Opening, n.Fields.Closing, "")
			}
		case *ast.InterfaceType:
			if n.Methods != nil {
				add(n.Methods.Opening, n.Methods.Closing, "")
			}
		case *ast.CompositeLit:
			add(n.Lbrace, n.Rbrace, "")
		case *ast.GenDecl:
			if n.Lparen.IsValid() {
				kind := ""
				if n.Tok == token.IMPORT {
					kind = "imports"
				}
				add(n.Lparen, n.Rparen, kind)
			}
		}
		return true
	})
	// Named-parameter groups { ... } in declarations.
	for _, g := range d.f.Ext.Groups {
		add(g.Open, g.Close, "")
	}
	// Multi-line comments (block comments and runs of line comments).
	for _, cg := range d.f.AST.Comments {
		add(cg.Pos(), cg.End(), "comment")
	}
	sort.Slice(folds, func(i, j int) bool {
		if folds[i].start != folds[j].start {
			return folds[i].start < folds[j].start
		}
		return folds[i].end < folds[j].end
	})
	out := []any{}
	for _, f := range folds {
		m := map[string]any{"startLine": f.start, "endLine": f.end}
		if f.kind != "" {
			m["kind"] = f.kind
		}
		out = append(out, m)
	}
	return true, s.replyResult(m, out)
}

// ---------------------------------------------------------------------------
// documentHighlight
// ---------------------------------------------------------------------------

func nativeDocumentHighlight(s *Server, m Message) (bool, error) {
	d, ok := nativeDocOf(s, m)
	if !ok {
		return false, nil
	}
	params := obj(m["params"])
	off := sourcemap.Offset(d.source, decodePosition(params["position"]))
	if d.f.Info == nil {
		return nativeHighlightLexical(s, m, d, off)
	}
	// Find the object denoted by the identifier under the cursor.
	var target types.Object
	contains := func(id *ast.Ident) bool {
		start, end := identSpan(d, id)
		return start <= off && off <= end
	}
	for id, o := range d.f.Info.Defs {
		if o != nil && contains(id) {
			target = o
			break
		}
	}
	if target == nil {
		for id, o := range d.f.Info.Uses {
			if o != nil && contains(id) {
				target = o
				break
			}
		}
	}
	if target == nil {
		return false, nil
	}
	// Declarations and write operations are kind Write (3); other uses are
	// kind Read (2).
	written := map[token.Pos]bool{}
	for id := range d.f.Info.Defs {
		written[id.Pos()] = true
	}
	// markWrite records the identifier actually written by a write
	// through x (assignment LHS, ++/-- operand, range variable): a bare
	// identifier, the field of a selector, or the base of a *-chain.
	// An index base or a selector base is only read, never written:
	// in 列表[0] += 1 the slice header is read, in 盒.值++ the
	// variable 盒 is read; only 值 (or *指针's 指针) is written.
	markWrite := func(x ast.Expr) {
	unwrap:
		for {
			switch v := x.(type) {
			case *ast.ParenExpr:
				x = v.X
			case *ast.StarExpr:
				x = v.X
			default:
				break unwrap
			}
		}
		switch v := x.(type) {
		case *ast.Ident:
			written[v.Pos()] = true
		case *ast.SelectorExpr:
			written[v.Sel.Pos()] = true
		}
	}
	ast.Inspect(d.f.AST, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				markWrite(lhs)
			}
		case *ast.IncDecStmt:
			markWrite(n.X)
		case *ast.RangeStmt:
			// for k = range ... assigns to k on every iteration; with
			// := the key/value are definitions, already marked above.
			if n.Key != nil {
				markWrite(n.Key)
			}
			if n.Value != nil {
				markWrite(n.Value)
			}
		case *ast.CompositeLit:
			// A struct literal initialises its fields: 盒子{值: 1}
			// writes 值. Map keys are reads, so only mark when the
			// literal's type is a struct.
			if t := d.f.Info.TypeOf(n); t != nil {
				if _, isStruct := t.Underlying().(*types.Struct); isStruct {
					for _, e := range n.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							if id, ok := kv.Key.(*ast.Ident); ok {
								written[id.Pos()] = true
							}
						}
					}
				}
			}
		}
		return true
	})
	type hit struct {
		start, end int
		kind       int
	}
	hits := []hit{}
	seen := map[token.Pos]bool{}
	collect := func(id *ast.Ident, o types.Object) {
		if o != target || seen[id.Pos()] {
			return
		}
		seen[id.Pos()] = true
		start, end := identSpan(d, id)
		kind := 2
		if written[id.Pos()] {
			kind = 3
		}
		hits = append(hits, hit{start, end, kind})
	}
	for id, o := range d.f.Info.Defs {
		collect(id, o)
	}
	for id, o := range d.f.Info.Uses {
		collect(id, o)
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].start < hits[j].start })
	out := []any{}
	for _, h := range hits {
		out = append(out, map[string]any{
			"range": sourcemap.Range{Start: sourcemap.At(d.source, h.start), End: sourcemap.At(d.source, h.end)},
			"kind":  h.kind,
		})
	}
	return true, s.replyResult(m, out)
}

// nativeHighlightLexical is the fallback when there is no type info: match
// by name only, all occurrences kind Read.
func nativeHighlightLexical(s *Server, m Message, d nativeDoc, off int) (bool, error) {
	name := ""
	start := off
	for start > 0 {
		r, n := utf8.DecodeLastRuneInString(d.source[:start])
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			start -= n
		} else {
			break
		}
	}
	end := identEndOff(d.source, start)
	if end == start {
		return false, nil
	}
	name = d.source[start:end]
	if off < start || off > end {
		return false, nil
	}
	type hit struct{ start, end int }
	hits := []hit{}
	ast.Inspect(d.f.AST, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if id.Name == name || strings.TrimPrefix(id.Name, "Goo_") == name {
				a, b := identSpan(d, id)
				hits = append(hits, hit{a, b})
			}
		}
		return true
	})
	sort.Slice(hits, func(i, j int) bool { return hits[i].start < hits[j].start })
	out := []any{}
	for _, h := range hits {
		out = append(out, map[string]any{
			"range": sourcemap.Range{Start: sourcemap.At(d.source, h.start), End: sourcemap.At(d.source, h.end)},
			"kind":  2,
		})
	}
	return true, s.replyResult(m, out)
}

// ---------------------------------------------------------------------------
// selectionRange
// ---------------------------------------------------------------------------

func nativeSelectionRange(s *Server, m Message) (bool, error) {
	d, ok := nativeDocOf(s, m)
	if !ok {
		return false, nil
	}
	params := obj(m["params"])
	positions := []any{}
	if ps, ok := params["positions"].([]any); ok {
		positions = ps
	} else if p, ok := params["position"]; ok {
		positions = []any{p}
	}
	out := []any{}
	for _, p := range positions {
		off := sourcemap.Offset(d.source, decodePosition(p))
		// ast.Inspect visits parents before children, so the collected
		// chain runs outer -> inner; reverse it below.
		type span struct{ start, end int }
		chain := []span{}
		add := func(n ast.Node) {
			start, end, ok := nodeOffsets(d, n)
			if !ok {
				return
			}
			if start <= off && off <= end {
				chain = append(chain, span{start, end})
			}
		}
		ast.Inspect(d.f.AST, func(n ast.Node) bool {
			add(n)
			return true
		})
		// Catch blocks live outside the main tree: Ext.Catch bodies are
		// only reachable through the map, and lowering consumes the
		// ParenExpr that owns the catch (its RHS is replaced by a
		// synthetic expression), so neither the catch expression nor
		// its body is reliably in the tree above. Walk them here so a
		// cursor inside a catch block gets the full chain.
		for paren, c := range d.f.Ext.Catch {
			add(paren)
			if c.Name != nil {
				add(c.Name)
			}
			if c.Body != nil {
				ast.Inspect(c.Body, func(n ast.Node) bool {
					add(n)
					return true
				})
			}
		}
		// The union mixes the lowered tree with the source catch
		// subtree, so order it outer -> inner by span size instead of
		// relying on visit order (map iteration is random).
		sort.SliceStable(chain, func(i, j int) bool {
			li, lj := chain[i].end-chain[i].start, chain[j].end-chain[j].start
			if li != lj {
				return li > lj
			}
			return chain[i].start < chain[j].start
		})
		if len(chain) == 0 {
			return false, nil
		}
		inner := []span{}
		for i := len(chain) - 1; i >= 0; i-- {
			if len(inner) > 0 && inner[len(inner)-1] == chain[i] {
				continue // identical range to the inner node: keep innermost
			}
			inner = append(inner, chain[i])
		}
		var cur any
		for i := len(inner) - 1; i >= 0; i-- {
			r := sourcemap.Range{Start: sourcemap.At(d.source, inner[i].start), End: sourcemap.At(d.source, inner[i].end)}
			node := map[string]any{"range": r}
			if cur != nil {
				node["parent"] = cur
			}
			cur = node
		}
		out = append(out, cur)
	}
	return true, s.replyResult(m, out)
}

// ---------------------------------------------------------------------------
// signatureHelp
// ---------------------------------------------------------------------------

// sigParam is one declared parameter of a goo function, in declaration order.
type sigParam struct {
	name  string
	named bool
}

func nativeSignatureHelp(s *Server, m Message) (bool, error) {
	d, ok := nativeDocOf(s, m)
	if !ok {
		return false, nil
	}
	params := obj(m["params"])
	off := sourcemap.Offset(d.source, decodePosition(params["position"]))
	// Innermost call whose parentheses (or trailing block) contain the cursor.
	// Walk f.Original, not f.AST: lowering rewrites result-returning calls
	// with named arguments into an IIFE wrapper with NoPos parentheses, but
	// the original call node keeps its real parens and KeyValueExpr args.
	var best *ast.CallExpr
	bestSpan := 0
	bestTrailing := false
	for _, x := range d.f.Original {
		c, ok := x.(*ast.CallExpr)
		if !ok || !c.Lparen.IsValid() || !c.Rparen.IsValid() {
			continue
		}
		lp := d.f.Token.Offset(c.Lparen)
		rp := d.f.Token.Offset(c.Rparen)
		inside, trailing := false, false
		if lp < off && off <= rp {
			inside = true
		} else if lit, ok := d.f.Ext.Trailing[c]; ok {
			if ls, le, ok2 := nodeOffsets(d, lit); ok2 && ls <= off && off <= le {
				inside, trailing = true, true
			}
		}
		if inside && (best == nil || rp-lp < bestSpan) {
			best, bestSpan, bestTrailing = c, rp-lp, trailing
		}
	}
	if best == nil {
		return false, nil
	}
	// Unwrap an explicit generic instantiation: F[T](...),
	// pkg.F[T, U](...). callSource only understands a bare Ident or
	// SelectorExpr, so resolve the unwrapped call and keep the type
	// arguments to substitute into the signature.
	fun := best.Fun
	var typeArgExprs []ast.Expr
	switch x := fun.(type) {
	case *ast.IndexExpr:
		typeArgExprs = []ast.Expr{x.Index}
		fun = x.X
	case *ast.IndexListExpr:
		typeArgExprs = x.Indices
		fun = x.X
	}
	unwrapped := *best
	unwrapped.Fun = fun
	fn := callSource(d.f, &unwrapped)
	if fn == nil {
		// Not a goo function: resolve the call target through
		// types.Info instead, so standard library and other external
		// calls (fmt.Println, builtins, method values) still get a
		// signature instead of declining.
		if result, ok := nativeTypesSignatureHelp(s, d, fun, typeArgExprs, best, bestTrailing, off); ok {
			return true, s.replyResult(m, result)
		}
		return false, nil
	}
	subst := map[string]string{}
	if len(typeArgExprs) > 0 && fn.Decl.Type.TypeParams != nil {
		i := 0
		for _, field := range fn.Decl.Type.TypeParams.List {
			for _, name := range field.Names {
				if i >= len(typeArgExprs) {
					break
				}
				subst[name.Name] = renderTypeArg(typeArgExprs[i])
				i++
			}
		}
	}
	// Declared parameters in order; the named group comes last.
	plist := []sigParam{}
	for _, field := range fn.Decl.Type.Params.List {
		_, named := fn.File.Ext.Named[field]
		for _, name := range field.Names {
			plist = append(plist, sigParam{name.Name, named})
		}
	}
	active := 0
	if bestTrailing {
		active = len(plist) - 1
	} else {
		active = nativeActiveParameter(d.source, d.f.Token.Offset(best.Lparen), off, plist)
	}
	if active < 0 {
		active = 0
	}
	if len(plist) > 0 && active >= len(plist) {
		active = len(plist) - 1
	}
	paramsOut := []any{}
	for _, p := range plist {
		paramsOut = append(paramsOut, map[string]any{"label": p.name})
	}
	sig := map[string]any{"label": nativeGenericSignature(fn, subst), "parameters": paramsOut}
	result := map[string]any{
		"signatures":      []any{sig},
		"activeSignature": 0,
		"activeParameter": active,
	}
	return true, s.replyResult(m, result)
}

// nativeTypesSignatureHelp answers signature help for a call the goo
// engine cannot resolve (callSource returned nil): standard library
// and other external functions, universe builtins, and function values
// held in variables. The call target is resolved through types.Info,
// so fmt.Println( reports its fmt signature instead of declining.
// Generic calls with explicit type arguments substitute them into the
// label, like nativeGenericSignature does for goo functions.
func nativeTypesSignatureHelp(s *Server, d nativeDoc, fun ast.Expr, typeArgExprs []ast.Expr, best *ast.CallExpr, bestTrailing bool, off int) (map[string]any, bool) {
	if d.f.Info == nil {
		return nil, false
	}
	qualifier := func(p *types.Package) string {
		if p == nil {
			return ""
		}
		return p.Name()
	}
	var obj types.Object
	switch x := fun.(type) {
	case *ast.Ident:
		obj = resolveObject(d.f, x)
		if obj == nil {
			obj = types.Universe.Lookup(x.Name)
		}
	case *ast.SelectorExpr:
		obj = resolveObject(d.f, x.Sel)
		if obj == nil {
			if sel, ok := d.f.Info.Selections[x]; ok && sel != nil {
				obj = sel.Obj()
			}
		}
	default:
		return nil, false
	}
	if obj == nil {
		return nil, false
	}
	// Prefer the instantiated signature when the call supplies explicit
	// type arguments (F[int](...)): Instances records it.
	var sig *types.Signature
	var instIdent *ast.Ident
	switch x := fun.(type) {
	case *ast.Ident:
		instIdent = x
	case *ast.SelectorExpr:
		instIdent = x.Sel
	}
	if instIdent != nil {
		if inst, ok := d.f.Info.Instances[instIdent]; ok {
			sig, _ = inst.Type.(*types.Signature)
		}
	}
	var label string
	switch o := obj.(type) {
	case *types.Func:
		if sig == nil {
			sig, _ = o.Type().(*types.Signature)
		}
		if sig == nil {
			return nil, false
		}
		label = types.ObjectString(o, qualifier)
	case *types.Builtin:
		if sig == nil {
			sig, _ = o.Type().(*types.Signature)
		}
		if sig == nil {
			return nil, false
		}
		label = builtinSignature(o)
	default:
		// A variable holding a function value: answer with its type.
		if sig == nil {
			sig, _ = obj.Type().(*types.Signature)
		}
		if sig == nil {
			return nil, false
		}
		label = types.TypeString(sig, qualifier)
	}
	if len(typeArgExprs) > 0 && sig.TypeParams() != nil {
		subst := map[string]string{}
		for i := 0; i < sig.TypeParams().Len() && i < len(typeArgExprs); i++ {
			subst[sig.TypeParams().At(i).Obj().Name()] = renderTypeArg(typeArgExprs[i])
		}
		label = nativeSubstTypeParams(label, subst)
	}
	label = s.originalNames(label)
	// Declared parameters in order; types signatures have no named
	// group, so every parameter is positional. An unnamed parameter
	// falls back to its type text as the label.
	plist := []sigParam{}
	for i := 0; i < sig.Params().Len(); i++ {
		v := sig.Params().At(i)
		name := v.Name()
		if name == "" {
			name = types.TypeString(v.Type(), qualifier)
		}
		plist = append(plist, sigParam{name, false})
	}
	active := 0
	if bestTrailing {
		active = len(plist) - 1
	} else {
		active = nativeActiveParameter(d.source, d.f.Token.Offset(best.Lparen), off, plist)
	}
	if active < 0 {
		active = 0
	}
	if len(plist) > 0 && active >= len(plist) {
		active = len(plist) - 1
	}
	paramsOut := []any{}
	for _, p := range plist {
		paramsOut = append(paramsOut, map[string]any{"label": p.name})
	}
	sigOut := map[string]any{"label": label, "parameters": paramsOut}
	return map[string]any{
		"signatures":      []any{sigOut},
		"activeSignature": 0,
		"activeParameter": active,
	}, true
}

// renderTypeArg renders one explicit type argument, e.g. int or []string.
func renderTypeArg(x ast.Expr) string {
	var b bytes.Buffer
	printer.Fprint(&b, token.NewFileSet(), x)
	return b.String()
}

// nativeSubstTypeParams replaces whole-word occurrences of the generic
// type parameter names in a rendered type string with the call's
// explicit type arguments.
func nativeSubstTypeParams(rendered string, subst map[string]string) string {
	if len(subst) == 0 {
		return rendered
	}
	var b strings.Builder
	i := 0
	for i < len(rendered) {
		r, n := utf8.DecodeRuneInString(rendered[i:])
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			j := i
			for j < len(rendered) {
				r2, n2 := utf8.DecodeRuneInString(rendered[j:])
				if r2 == '_' || unicode.IsLetter(r2) || unicode.IsDigit(r2) {
					j += n2
				} else {
					break
				}
			}
			if rep, ok := subst[rendered[i:j]]; ok {
				b.WriteString(rep)
			} else {
				b.WriteString(rendered[i:j])
			}
			i = j
		} else {
			b.WriteRune(r)
			i += n
		}
	}
	return b.String()
}

// nativeGenericSignature mirrors sourceSignature, but substitutes the
// call's explicit type arguments for the declared type parameters, so
// 取首[int] reports func 取首(xs []int) int instead of func 取首(xs []T) T.
// Without type arguments it is exactly sourceSignature(fn).
func nativeGenericSignature(fn *compiler.Function, subst map[string]string) string {
	if len(subst) == 0 {
		return sourceSignature(fn)
	}
	render := func(x any) string {
		var b bytes.Buffer
		printer.Fprint(&b, token.NewFileSet(), x)
		return nativeSubstTypeParams(b.String(), subst)
	}
	ordinary, named := []string{}, []string{}
	for _, field := range fn.Decl.Type.Params.List {
		names := []string{}
		for _, n := range field.Names {
			names = append(names, n.Name)
		}
		part := strings.TrimSpace(strings.Join(names, ", ") + " " + render(field.Type))
		value, optional := fn.File.Ext.Named[field]
		if optional {
			if value != nil {
				part += " = " + render(value)
			}
			named = append(named, part)
		} else {
			ordinary = append(ordinary, part)
		}
	}
	if len(named) > 0 {
		ordinary = append(ordinary, "{"+strings.Join(named, ", ")+"}")
	}
	result := "func " + fn.Decl.Name.Name + "(" + strings.Join(ordinary, ", ") + ")"
	if fn.Decl.Type.Results != nil {
		parts := []string{}
		for _, field := range fn.Decl.Type.Results.List {
			names := []string{}
			for _, n := range field.Names {
				names = append(names, n.Name)
			}
			parts = append(parts, strings.TrimSpace(strings.Join(names, ", ")+" "+render(field.Type)))
		}
		if len(parts) == 1 && len(fn.Decl.Type.Results.List[0].Names) == 0 {
			result += " " + parts[0]
		} else {
			result += " (" + strings.Join(parts, ", ") + ")"
		}
	}
	return result
}

// nativeActiveParameter maps the cursor to a declared parameter index. A
// "name:" argument maps to the declared index of that name; a positional
// argument maps to the next ordinary parameter in order.
func nativeActiveParameter(source string, lparen, off int, plist []sigParam) int {
	declared := func(name string) int {
		for i, p := range plist {
			if p.name == name {
				return i
			}
		}
		return -1
	}
	// Split the text between '(' and the cursor at top-level commas.
	segments := []string{}
	depth := 0
	segStart := lparen + 1
	i := lparen + 1
	end := min(off, len(source))
	for i < end {
		c := source[i]
		switch c {
		case '(', '[', '{':
			depth++
			i++
		case ')', ']', '}':
			depth--
			i++
		case '"', '\'', '`':
			i = skipLiteral(source, i, c)
		case '/':
			if i+1 < end && source[i+1] == '/' {
				for i < end && source[i] != '\n' {
					i++
				}
			} else if i+1 < end && source[i+1] == '*' {
				i += 2
				for i+1 < end && !(source[i] == '*' && source[i+1] == '/') {
					i++
				}
				i += 2
			} else {
				i++
			}
		case ',':
			if depth == 0 {
				segments = append(segments, source[segStart:i])
				segStart = i + 1
			}
			i++
		default:
			i++
		}
	}
	segments = append(segments, source[segStart:end])
	// Index of a "name:" segment, or -1.
	labelIndex := func(seg string) int {
		seg = strings.TrimSpace(seg)
		j := 0
		for j < len(seg) {
			r, n := utf8.DecodeRuneInString(seg[j:])
			if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
				j += n
			} else {
				break
			}
		}
		if j == 0 {
			return -1
		}
		rest := strings.TrimSpace(seg[j:])
		if !strings.HasPrefix(rest, ":") {
			return -1
		}
		return declared(seg[:j])
	}
	ordinary := 0 // next ordinary parameter index
	for k, seg := range segments {
		if k == len(segments)-1 {
			// Current (partial) segment: the parameter being filled.
			if idx := labelIndex(seg); idx >= 0 {
				return idx
			}
			return ordinary
		}
		if idx := labelIndex(seg); idx >= 0 {
			continue
		}
		ordinary++
	}
	return 0
}

// skipLiteral returns the offset just past the string/rune literal starting
// at i (source[i] is the quote).
func skipLiteral(source string, i int, quote byte) int {
	i++
	if quote == '`' {
		for i < len(source) && source[i] != '`' {
			i++
		}
		if i < len(source) {
			i++
		}
		return i
	}
	for i < len(source) {
		if source[i] == '\\' {
			i += 2
			continue
		}
		if source[i] == quote || source[i] == '\n' {
			i++
			return i
		}
		i++
	}
	return i
}
