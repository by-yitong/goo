// Native semantic tokens and inlay hints, computed from the goo analysis
// directly. All positions are .goo source positions: tokens are scanned
// from the source text and classified with f.Info, and inlay hints are
// placed from a fresh parse of the source. The sourcemap (generated Go)
// is never consulted here.
package lsp

import (
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"goo/internal/compiler"
	"goo/internal/sourcemap"
	syntax "goo/internal/syntax"
)

func init() {
	registerNative("textDocument/semanticTokens/full", nativeSemanticTokensFull)
	registerNative("textDocument/semanticTokens/range", nativeSemanticTokensRange)
	registerNative("textDocument/inlayHint", nativeInlayHint)
}

// Token type indices. They must match semanticTokenTypes in native.go.
const (
	semNamespace     = iota // 0
	semType                 // 1
	semClass                // 2
	semEnum                 // 3
	semInterface            // 4
	semStruct               // 5
	semTypeParameter        // 6
	semParameter            // 7
	semVariable             // 8
	semProperty             // 9
	semEnumMember           // 10
	semEvent                // 11
	semFunction             // 12
	semMethod               // 13
	semMacro                // 14
	semKeyword              // 15
	semModifier             // 16
	semComment              // 17
	semString               // 18
	semNumber               // 19
	semRegexp               // 20
	semOperator             // 21
	semDecorator            // 22
)

// Token modifier bits. They must match semanticTokenModifiers in native.go.
const (
	modDeclaration    = 1 << iota // 0
	modDefinition                 // 1
	modReadonly                   // 2
	modStatic                     // 3
	modDeprecated                 // 4
	modAbstract                   // 5
	modAsync                      // 6
	modModification               // 7
	modDocumentation              // 8
	modDefaultLibrary             // 9
)

func nativeSemanticTokensFull(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	f := s.completionFile(uri)
	if f == nil || f.Token == nil {
		return false, nil
	}
	return true, s.replyResult(m, map[string]any{"data": semanticTokensData(f)})
}

func nativeSemanticTokensRange(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	f := s.completionFile(uri)
	if f == nil || f.Token == nil {
		return false, nil
	}
	rng := decodeRange(params["range"])
	return true, s.replyResult(m, map[string]any{"data": semanticTokensInRange(f, rng)})
}

func nativeInlayHint(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	f := s.completionFile(uri)
	if f == nil || f.Token == nil {
		return false, nil
	}
	src := f.Source
	startOff, endOff := 0, len(src)
	if r, ok := params["range"]; ok {
		rng := decodeRange(r)
		startOff = lineIndexOf(src).offset(rng.Start.Line, rng.Start.Character)
		endOff = lineIndexOf(src).offset(rng.End.Line, rng.End.Character)
	}
	hints := inlayHints(f, startOff, endOff)
	if hints == nil {
		hints = []any{}
	}
	return true, s.replyResult(m, hints)
}

// fileOffset converts a token.Pos to a byte offset, reporting false for
// NoPos and positions outside the file instead of panicking the way
// token.File.Offset does. This matters because f.Info is the package's
// info, so it also holds identifiers from other files of the package,
// whose positions belong to a different token.File.
func fileOffset(tf *token.File, pos token.Pos) (int, bool) {
	if tf == nil || !pos.IsValid() {
		return 0, false
	}
	if pos < tf.Pos(0) || pos > tf.Pos(tf.Size()) {
		return 0, false
	}
	return tf.Offset(pos), true
}

// matchesIdent guards against lowering's synthesized nodes, which can
// share a source position with a real token: only accept an identifier
// when the source text at the offset really is that name. A pub
// declaration is renamed in place with a Goo_ prefix (绘制线条 becomes
// Goo_绘制线条) while the source keeps the written name, so the
// unprefixed spelling matches too.
func matchesIdent(src string, off int, name string) bool {
	if off >= 0 && off+len(name) <= len(src) && src[off:off+len(name)] == name {
		return true
	}
	if trimmed := strings.TrimPrefix(name, "Goo_"); trimmed != name {
		return off >= 0 && off+len(trimmed) <= len(src) && src[off:off+len(trimmed)] == trimmed
	}
	return false
}

// lineIndex maps byte offsets to (line, UTF-16 character) positions and
// back, computed from the source text alone.
type lineIndex struct {
	src    string
	starts []int // byte offset of each line start
}

func lineIndexOf(src string) *lineIndex {
	li := &lineIndex{src: src, starts: []int{0}}
	for i := 0; i < len(src); i++ {
		if src[i] == '\n' {
			li.starts = append(li.starts, i+1)
		}
	}
	return li
}

func (li *lineIndex) pos(off int) (line, char int) {
	if off < 0 {
		off = 0
	}
	if off > len(li.src) {
		off = len(li.src)
	}
	line = sort.Search(len(li.starts), func(i int) bool { return li.starts[i] > off }) - 1
	if line < 0 {
		line = 0
	}
	char = 0
	for i := li.starts[line]; i < off; {
		r, n := utf8.DecodeRuneInString(li.src[i:])
		if i+n > off {
			break
		}
		char += utf16.RuneLen(r)
		i += n
	}
	return line, char
}

func (li *lineIndex) offset(line, char int) int {
	if line < 0 {
		line = 0
	}
	if line >= len(li.starts) {
		return len(li.src)
	}
	off := li.starts[line]
	units := 0
	for off < len(li.src) && li.src[off] != '\n' && units < char {
		r, n := utf8.DecodeRuneInString(li.src[off:])
		u := utf16.RuneLen(r)
		if units+u > char {
			break
		}
		units += u
		off += n
	}
	return off
}

// emit appends one token, splitting it at line boundaries: a multiline
// string or block comment needs one token per line.
func (li *lineIndex) emit(tokens *[]semTok, off, byteLen, typ, mods int) {
	end := off + byteLen
	if end > len(li.src) {
		end = len(li.src)
	}
	for start := off; start < end; {
		segEnd := start
		for segEnd < end && li.src[segEnd] != '\n' {
			segEnd++
		}
		sLine, sChar := li.pos(start)
		_, eChar := li.pos(segEnd)
		if eChar > sChar {
			*tokens = append(*tokens, semTok{sLine, sChar, eChar - sChar, typ, mods})
		}
		start = segEnd + 1
	}
}

type semTok struct{ line, char, length, typ, mods int }
type semTokenClass struct{ typ, mods int }

// semClassifier maps source byte offsets to token classes using type
// information plus goo-specific structure (named arguments, pub/catch/?).
type semClassifier struct {
	src       string
	defs      map[int]types.Object
	uses      map[int]types.Object
	sels      map[int]*types.Selection
	overrides map[int]semTokenClass
}

func newSemClassifier(f *compiler.File) *semClassifier {
	c := &semClassifier{
		src: f.Source, defs: map[int]types.Object{}, uses: map[int]types.Object{},
		sels: map[int]*types.Selection{}, overrides: map[int]semTokenClass{},
	}
	if f.Info != nil {
		for id, obj := range f.Info.Defs {
			if obj == nil {
				continue
			}
			if off, ok := fileOffset(f.Token, id.Pos()); ok && matchesIdent(c.src, off, id.Name) {
				c.defs[off] = obj
			}
		}
		for id, obj := range f.Info.Uses {
			if obj == nil {
				continue
			}
			if off, ok := fileOffset(f.Token, id.Pos()); ok && matchesIdent(c.src, off, id.Name) {
				c.uses[off] = obj
			}
		}
		for sel, s := range f.Info.Selections {
			if s == nil {
				continue
			}
			if off, ok := fileOffset(f.Token, sel.Sel.Pos()); ok && matchesIdent(c.src, off, sel.Sel.Name) {
				c.sels[off] = s
			}
		}
	}
	if f.AST != nil && f.AST.Name != nil {
		if off, ok := fileOffset(f.Token, f.AST.Name.Pos()); ok {
			c.overrides[off] = semTokenClass{semNamespace, modDeclaration}
		}
		for _, imp := range f.AST.Imports {
			if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
				if off, ok := fileOffset(f.Token, imp.Name.Pos()); ok {
					c.overrides[off] = semTokenClass{semNamespace, modDeclaration}
				}
			}
		}
	}
	// Goo keywords the scanner only sees as identifiers: pub, catch,
	// yield. Without an override they fall back to variable colouring,
	// which also overrides the TextMate grammar's keyword colour.
	// The `?` operator is not a scanner token at all; it is emitted
	// separately from Ext.Try in semanticTokensData.
	if f.Ext != nil {
		keywordAt := func(pos token.Pos) {
			if off, ok := fileOffset(f.Token, pos); ok {
				c.overrides[off] = semTokenClass{semKeyword, 0}
			}
		}
		for _, pos := range f.Ext.Public {
			keywordAt(pos)
		}
		for _, pos := range f.Ext.PublicTypes {
			keywordAt(pos)
		}
		for _, pos := range f.Ext.PublicVars {
			keywordAt(pos)
		}
		for _, pos := range f.Ext.PublicFields {
			keywordAt(pos)
		}
		for _, catch := range f.Ext.Catch {
			keywordAt(catch.Pos)
		}
		for stmt := range f.Ext.Yield {
			keywordAt(stmt.Return)
		}
	}
	// Named call arguments (parameter) vs composite literal keys
	// (property). f.Original still holds the pre-lowering expressions:
	// lowering rewrites call args in place, so the keys are gone from
	// f.AST, but map literal keys stay expressions and must not be
	// mistaken for parameters.
	inComposite := map[*ast.KeyValueExpr]bool{}
	for _, x := range f.Original {
		if cl, ok := x.(*ast.CompositeLit); ok {
			for _, e := range cl.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					inComposite[kv] = true
					if _, isMap := cl.Type.(*ast.MapType); !isMap {
						if id, ok := kv.Key.(*ast.Ident); ok {
							if off, ok := fileOffset(f.Token, id.Pos()); ok {
								c.overrides[off] = semTokenClass{semProperty, 0}
							}
						}
					}
				}
			}
		}
	}
	for _, x := range f.Original {
		kv, ok := x.(*ast.KeyValueExpr)
		if !ok || inComposite[kv] {
			continue
		}
		if id, ok := kv.Key.(*ast.Ident); ok {
			if off, ok := fileOffset(f.Token, id.Pos()); ok {
				c.overrides[off] = semTokenClass{semParameter, 0}
			}
		}
	}
	return c
}

func (c *semClassifier) ident(off int) semTokenClass {
	if cl, ok := c.overrides[off]; ok {
		return cl
	}
	if sel, ok := c.sels[off]; ok {
		switch sel.Kind() {
		case types.MethodVal, types.MethodExpr:
			return semTokenClass{semMethod, 0}
		case types.FieldVal:
			return semTokenClass{semProperty, 0}
		}
	}
	if obj, ok := c.defs[off]; ok {
		typ, mods := objectClass(obj)
		return semTokenClass{typ, mods | modDeclaration}
	}
	if obj, ok := c.uses[off]; ok {
		typ, mods := objectClass(obj)
		return semTokenClass{typ, mods}
	}
	// Builtin spellings lowering rewrites away (null becomes a
	// runtime call, Json a runtime type): no def/use entry survives,
	// so classify by name. A user declaration named null or Json
	// would have a def/use entry and never reach here.
	if name, ok := sourceIdentAt(c.src, off); ok {
		switch name {
		case "null":
			return semTokenClass{semKeyword, 0}
		case "Json":
			return semTokenClass{semType, 0}
		}
	}
	return semTokenClass{semVariable, 0}
}

// objectClass follows the usual semtok classification: package names are
// namespaces, type names are types (type parameters aside), functions
// with a receiver are methods, vars split by kind, constants and nil
// are readonly variables.
func objectClass(obj types.Object) (typ, mods int) {
	if obj.Pkg() == nil {
		mods |= modDefaultLibrary
	}
	switch obj := obj.(type) {
	case *types.PkgName:
		return semNamespace, mods
	case *types.TypeName:
		if t := obj.Type(); t != nil {
			if _, ok := types.Unalias(t).(*types.TypeParam); ok {
				return semTypeParameter, mods
			}
		}
		return semType, mods
	case *types.Func:
		if obj.Signature().Recv() != nil {
			return semMethod, mods
		}
		return semFunction, mods
	case *types.Var:
		switch obj.Kind() {
		case types.RecvVar, types.ParamVar:
			return semParameter, mods
		case types.FieldVar:
			return semProperty, mods
		case types.PackageVar:
			return semVariable, mods | modStatic
		}
		return semVariable, mods
	case *types.Const:
		return semVariable, mods | modReadonly
	case *types.Builtin:
		return semFunction, mods
	case *types.Label:
		return semVariable, mods
	case *types.Nil:
		return semVariable, mods | modReadonly
	}
	return semVariable, mods
}

func isOperatorToken(tok token.Token) bool {
	switch tok {
	case token.ADD, token.SUB, token.MUL, token.QUO, token.REM,
		token.AND, token.OR, token.XOR, token.SHL, token.SHR, token.AND_NOT,
		token.ADD_ASSIGN, token.SUB_ASSIGN, token.MUL_ASSIGN, token.QUO_ASSIGN, token.REM_ASSIGN,
		token.AND_ASSIGN, token.OR_ASSIGN, token.XOR_ASSIGN, token.SHL_ASSIGN, token.SHR_ASSIGN, token.AND_NOT_ASSIGN,
		token.LAND, token.LOR, token.ARROW, token.INC, token.DEC,
		token.EQL, token.LSS, token.GTR, token.ASSIGN, token.NOT,
		token.NEQ, token.LEQ, token.GEQ, token.DEFINE, token.ELLIPSIS:
		return true
	}
	return false
}

func classifyToken(cl *semClassifier, tok token.Token, lit string, off int) (typ, mods int, ok bool) {
	switch {
	case tok == token.COMMENT:
		return semComment, 0, true
	case tok == token.STRING:
		return semString, 0, true
	case tok == token.CHAR:
		// Rune literals are coloured as numbers.
		return semNumber, 0, true
	case tok == token.INT || tok == token.FLOAT || tok == token.IMAG:
		return semNumber, 0, true
	case tok.IsKeyword():
		return semKeyword, 0, true
	case tok == token.IDENT:
		cl := cl.ident(off)
		return cl.typ, cl.mods, true
	case isOperatorToken(tok):
		return semOperator, 0, true
	}
	return 0, 0, false
}

// semanticTokensData scans the source and returns the delta-encoded
// LSP data array (5 ints per token), with columns in UTF-16 units.
func semanticTokensData(f *compiler.File) []int {
	return encodeSemanticTokens(collectSemanticTokens(f))
}

// semanticTokensInRange is semanticTokensData restricted to tokens
// starting inside rng, for textDocument/semanticTokens/range. The
// delta encoding still anchors the first token absolutely, as the
// protocol expects.
func semanticTokensInRange(f *compiler.File, rng sourcemap.Range) []int {
	tokens := []semTok{}
	for _, t := range collectSemanticTokens(f) {
		if t.line < rng.Start.Line || t.line == rng.Start.Line && t.char < rng.Start.Character {
			continue
		}
		if t.line > rng.End.Line || t.line == rng.End.Line && t.char >= rng.End.Character {
			continue
		}
		tokens = append(tokens, t)
	}
	return encodeSemanticTokens(tokens)
}

func collectSemanticTokens(f *compiler.File) []semTok {
	src := f.Source
	if src == "" {
		return nil
	}
	cl := newSemClassifier(f)
	li := lineIndexOf(src)
	tokens := []semTok{}
	if f.Ext != nil {
		for _, q := range f.Ext.Try {
			if off, ok := fileOffset(f.Token, q); ok {
				line, char := li.pos(off)
				tokens = append(tokens, semTok{line, char, 1, semOperator, 0})
			}
		}
	}
	fset := token.NewFileSet()
	tf := fset.AddFile(f.Name, -1, len(src))
	var sc scanner.Scanner
	sc.Init(tf, []byte(src), func(token.Position, string) {}, scanner.ScanComments)
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		off, ok := fileOffset(tf, pos)
		if !ok {
			continue
		}
		typ, mods, ok := classifyToken(cl, tok, lit, off)
		if !ok {
			continue
		}
		byteLen := len(lit)
		if byteLen == 0 {
			byteLen = len(tok.String())
		}
		li.emit(&tokens, off, byteLen, typ, mods)
	}
	sort.Slice(tokens, func(i, j int) bool {
		if tokens[i].line != tokens[j].line {
			return tokens[i].line < tokens[j].line
		}
		return tokens[i].char < tokens[j].char
	})
	return tokens
}

// encodeSemanticTokens delta-encodes sorted tokens into the LSP data
// array (5 ints per token).
func encodeSemanticTokens(tokens []semTok) []int {
	data := []int{}
	line, char := 0, 0
	prevLine, prevChar := -1, -1
	for _, t := range tokens {
		if t.line == prevLine && t.char == prevChar {
			continue
		}
		prevLine, prevChar = t.line, t.char
		dl := t.line - line
		dc := t.char
		if dl == 0 {
			dc -= char
		}
		if dc < 0 {
			continue
		}
		data = append(data, dl, dc, t.length, t.typ, t.mods)
		line, char = t.line, t.char
	}
	return data
}

// ---- inlay hints ----

type inlayHint struct {
	off      int
	position sourcemap.Position
	label    string
	kind     int
	padLeft  bool
	padRight bool
}

// inlayHints collects parameter-name hints for positional call
// arguments and inferred-type hints for := declarations whose type is
// not obvious from the right-hand side, restricted to [startOff,
// endOff] byte offsets. The calls are read from a fresh parse of the
// source: lowering reorders call arguments and fills in defaults, so
// the lowered AST no longer shows what the user wrote. Signature and
// type data still come from the analysis, keyed by byte offset, which
// is identical in the fresh parse.
func inlayHints(f *compiler.File, startOff, endOff int) []any {
	src := f.Source
	fset := token.NewFileSet()
	astFile, _, _ := syntax.Parse(fset, f.Name, []byte(src))
	if astFile == nil {
		return nil
	}
	tf := fset.File(astFile.Pos())
	li := lineIndexOf(src)
	var hints []inlayHint
	add := func(off int, label string, kind int, padLeft, padRight bool) {
		if off < startOff || off > endOff {
			return
		}
		line, char := li.pos(off)
		hints = append(hints, inlayHint{off, sourcemap.Position{Line: line, Character: char}, label, kind, padLeft, padRight})
	}
	ast.Inspect(astFile, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			addCallParamHints(f, tf, n, add)
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				addShortVarTypeHints(f, tf, n, add)
			}
		}
		return true
	})
	sort.Slice(hints, func(i, j int) bool { return hints[i].off < hints[j].off })
	out := []any{}
	for _, h := range hints {
		item := map[string]any{"position": h.position, "label": h.label, "kind": h.kind}
		if h.padLeft {
			item["paddingLeft"] = true
		}
		if h.padRight {
			item["paddingRight"] = true
		}
		out = append(out, item)
	}
	return out
}

// engineExprKey rebuilds compiler.File.exprKey for a node from the fresh
// parse: the key is the file name plus the byte offset plus the node
// type, and offsets are identical across parses of the same source.
func engineExprKey(f *compiler.File, off int, x ast.Expr) string {
	return f.Name + ":" + strconv.Itoa(off) + ":" + reflect.TypeOf(x).String()
}

func callSignature(f *compiler.File, tf *token.File, c *ast.CallExpr) *compiler.Signature {
	if f.Engine == nil {
		return nil
	}
	off, ok := fileOffset(tf, c.Pos())
	if !ok {
		return nil
	}
	if sig := f.Engine.Signatures[engineExprKey(f, off, c)]; sig != nil {
		return sig
	}
	funOff, ok := fileOffset(tf, c.Fun.Pos())
	if !ok {
		return nil
	}
	if t := f.Engine.Types[engineExprKey(f, funOff, c.Fun)]; t != nil {
		if sig, ok := t.(*types.Signature); ok {
			out := &compiler.Signature{Results: sig.Results(), Variadic: sig.Variadic()}
			for v := range sig.Params().Variables() {
				out.Params = append(out.Params, compiler.Param{Name: v.Name(), Type: v.Type()})
			}
			return out
		}
	}
	return nil
}

// callNamedParams returns the indices of the callee's named-group
// parameters, from the declaration's Ext.Named map. A positional
// argument can never fill one of those (lowering requires them by
// name), so the pairing below skips them.
func callNamedParams(f *compiler.File, tf *token.File, c *ast.CallExpr) map[int]bool {
	fn := resolveCallFunction(f, tf, c)
	if fn == nil || fn.Decl == nil || fn.Decl.Type == nil || fn.Decl.Type.Params == nil || fn.File == nil || fn.File.Ext == nil {
		return nil
	}
	named := map[int]bool{}
	idx := 0
	for _, field := range fn.Decl.Type.Params.List {
		_, isNamed := fn.File.Ext.Named[field]
		n := len(field.Names)
		if n == 0 {
			n = 1
		}
		for i := 0; i < n; i++ {
			if isNamed {
				named[idx] = true
			}
			idx++
		}
	}
	return named
}

// resolveCallFunction mirrors compiler.File.function, but resolves
// positions through the fresh parse's byte offsets instead of f.Token.
func resolveCallFunction(f *compiler.File, tf *token.File, c *ast.CallExpr) *compiler.Function {
	if f.Engine == nil {
		return nil
	}
	x := c.Fun
	switch v := x.(type) {
	case *ast.IndexExpr:
		x = v.X
	case *ast.IndexListExpr:
		x = v.X
	}
	name, pkg := "", f.PackagePath
	switch x := x.(type) {
	case *ast.Ident:
		name = strings.TrimPrefix(x.Name, "Goo_")
	case *ast.SelectorExpr:
		name = strings.TrimPrefix(x.Sel.Name, "Goo_")
		if id, ok := x.X.(*ast.Ident); ok {
			if path := f.ImportNames[id.Name]; path != "" {
				pkg = path
			} else if off, ok := fileOffset(tf, x.X.Pos()); ok {
				if t := f.Engine.Types[engineExprKey(f, off, x.X)]; t != nil {
					name = receiverTypeName(t) + "." + name
				}
			}
		}
		if off, ok := fileOffset(tf, x.Sel.Pos()); ok {
			if obj := f.Engine.Objects[f.Name+":"+strconv.Itoa(off)]; obj != nil && obj.Pkg() != nil {
				if sig, ok := obj.Type().(*types.Signature); ok && sig.Recv() != nil {
					pkg = obj.Pkg().Path()
					name = receiverTypeName(sig.Recv().Type()) + "." + strings.TrimPrefix(obj.Name(), "Goo_")
				}
			}
		}
	default:
		return nil
	}
	if name == "" {
		return nil
	}
	return f.Engine.Functions[pkg+"."+name]
}

func receiverTypeName(t types.Type) string {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}

// addCallParamHints emits "name:" before each positional argument,
// like the standard parameterNames inlay hints. Arguments already written by name
// (KeyValueExpr) are skipped, as is an argument that is just the
// parameter's own name.
func addCallParamHints(f *compiler.File, tf *token.File, c *ast.CallExpr, add func(off int, label string, kind int, padLeft, padRight bool)) {
	sig := callSignature(f, tf, c)
	if sig == nil || len(sig.Params) == 0 {
		return
	}
	named := callNamedParams(f, tf, c)
	pi := 0
	for _, arg := range c.Args {
		if _, ok := arg.(*ast.KeyValueExpr); ok {
			continue
		}
		for pi < len(sig.Params) && named[pi] {
			pi++
		}
		if pi > len(sig.Params)-1 {
			break
		}
		p := sig.Params[pi]
		pi++
		if p.Name == "" || p.Name == "_" {
			continue
		}
		if id, ok := arg.(*ast.Ident); ok && id.Name == p.Name {
			continue
		}
		off, ok := fileOffset(tf, arg.Pos())
		if !ok {
			continue
		}
		label := p.Name + ":"
		if sig.Variadic && pi-1 == len(sig.Params)-1 {
			label = p.Name + "...:"
		}
		add(off, label, 1, false, true)
	}
}

// obviousTypeExpr reports whether the type is evident from the
// expression itself, so no hint is needed: literals, composite
// literals and function literals.
func obviousTypeExpr(x ast.Expr) bool {
	switch x := x.(type) {
	case *ast.BasicLit, *ast.CompositeLit, *ast.FuncLit:
		return true
	case *ast.ParenExpr:
		return obviousTypeExpr(x.X)
	case *ast.UnaryExpr:
		return obviousTypeExpr(x.X)
	}
	return false
}

func typeQualifier(f *compiler.File) types.Qualifier {
	return func(p *types.Package) string {
		if p == nil {
			return ""
		}
		if p.Path() == f.PackagePath {
			return ""
		}
		for name, path := range f.ImportNames {
			if path == p.Path() {
				return name
			}
		}
		return p.Name()
	}
}

func truncateRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "..."
	}
	return s
}

// addShortVarTypeHints emits the inferred type after each := name,
// unless the right-hand side already shows the type.
func addShortVarTypeHints(f *compiler.File, tf *token.File, as *ast.AssignStmt, add func(off int, label string, kind int, padLeft, padRight bool)) {
	if f.Engine == nil {
		return
	}
	for i, lhs := range as.Lhs {
		id, ok := lhs.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		if i < len(as.Rhs) && len(as.Lhs) == len(as.Rhs) && obviousTypeExpr(as.Rhs[i]) {
			continue
		}
		off, ok := fileOffset(tf, id.Pos())
		if !ok {
			continue
		}
		t := f.Engine.Types[engineExprKey(f, off, id)]
		if t == nil {
			continue
		}
		if b, ok := t.(*types.Basic); ok && b.Kind() == types.Invalid {
			continue
		}
		if t == types.Typ[types.UntypedNil] {
			continue
		}
		label := types.TypeString(t, typeQualifier(f))
		if label == "" {
			continue
		}
		add(off+len(id.Name), truncateRunes(label, 48), 2, true, false)
	}
}
