// Native hover, definition, typeDefinition and implementation.
//
// Resolution works on the checked .goo AST (types.Info), never on the
// generated Go: the identifier under the cursor is resolved with
// info.ObjectOf (Engine.Objects as fallback), then the object's
// declaration is located in the .goo/.go source file that owns it. Go
// package symbols (stdlib and third-party) fall back to a go list +
// go/parser directory index in the shape of zgo's gopkg.go. A request
// that resolves to nothing declines (returns false) so the request is
// answers instead; a resolved object with no implementations answers
// with an empty list.
package lsp

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"goo/internal/compiler"
	jsonrt "goo/internal/jsonrt"
	"goo/internal/sourcemap"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

func init() {
	registerNative("textDocument/hover", nativeHover)
	registerNative("textDocument/definition", nativeDefinition)
	registerNative("textDocument/typeDefinition", nativeTypeDefinition)
	registerNative("textDocument/implementation", nativeImplementation)
}

// ---------- request plumbing ----------

// nativeCursor extracts the .goo file, cursor offset and source text for a
// position request. ok is false when the file has no type information yet.
func (s *Server) nativeCursor(m Message) (uri string, pos sourcemap.Position, f *compiler.File, source string, offset int, ok bool) {
	params := obj(m["params"])
	uri = text(obj(params["textDocument"])["uri"])
	if uri == "" {
		return
	}
	pos = decodePosition(params["position"])
	f = s.completionFile(uri)
	if f == nil || f.Info == nil {
		return
	}
	source = s.source(uri)
	if source == "" {
		source = f.Source
	}
	offset = sourcemap.Offset(source, pos)
	if offset > f.Token.Size() {
		offset = f.Token.Size()
	}
	if offset < 0 {
		offset = 0
	}
	ok = true
	return
}

// identAtCursor finds the identifier covering the cursor offset. A cursor
// just past the end of an identifier still counts as on it. Ends are read
// off the source text, not Ident.End(): the lowering renames identifiers
// in place (问好 becomes Goo_问好), so End() overshoots by the prefix.
func identAtCursor(f *compiler.File, offset int) *ast.Ident {
	var best *ast.Ident
	bestSpan := 0
	for _, x := range f.Original {
		id, isIdent := x.(*ast.Ident)
		if !isIdent {
			continue
		}
		start := f.Token.Offset(id.Pos())
		end := identEnd(f.Source, start)
		if start <= offset && offset < end {
			if best == nil || end-start < bestSpan {
				best, bestSpan = id, end-start
			}
		}
	}
	if best != nil {
		return best
	}
	for _, x := range f.Original {
		id, isIdent := x.(*ast.Ident)
		if !isIdent {
			continue
		}
		start := f.Token.Offset(id.Pos())
		end := identEnd(f.Source, start)
		if start < offset && offset <= end {
			if best == nil || end-start < bestSpan {
				best, bestSpan = id, end-start
			}
		}
	}
	return best
}

// resolveObject resolves the identifier at the cursor to its checked
// object. The offset-keyed Engine.Objects table covers identifiers the
// lowering rewrote after the check.
func resolveObject(f *compiler.File, id *ast.Ident) types.Object {
	if f.Info != nil {
		if obj := f.Info.ObjectOf(id); obj != nil {
			return obj
		}
		// An identifier the lowering replaced (a dot-imported name or
		// Json) is absent from the checked AST, but its replacement
		// sits at the same position: the selector's Sel keeps the
		// original NamePos. The checker resolved the replacement, so
		// look its object up by position. This also settles dot-import
		// ambiguity the package-scope scan below cannot: two imported
		// packages may both export the name (bytes.Contains and
		// strings.Contains), while only the dot-imported one is in
		// scope at the use site.
		for used, obj := range f.Info.Uses {
			if used.Pos() == id.Pos() {
				return obj
			}
		}
	}
	// Same key the compiler uses for Engine.Objects: file name + ident offset.
	if obj := f.Engine.Objects[f.Name+":"+strconv.Itoa(f.Token.Offset(id.Pos()))]; obj != nil {
		return obj
	}
	return resolveReplacedIdent(f, id)
}

// resolveReplacedIdent resolves an identifier the lowering replaced with
// a selector, so its Original node is absent from the checked AST and
// neither Info nor Engine.Objects knows it:
//
//   - a dot-imported name (问候 becomes lib.Goo_问候);
//   - the Json runtime type (Json becomes gooruntime.Json).
//
// Local bindings resolve through Info above, so a name reaching here can
// only be package-level. Selector parts and composite-literal /
// named-argument keys are never replaced and must not resolve through
// package scopes, so they are excluded first.
func resolveReplacedIdent(f *compiler.File, id *ast.Ident) types.Object {
	for _, x := range f.Original {
		if sel, ok := x.(*ast.SelectorExpr); ok && sel.Sel == id {
			return nil
		}
		if kv, ok := x.(*ast.KeyValueExpr); ok && kv.Key == id {
			return nil
		}
	}
	if id.Name == "Json" {
		if pkg := f.Engine.Imported[f.Engine.RuntimePath]; pkg != nil {
			return pkg.Scope().Lookup("Json")
		}
		return nil
	}
	var found types.Object
	for _, pkg := range f.Engine.Imported {
		if pkg == nil || pkg == f.Package {
			continue
		}
		var obj types.Object
		if gen := f.Engine.Public[pkg.Path()][id.Name]; gen != "" {
			obj = pkg.Scope().Lookup(gen)
		}
		if obj == nil {
			obj = pkg.Scope().Lookup(id.Name)
		}
		if obj == nil || !obj.Exported() {
			continue
		}
		if found != nil && found != obj {
			return nil // ambiguous dot import; the checker reports it
		}
		found = obj
	}
	return found
}

// nativeFiles lists every checked source file in the module: the .goo
// files from the outputs plus the .go files the analysis checked.
func (s *Server) nativeFiles() []*compiler.File {
	seen := map[*compiler.File]bool{}
	engines := map[*compiler.Engine]bool{}
	var files []*compiler.File
	var add func(f *compiler.File)
	add = func(f *compiler.File) {
		if f == nil || seen[f] {
			return
		}
		seen[f] = true
		files = append(files, f)
		if f.Engine != nil && !engines[f.Engine] {
			engines[f.Engine] = true
			for _, cf := range f.Engine.CheckedFiles {
				add(cf)
			}
		}
	}
	for _, out := range s.Outputs {
		add(out.File)
	}
	return files
}

// fileContaining finds the checked file whose token range owns pos. All
// files of one analysis round share a FileSet, so positions compare.
func fileContaining(files []*compiler.File, fset *token.FileSet, pos token.Pos) *compiler.File {
	for _, cf := range files {
		if cf.Fset != fset || cf.Token == nil {
			continue
		}
		base := cf.Token.Base()
		if pos >= token.Pos(base) && pos < token.Pos(base+cf.Token.Size()) {
			return cf
		}
	}
	return nil
}

// declIdent finds the declaring identifier of obj in its file's Defs table.
func declIdent(cf *compiler.File, obj types.Object) *ast.Ident {
	if cf.Info == nil {
		return nil
	}
	for id, o := range cf.Info.Defs {
		if o == obj {
			return id
		}
	}
	return nil
}

// declNodeAndDoc finds the smallest declaration node containing pos in the
// file's (lowered) AST, plus the doc comment on that declaration.
func declNodeAndDoc(cf *compiler.File, pos token.Pos) (ast.Node, string) {
	var best ast.Node
	doc := ""
	consider := func(n ast.Node, d string) {
		if n.Pos() <= pos && pos <= n.End() {
			if best == nil || n.End()-n.Pos() < best.End()-best.Pos() {
				best, doc = n, d
			}
		}
	}
	ast.Inspect(cf.AST, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch d := n.(type) {
		case *ast.FuncDecl:
			consider(d, nativeDocText(d.Doc))
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if spec.Pos() > pos || pos > spec.End() {
					continue
				}
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					consider(sp, nativeDocText(sp.Doc, d.Doc))
				case *ast.ValueSpec:
					consider(sp, nativeDocText(sp.Doc, d.Doc))
				}
			}
		case *ast.Field:
			consider(d, nativeDocText(d.Doc))
		}
		return true
	})
	return best, doc
}

// declEnd is a declaration node's end offset. Node.End() is avoided for
// value specs without values: their end is the last name, whose End() is
// inflated when the lowering renamed it (see identAtCursor).
func declEnd(cf *compiler.File, node ast.Node) int {
	if spec, ok := node.(*ast.ValueSpec); ok {
		if len(spec.Values) > 0 {
			return cf.Token.Offset(spec.Values[len(spec.Values)-1].End())
		}
		if spec.Type != nil {
			return cf.Token.Offset(spec.Type.End())
		}
		if len(spec.Names) > 0 {
			start := cf.Token.Offset(spec.Names[len(spec.Names)-1].Pos())
			return identEnd(cf.Source, start)
		}
	}
	return cf.Token.Offset(node.End())
}

func nativeDocText(groups ...*ast.CommentGroup) string {
	for _, g := range groups {
		if g != nil {
			if t := strings.TrimSpace(g.Text()); t != "" {
				return t
			}
		}
	}
	return ""
}

// sourceRange converts byte offsets in source to an LSP range.
func sourceRange(source string, start, end int) sourcemap.Range {
	return sourcemap.Range{Start: sourcemap.At(source, start), End: sourcemap.At(source, end)}
}

// offsetFromLineCol converts a 1-based line and byte column (go/parser
// style) to a byte offset.
func offsetFromLineCol(source string, line, col int) int {
	off := 0
	for l := 1; l < line && off < len(source); off++ {
		if source[off] == '\n' {
			l++
		}
	}
	if off+col-1 > len(source) {
		return len(source)
	}
	return off + col - 1
}

// identEnd extends offset over the identifier starting there.
func identEnd(source string, offset int) int {
	end := offset
	for end < len(source) {
		r, n := utf8.DecodeRuneInString(source[end:])
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		end += n
	}
	return end
}

// ---------- declaration locations ----------

// fileLocation builds a LocationLink for an object declared in cf, a
// checked .goo/.go source file (never a generated file).
func (s *Server) fileLocation(cf *compiler.File, obj types.Object) map[string]any {
	source := cf.Source
	var selStart, selEnd int
	if id := declIdent(cf, obj); id != nil {
		selStart = cf.Token.Offset(id.Pos())
		selEnd = identEnd(source, selStart)
	} else {
		selStart = cf.Token.Offset(obj.Pos())
		selEnd = identEnd(source, selStart)
	}
	sel := sourceRange(source, selStart, selEnd)
	target := sel
	if node, _ := declNodeAndDoc(cf, obj.Pos()); node != nil {
		start := cf.Token.Offset(node.Pos())
		end := declEnd(cf, node)
		if start <= selStart && end >= selEnd && end <= len(source) {
			target = sourceRange(source, start, end)
		}
	}
	return map[string]any{"targetUri": URI(cf.Name), "targetRange": target, "targetSelectionRange": sel}
}

// objectLocation locates an object's declaration: same file, another file
// of the same package, another .goo package, or a Go package. The
// LocationLink's targetSelectionRange is the declaring identifier itself.
func (s *Server) objectLocation(f *compiler.File, obj types.Object, recvType string) (map[string]any, bool) {
	if pn, ok := obj.(*types.PkgName); ok {
		return s.packageLocation(f, pn)
	}
	if obj.Pkg() == nil {
		// A universe object (error, int, true, nil, ...): declared in
		// $GOROOT/src/builtin/builtin.go.
		return s.builtinLocation(obj.Name())
	}
	if obj.Pkg().Path() == f.Engine.RuntimePath {
		// A jsonrt symbol (Json, its methods, Parse, ...): the checked
		// declaration sits in the virtual goo_runtime_gen.go, which the
		// client cannot open. Answer from the jsonrt source directly,
		// at the goo-builtin:/json.go location.
		return s.goSymbolLocation(f, obj, recvType)
	}
	if cf := fileContaining(s.nativeFiles(), f.Fset, obj.Pos()); cf != nil {
		return s.fileLocation(cf, obj), true
	}
	return s.goSymbolLocation(f, obj, recvType)
}

// packageLocation jumps a package name to its package clause: a .goo file
// of that package, or the Go package index's clause position.
func (s *Server) packageLocation(f *compiler.File, pn *types.PkgName) (map[string]any, bool) {
	pkg := pn.Imported()
	for _, cf := range s.nativeFiles() {
		if cf.PackagePath == pkg.Path() && cf.AST != nil && cf.AST.Name != nil {
			start := cf.Token.Offset(cf.AST.Name.Pos())
			end := identEnd(cf.Source, start)
			r := sourceRange(cf.Source, start, end)
			return map[string]any{"targetUri": URI(cf.Name), "targetRange": r, "targetSelectionRange": r}, true
		}
	}
	dir := resolveImportDir(pkg.Path(), filepath.Dir(f.Name))
	if idx := goPackageIndex(dir); idx != nil && idx.Name == pkg.Name() {
		return goClauseLocation(idx, pkg.Name())
	}
	return nil, false
}

// selectorRecvType returns the named type of a selector's receiver, for
// disambiguating Go methods and fields. Empty for package selectors.
func selectorRecvType(f *compiler.File, id *ast.Ident) string {
	for _, x := range f.Original {
		if sel, ok := x.(*ast.SelectorExpr); ok && sel.Sel == id {
			if t := f.Info.TypeOf(sel.X); t != nil {
				return namedTypeName(t)
			}
		}
	}
	return ""
}

// namedTypeName unwraps a type to its named type's name, or "".
func namedTypeName(t types.Type) string {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}

// locationFileLine reads the file and 1-based line back out of a
// LocationLink map, for hover footers.
func locationFileLine(loc map[string]any) (string, int) {
	uri := text(loc["targetUri"])
	if uri == "" {
		uri = text(loc["uri"])
	}
	r := decodeRange(loc["targetSelectionRange"])
	if r.Start.Line == 0 && r.Start.Character == 0 && text(loc["targetUri"]) == "" {
		r = decodeRange(loc["range"])
	}
	if uri == "" {
		return "", 0
	}
	return Path(uri), r.Start.Line + 1
}

// ---------- hover ----------

func nativeHover(s *Server, m Message) (bool, error) {
	_, _, f, _, offset, ok := s.nativeCursor(m)
	if !ok {
		return false, nil
	}
	if h := s.namedArgHover(f, offset); h != "" {
		return true, s.replyResult(m, map[string]any{"contents": map[string]any{"kind": "markdown", "value": h}})
	}
	id := identAtCursor(f, offset)
	if id == nil {
		return false, nil
	}
	obj := resolveObject(f, id)
	if obj == nil {
		return false, nil
	}
	content := s.hoverContent(f, id, obj)
	if content == "" {
		return false, nil
	}
	return true, s.replyResult(m, map[string]any{"contents": map[string]any{"kind": "markdown", "value": content}})
}

// hoverContent renders one hover: a go code block with the signature in
// source names, the doc comment on the declaration, and a "defined in"
// footer. The result never contains a Goo_ generated name.
func (s *Server) hoverContent(f *compiler.File, id *ast.Ident, obj types.Object) string {
	recvType := selectorRecvType(f, id)
	switch o := obj.(type) {
	case *types.PkgName:
		text := "```go\npackage " + o.Name() + "\n```"
		if loc, ok := s.packageLocation(f, o); ok {
			if file, line := locationFileLine(loc); file != "" {
				text += "\n\n定义在 " + filepath.Base(file) + " 第 " + strconv.Itoa(line) + " 行。"
			}
		}
		return text
	case *types.Builtin:
		if b := loadBuiltinIndex().lookup(o.Name()); b != nil {
			text := "```go\n" + b.Detail + "\n```"
			if b.Doc != "" {
				text += "\n\n" + b.Doc
			}
			return text + "\n\n定义在 builtin.go 第 " + strconv.Itoa(b.Line) + " 行。"
		}
		return "```go\n" + builtinSignature(o) + "\n```"
	}
	sig, doc, file, line := s.objectHoverParts(f, obj, recvType)
	if sig == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("```go\n")
	b.WriteString(sig)
	b.WriteString("\n```")
	if doc != "" {
		b.WriteString("\n\n" + doc)
	}
	if file != "" && line > 0 {
		b.WriteString("\n\n定义在 " + filepath.Base(file) + " 第 " + strconv.Itoa(line) + " 行。")
	}
	return stripGooPrefix(b.String())
}

// objectHoverParts computes a hover's signature, doc comment and definition
// site. Functions declared in .goo render their true source signature
// (named parameters included); everything else uses types.ObjectString
// with generated names mapped back.
func (s *Server) objectHoverParts(f *compiler.File, obj types.Object, recvType string) (sig, doc, file string, line int) {
	if fn := objectSource(f, obj, sourceName(f, obj, obj.Name())); fn != nil {
		sig = nativeFuncSignature(fn)
		doc = nativeDocText(fn.Decl.Doc)
		if pos := fn.File.Fset.Position(fn.Decl.Name.Pos()); pos.Line > 0 {
			file, line = fn.File.Name, pos.Line
		}
		return sig, doc, file, line
	}
	sig = s.originalNames(types.ObjectString(obj, func(p *types.Package) string {
		if p == nil || p == f.Package || p.Path() == f.PackagePath {
			return ""
		}
		return p.Name()
	}))
	if obj.Pkg() != nil && obj.Pkg().Path() == f.Engine.RuntimePath {
		// jsonrt symbols: answer from the jsonrt source index, not
		// from the virtual generated file (see objectLocation).
		if gs := s.goSymbolFor(f, obj, recvType); gs != nil {
			return sig, gs.Doc, gs.File, gs.Line
		}
		return sig, "", "", 0
	}
	if cf := fileContaining(s.nativeFiles(), f.Fset, obj.Pos()); cf != nil {
		_, doc = declNodeAndDoc(cf, obj.Pos())
		file = cf.Name
		line = cf.Fset.Position(obj.Pos()).Line
		return sig, doc, file, line
	}
	if gs := s.goSymbolFor(f, obj, recvType); gs != nil {
		return sig, gs.Doc, gs.File, gs.Line
	}
	if obj.Pkg() == nil {
		// A universe type or constant (error, int, true, ...).
		if b := loadBuiltinIndex().lookup(obj.Name()); b != nil {
			return sig, b.Doc, "builtin.go", b.Line
		}
	}
	return sig, "", "", 0
}

// nativeFuncSignature renders a .goo function's source signature,
// including its receiver for methods.
func nativeFuncSignature(fn *compiler.Function) string {
	sig := sourceSignature(fn)
	if fn.Decl.Recv == nil || len(fn.Decl.Recv.List) == 0 {
		return sig
	}
	render := func(x any) string {
		var b bytes.Buffer
		printer.Fprint(&b, token.NewFileSet(), x)
		return b.String()
	}
	recv := fn.Decl.Recv.List[0]
	parts := []string{}
	for _, n := range recv.Names {
		parts = append(parts, n.Name)
	}
	r := strings.Join(parts, ", ")
	if r != "" {
		r += " "
	}
	r += render(recv.Type)
	return "func (" + r + ") " + strings.TrimPrefix(sig, "func ")
}

// builtinSignature renders a universe builtin's signature.
func builtinSignature(o *types.Builtin) string {
	if sig, ok := o.Type().(*types.Signature); ok {
		s := types.TypeString(sig, func(p *types.Package) string { return "" })
		return "func " + o.Name() + strings.TrimPrefix(s, "func")
	}
	return "builtin " + o.Name()
}

// ---------- universe builtins ----------

// A builtinDecl is one declaration in $GOROOT/src/builtin/builtin.go: a
// builtin function (len, println), a predeclared type (int, error, any)
// or a predeclared constant (true, nil, iota).
type builtinDecl struct {
	Name     string
	Detail   string // rendered signature, e.g. "func len(v Type) int"
	Doc      string
	File     string
	Line     int // 1-based
	Column   int // 1-based, bytes
	SelStart int // byte offset of the name in source
	SelEnd   int
}

type builtinIndex struct {
	source string
	byName map[string]*builtinDecl
}

func (b *builtinIndex) lookup(name string) *builtinDecl {
	if b == nil {
		return nil
	}
	return b.byName[name]
}

var builtinMu sync.Mutex
var builtinCached *builtinIndex
var builtinCachedPath string
var builtinCachedMod time.Time

// loadBuiltinIndex parses $GOROOT/src/builtin/builtin.go once (re-parsed
// when the file's mtime moves). types.Builtin.Type() is an invalid
// *types.Basic, so a builtin's signature and doc can only come from this
// source; the same index answers universe types and constants.
func loadBuiltinIndex() *builtinIndex {
	path := builtinFilePath()
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	builtinMu.Lock()
	defer builtinMu.Unlock()
	if builtinCached != nil && builtinCachedPath == path && builtinCachedMod.Equal(info.ModTime()) {
		return builtinCached
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	idx := parseBuiltinIndex(string(data), path)
	if idx == nil {
		return nil
	}
	builtinCached, builtinCachedPath, builtinCachedMod = idx, path, info.ModTime()
	return idx
}

// builtinFilePath locates builtin.go: the GOROOT of the toolchain running
// this process first, `go env GOROOT` as a fallback.
func builtinFilePath() string {
	if gr := runtime.GOROOT(); gr != "" {
		if p := filepath.Join(gr, "src", "builtin", "builtin.go"); fileExists(p) {
			return p
		}
	}
	if _, err := exec.LookPath("go"); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "env", "GOROOT")
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off")
	var stdout bytes.Buffer
	if err := cmd.Run(); err != nil {
		return ""
	}
	if gr := strings.TrimSpace(stdout.String()); gr != "" {
		if p := filepath.Join(gr, "src", "builtin", "builtin.go"); fileExists(p) {
			return p
		}
	}
	return ""
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func parseBuiltinIndex(source, path string) *builtinIndex {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, source, parser.ParseComments)
	if err != nil {
		return nil
	}
	idx := &builtinIndex{source: source, byName: map[string]*builtinDecl{}}
	offset := func(pos token.Pos) int {
		p := fset.Position(pos)
		return offsetFromLineCol(source, p.Line, p.Column)
	}
	add := func(name, detail, doc string, nameNode *ast.Ident) {
		p := fset.Position(nameNode.Pos())
		start := offset(nameNode.Pos())
		idx.byName[name] = &builtinDecl{
			Name: name, Detail: detail, Doc: doc, File: path,
			Line: p.Line, Column: p.Column,
			SelStart: start, SelEnd: start + len(name),
		}
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			params := goParamsStr(fset, d.Type.Params)
			results, _ := goResults(fset, d.Type.Results)
			add(d.Name.Name, "func "+d.Name.Name+"("+params+")"+results, nativeDocText(d.Doc), d.Name)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					add(s.Name.Name, "type "+s.Name.Name+" "+renderGoExpr(fset, s.Type), nativeDocText(s.Doc, d.Doc), s.Name)
					// Interface methods (error.Error) are universe
					// objects too; index them so definition/hover on
					// err.Error() lands in builtin.go.
					if iface, ok := s.Type.(*ast.InterfaceType); ok && iface.Methods != nil {
						for _, field := range iface.Methods.List {
							ft, ok := field.Type.(*ast.FuncType)
							if !ok {
								continue
							}
							params := goParamsStr(fset, ft.Params)
							results, _ := goResults(fset, ft.Results)
							for _, name := range field.Names {
								add(name.Name, "func ("+s.Name.Name+") "+name.Name+"("+params+")"+results, nativeDocText(field.Doc, field.Comment), name)
							}
						}
					}
				case *ast.ValueSpec:
					kind := "var"
					if d.Tok == token.CONST {
						kind = "const"
					}
					for _, name := range s.Names {
						detail := kind + " " + name.Name
						if s.Type != nil {
							detail += " " + renderGoExpr(fset, s.Type)
						}
						add(name.Name, detail, nativeDocText(s.Doc, d.Doc), name)
					}
				}
			}
		}
	}
	return idx
}

// builtinLocation jumps a universe name to its declaration in builtin.go.
func (s *Server) builtinLocation(name string) (map[string]any, bool) {
	idx := loadBuiltinIndex()
	b := idx.lookup(name)
	if b == nil {
		return nil, false
	}
	r := sourceRange(idx.source, b.SelStart, b.SelEnd)
	return map[string]any{"targetUri": URI(b.File), "targetRange": r, "targetSelectionRange": r}, true
}

// gooPrefixRe is the last line of defence for hover text: any generated
// name the back-translation maps missed still loses its Goo_ prefix
// before the client ever sees it.
var gooPrefixRe = regexp.MustCompile(`Goo_(\p{L}[\p{L}\p{N}_]*)`)

func stripGooPrefix(s string) string {
	return gooPrefixRe.ReplaceAllString(s, "$1")
}

// ---------- definition ----------

func nativeDefinition(s *Server, m Message) (bool, error) {
	_, _, f, source, offset, ok := s.nativeCursor(m)
	if !ok {
		return false, nil
	}
	if loc, ok := s.namedArgLocation(f, offset); ok {
		return true, s.replyResult(m, loc)
	}
	id := identAtCursor(f, offset)
	if id == nil {
		return false, nil
	}
	obj := resolveObject(f, id)
	if obj == nil {
		return false, nil
	}
	if b, isBuiltin := obj.(*types.Builtin); isBuiltin {
		if loc, ok := s.builtinLocation(b.Name()); ok {
			start := f.Token.Offset(id.Pos())
			end := identEnd(source, start)
			loc["originSelectionRange"] = sourceRange(source, start, end)
			return true, s.replyResult(m, loc)
		}
		return false, nil // no GOROOT to read builtins from
	}
	loc, ok := s.objectLocation(f, obj, selectorRecvType(f, id))
	if !ok {
		return false, nil
	}
	start := f.Token.Offset(id.Pos())
	end := identEnd(source, start)
	loc["originSelectionRange"] = sourceRange(source, start, end)
	return true, s.replyResult(m, loc)
}

// ---------- typeDefinition ----------

func nativeTypeDefinition(s *Server, m Message) (bool, error) {
	_, _, f, _, offset, ok := s.nativeCursor(m)
	if !ok {
		return false, nil
	}
	id := identAtCursor(f, offset)
	if id == nil {
		return false, nil
	}
	obj := resolveObject(f, id)
	if obj == nil {
		return false, nil
	}
	named := typeDefinitionTarget(obj)
	if named == nil {
		return false, nil
	}
	loc, ok := s.objectLocation(f, named.Obj(), selectorRecvType(f, id))
	if !ok {
		return false, nil
	}
	return true, s.replyResult(m, loc)
}

// typeDefinitionTarget unwraps an object to the named type its definition
// should jump to: the type itself for a type name, the receiver type for
// a method, the (unwrapped) value type for anything else.
func typeDefinitionTarget(obj types.Object) *types.Named {
	switch o := obj.(type) {
	case *types.TypeName:
		return unwrapNamed(o.Type())
	case *types.Var:
		return unwrapNamed(o.Type())
	case *types.Const:
		return unwrapNamed(o.Type())
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
			return unwrapNamed(sig.Recv().Type())
		}
		return nil
	}
	return nil
}

// unwrapNamed strips pointers, slices, arrays, maps and channels down to
// the named type inside, if any.
func unwrapNamed(t types.Type) *types.Named {
	for t != nil {
		switch u := t.(type) {
		case *types.Named:
			return u
		case *types.Pointer:
			t = u.Elem()
		case *types.Slice:
			t = u.Elem()
		case *types.Array:
			t = u.Elem()
		case *types.Map:
			t = u.Elem()
		case *types.Chan:
			t = u.Elem()
		default:
			if n, ok := types.Unalias(t).(*types.Named); ok {
				return n
			}
			return nil
		}
	}
	return nil
}

// ---------- implementation ----------

func nativeImplementation(s *Server, m Message) (bool, error) {
	_, _, f, _, offset, ok := s.nativeCursor(m)
	if !ok {
		return false, nil
	}
	id := identAtCursor(f, offset)
	if id == nil {
		return false, nil
	}
	obj := resolveObject(f, id)
	if obj == nil {
		return false, nil
	}
	locs, handled := s.implementations(f, obj)
	if !handled {
		return false, nil
	}
	if locs == nil {
		locs = []any{}
	}
	return true, s.replyResult(m, locs)
}

// implementations finds the implementations of an interface (or interface
// method), or the interfaces a concrete type (or method) implements.
// handled is false when the object is not a type or method at all.
//
// Coverage: every named type in the module, plus every named type in the
// packages the module (transitively) imports — those packages are already
// type-checked in memory (Engine.Imported), so no extra loading is
// needed. The universe error interface is included as an interface
// candidate. Standard-library packages the module does NOT import are
// out of scope: there is no global index to enumerate them, and scanning
// all of stdlib per request (go list std + parse and type-check every
// package) would cost seconds and a large index for a single request.
// A request whose answer is stdlib-wide therefore returns the module +
// imported-packages subset; that is the accepted, documented limitation.
func (s *Server) implementations(f *compiler.File, obj types.Object) ([]any, bool) {
	namedTypes := s.moduleNamedTypes()
	seenNamed := map[*types.Named]bool{}
	for _, nt := range namedTypes {
		seenNamed[nt] = true
	}
	namedTypes = append(namedTypes, s.importedNamedTypes(f, seenNamed)...)
	interfaces := []*types.Named{}
	concrete := []*types.Named{}
	for _, nt := range namedTypes {
		if _, isIface := nt.Underlying().(*types.Interface); isIface {
			interfaces = append(interfaces, nt)
		} else {
			concrete = append(concrete, nt)
		}
	}
	// The universe error interface is implemented by any type with an
	// Error() string method; it lives in no package scope.
	if errObj := types.Universe.Lookup("error"); errObj != nil {
		if tn, ok := errObj.(*types.TypeName); ok {
			if nt, ok := tn.Type().(*types.Named); ok && !seenNamed[nt] {
				interfaces = append(interfaces, nt)
			}
		}
	}
	// The unexported runtime.stringer interface (String() string) is
	// implemented by any type with a String method, but the runtime
	// package is never in Engine.Imported — nothing in the module
	// imports it — so it cannot come from importedNamedTypes. Synthesize
	// it like the universe error; objectLocation resolves it through the
	// runtime package index (its unexported declarations are indexed too).
	interfaces = append(interfaces, runtimeStringer())
	seen := map[types.Object]bool{}
	var locs []any
	add := func(o types.Object) {
		if o == nil || seen[o] {
			return
		}
		seen[o] = true
		if loc, ok := s.objectLocation(f, o, ""); ok {
			locs = append(locs, loc)
		}
	}
	implements := func(nt *types.Named, iface *types.Interface) bool {
		if types.Implements(nt, iface) || types.Implements(types.NewPointer(nt), iface) {
			return true
		}
		// A public method's Chinese name is Goo_-prefixed in the
		// checked types while the interface method keeps its source
		// name, so plain types.Implements misses it.
		return implementsBySourceName(nt, iface)
	}
	methodOf := func(nt *types.Named, name string) types.Object {
		for _, typ := range []types.Type{nt, types.NewPointer(nt)} {
			if m, _, _ := types.LookupFieldOrMethod(typ, true, nt.Obj().Pkg(), name); m != nil {
				return m
			}
			// Same rename: the implementing method may be Goo_-prefixed
			// while the interface method keeps its source name.
			if m, _, _ := types.LookupFieldOrMethod(typ, true, nt.Obj().Pkg(), "Goo_"+name); m != nil {
				return m
			}
		}
		return nil
	}
	switch o := obj.(type) {
	case *types.TypeName:
		nt, ok := o.Type().(*types.Named)
		if !ok {
			return nil, false
		}
		if iface, isIface := nt.Underlying().(*types.Interface); isIface {
			// Interface type: every type implementing it.
			for _, cand := range namedTypes {
				if cand == nt {
					continue
				}
				if implements(cand, iface) {
					add(cand.Obj())
				}
			}
			return sortLocations(locs), true
		}
		// Concrete type: every interface it implements.
		for _, it := range interfaces {
			if implements(nt, it.Underlying().(*types.Interface)) {
				add(it.Obj())
			}
		}
		return sortLocations(locs), true
	case *types.Func:
		sig, ok := o.Type().(*types.Signature)
		if !ok || sig.Recv() == nil {
			return nil, false
		}
		nt := unwrapNamed(sig.Recv().Type())
		if nt == nil {
			return nil, false
		}
		if _, isIface := nt.Underlying().(*types.Interface); isIface {
			// Interface method: the same method on every implementing type.
			iface := nt.Underlying().(*types.Interface)
			for _, cand := range concrete {
				if implements(cand, iface) {
					add(methodOf(cand, o.Name()))
				}
			}
			return sortLocations(locs), true
		}
		// Concrete method: the interface methods it implements.
		for _, it := range interfaces {
			iface := it.Underlying().(*types.Interface)
			if !implements(nt, iface) {
				continue
			}
			if m, _, _ := types.LookupFieldOrMethod(it, true, it.Obj().Pkg(), o.Name()); m != nil {
				add(m)
			} else if m, _, _ := types.LookupFieldOrMethod(it, true, it.Obj().Pkg(), strings.TrimPrefix(o.Name(), "Goo_")); m != nil {
				// A public method's Chinese name is Goo_-prefixed in
				// the checked types; the interface method keeps its
				// source name.
				add(m)
			}
		}
		return sortLocations(locs), true
	}
	return nil, false
}

// runtimeStringer synthesizes the unexported runtime.stringer interface
// (type stringer interface { String() string }, runtime/error.go) for
// implementation search: the runtime package is never type-checked in the
// analysis, so there is no checked object for it. The synthesized Named
// carries the runtime package path and a receiver of its own type on the
// method, so objectLocation resolves both the type and its method through
// the runtime package index to the real declarations.
func runtimeStringer() *types.Named {
	runtimePkg := types.NewPackage("runtime", "runtime")
	name := types.NewTypeName(token.NoPos, runtimePkg, "stringer", nil)
	nt := types.NewNamed(name, nil, nil)
	recv := types.NewVar(token.NoPos, runtimePkg, "", nt)
	sig := types.NewSignatureType(recv, nil, nil, types.NewTuple(), types.NewTuple(types.NewVar(token.NoPos, runtimePkg, "", types.Typ[types.String])), false)
	method := types.NewFunc(token.NoPos, runtimePkg, "String", sig)
	nt.SetUnderlying(types.NewInterfaceType([]*types.Func{method}, nil).Complete())
	return nt
}

// implementsBySourceName reports whether nt implements iface comparing
// methods by their goo source names. The lowering renames a public
// method's Chinese name with a Goo_ prefix (a pub FuncDecl is renamed,
// but the same-named method of an interface is not), so types.Implements
// — which compares generated names — misses a cross-package public method
// such as lib.方块's Goo_面积 implementing 形状's 面积. Two methods match
// when their names agree up to the Goo_ prefix on one side and their
// receiver-less signatures are identical.
func implementsBySourceName(nt *types.Named, iface *types.Interface) bool {
	type method struct {
		name string
		sig  *types.Signature
	}
	var cand []method
	for _, typ := range []types.Type{nt, types.NewPointer(nt)} {
		ms := types.NewMethodSet(typ)
		for i := 0; i < ms.Len(); i++ {
			fn, ok := ms.At(i).Obj().(*types.Func)
			if !ok {
				continue
			}
			sig, ok := fn.Type().(*types.Signature)
			if !ok {
				continue
			}
			cand = append(cand, method{fn.Name(), sig})
		}
	}
	nameMatch := func(a, b string) bool {
		return a == b || a == "Goo_"+b || b == "Goo_"+a
	}
	sigMatch := func(a, b *types.Signature) bool {
		return a.Variadic() == b.Variadic() &&
			types.Identical(a.Params(), b.Params()) &&
			types.Identical(a.Results(), b.Results())
	}
	for i := 0; i < iface.NumMethods(); i++ {
		im := iface.Method(i)
		isig, ok := im.Type().(*types.Signature)
		if !ok {
			return false
		}
		found := false
		for _, cm := range cand {
			if nameMatch(cm.name, im.Name()) && sigMatch(cm.sig, isig) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// moduleNamedTypes collects every named type declared in the module's
// checked files.
func (s *Server) moduleNamedTypes() []*types.Named {
	seen := map[*types.Named]bool{}
	var out []*types.Named
	for _, cf := range s.nativeFiles() {
		if cf.Info == nil {
			continue
		}
		for _, o := range cf.Info.Defs {
			tn, ok := o.(*types.TypeName)
			if !ok {
				continue
			}
			if nt, ok := tn.Type().(*types.Named); ok && !seen[nt] {
				seen[nt] = true
				out = append(out, nt)
			}
		}
	}
	return out
}

// importedNamedTypes collects every named type declared in the packages
// the module imports (Engine.Imported, already type-checked by the
// analysis). Types the module itself declares are already in seen
// (moduleNamedTypes covers them); the runtime package is skipped here —
// its only named type is Json, which moduleNamedTypes already finds
// through the checked runtime file. seen dedupes against the module list.
func (s *Server) importedNamedTypes(f *compiler.File, seen map[*types.Named]bool) []*types.Named {
	var out []*types.Named
	for _, pkg := range f.Engine.Imported {
		if pkg == nil || pkg.Path() == f.Engine.RuntimePath {
			continue
		}
		for _, name := range pkg.Scope().Names() {
			tn, ok := pkg.Scope().Lookup(name).(*types.TypeName)
			if !ok {
				continue
			}
			nt, ok := tn.Type().(*types.Named)
			if !ok || seen[nt] {
				continue
			}
			seen[nt] = true
			out = append(out, nt)
		}
	}
	return out
}

// sortLocations orders implementation results deterministically.
func sortLocations(locs []any) []any {
	sort.Slice(locs, func(i, j int) bool {
		a, b := obj(locs[i]), obj(locs[j])
		ua, ub := text(a["targetUri"]), text(b["targetUri"])
		if ua != ub {
			return ua < ub
		}
		ra, rb := decodeRange(a["targetSelectionRange"]), decodeRange(b["targetSelectionRange"])
		if ra.Start.Line != rb.Start.Line {
			return ra.Start.Line < rb.Start.Line
		}
		return ra.Start.Character < rb.Start.Character
	})
	return locs
}

// ---------- named arguments ----------

// namedArgAt resolves a named-argument label (标题 in 创建窗口(标题: ...))
// to the parameter it names. The label is not a checked object, so it is
// found lexically: the identifier must be the key of a KeyValueExpr whose
// direct parent is a call.
func (s *Server) namedArgAt(f *compiler.File, offset int) (target *compiler.File, name *ast.Ident, field *ast.Field, fn *compiler.Function, ok bool) {
	id := identAtCursor(f, offset)
	if id == nil {
		return nil, nil, nil, nil, false
	}
	var kv *ast.KeyValueExpr
	for _, x := range f.Original {
		if k, isKV := x.(*ast.KeyValueExpr); isKV && k.Key == id {
			kv = k
			break
		}
	}
	if kv == nil {
		return nil, nil, nil, nil, false
	}
	var parent ast.Expr
	var span int64 = -1
	for _, x := range f.Original {
		if x == kv {
			continue
		}
		// A dot-imported call's Fun was replaced by a selector whose
		// X has no position, so the call's Pos() is NoPos and its span
		// would swallow the file (an outer call would win as the
		// parent). The selector's Sel keeps the original identifier
		// position; use it as the call's start.
		start := x.Pos()
		if !start.IsValid() {
			if c, ok := x.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
					start = sel.Sel.Pos()
				}
			}
		}
		if !start.IsValid() {
			continue
		}
		if start <= kv.Pos() && kv.End() <= x.End() {
			if d := int64(x.End() - start); span < 0 || d < span {
				parent, span = x, d
			}
		}
	}
	call, isCall := parent.(*ast.CallExpr)
	if !isCall {
		return nil, nil, nil, nil, false
	}
	fn = callSource(f, call)
	if fn == nil {
		// A dot-imported call: callSource only knows the current
		// package, and the lowering replaced the bare identifier with
		// a package selector. Resolve the Fun identifier to its
		// checked function object, then to its declaration.
		fn = s.dotImportCallFunc(f, call)
	}
	if fn == nil {
		return nil, nil, nil, nil, false
	}
	for _, field := range fn.Decl.Type.Params.List {
		if _, named := fn.File.Ext.Named[field]; !named {
			continue
		}
		for _, n := range field.Names {
			if n.Name == id.Name || compiler.ExportName(n.Name) == id.Name {
				return fn.File, n, field, fn, true
			}
		}
	}
	return nil, nil, nil, nil, false
}

// dotImportCallFunc resolves a call whose Fun is a bare dot-imported
// identifier. The lowering replaced the identifier with a package
// selector, so the function is found through the identifier's checked
// object (resolveObject's replaced-identifier fallback) instead of
// through the current package's function table.
func (s *Server) dotImportCallFunc(f *compiler.File, c *ast.CallExpr) *compiler.Function {
	var id *ast.Ident
	switch fun := c.Fun.(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		// The lowering replaced the bare dot-imported identifier with
		// a selector whose Sel carries the generated name at the
		// original position; resolve through it. A genuine qualified
		// call's Sel is guarded out by resolveReplacedIdent, so this
		// cannot resolve a selector part.
		id = fun.Sel
	default:
		return nil
	}
	fn, ok := resolveObject(f, id).(*types.Func)
	if !ok {
		return nil
	}
	return objectSource(f, fn, sourceName(f, fn, fn.Name()))
}

// namedArgLocation jumps a named-argument label to its parameter.
func (s *Server) namedArgLocation(f *compiler.File, offset int) (map[string]any, bool) {
	target, name, _, _, ok := s.namedArgAt(f, offset)
	if !ok {
		return nil, false
	}
	pos := target.Fset.Position(name.Pos())
	if pos.Line == 0 {
		return nil, false
	}
	start := offsetFromLineCol(target.Source, pos.Line, pos.Column)
	end := start + len(name.Name)
	r := sourceRange(target.Source, start, end)
	return map[string]any{"targetUri": URI(target.Name), "targetRange": r, "targetSelectionRange": r}, true
}

// namedArgHover shows a named-argument label's parameter type and default.
func (s *Server) namedArgHover(f *compiler.File, offset int) string {
	target, name, field, fn, ok := s.namedArgAt(f, offset)
	if !ok {
		return ""
	}
	render := func(x any) string {
		var b bytes.Buffer
		printer.Fprint(&b, token.NewFileSet(), x)
		return b.String()
	}
	sig := "参数 " + name.Name + " " + render(field.Type)
	if value, hasDefault := fn.File.Ext.Named[field]; hasDefault && value != nil {
		sig += " = " + render(value)
	}
	text := "```go\n" + sig + "\n```"
	if pos := target.Fset.Position(name.Pos()); pos.Line > 0 {
		text += "\n\n形参，定义在 " + filepath.Base(target.Name) + " 第 " + strconv.Itoa(pos.Line) + " 行。"
	}
	return text
}

// ---------- Go package index ----------

// A goSymbol is one exported declaration in a pure Go package, read with
// go/parser (zgo's gopkg.go shape: top-level names, methods and fields
// per receiver type, with doc comments and positions).
type goSymbol struct {
	Name     string
	Kind     string // "func", "method", "type", "var", "const", "field"
	Detail   string
	Doc      string
	File     string
	Line     int // 1-based
	Column   int // 1-based, bytes
	Type     string
	Returns  string
	Receiver string
}

type goPackage struct {
	Name         string
	Dir          string
	Top          map[string]*goSymbol
	Methods      map[string][]*goSymbol
	Fields       map[string]map[string]*goSymbol
	ClauseFile   string
	ClauseLine   int
	ClauseColumn int
	// Unexported holds unexported top-level types, vars, consts and
	// funcs. Hover and definition never resolve to them from .goo code,
	// but implementation results can point at them (e.g. the unexported
	// runtime.stringer interface a local type also implements), so they
	// are kept apart from Top and only consulted as a fallback.
	Unexported map[string]*goSymbol
}

type goIndexEntry struct {
	pkg     *goPackage
	modTime time.Time
}

var goIndexMu sync.Mutex
var goIndexCache = map[string]*goIndexEntry{}

// goDirModTime is the newest .go/.zgo mtime in dir; the index is fresh
// while it does not move.
func goDirModTime(dir string) (time.Time, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, false
	}
	var latest time.Time
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, ".zgo") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest, true
}

// goPackage returns the cached Go package index for dir.
func goPackageIndex(dir string) *goPackage {
	if dir == "" {
		return nil
	}
	mt, ok := goDirModTime(dir)
	if !ok {
		return nil
	}
	goIndexMu.Lock()
	defer goIndexMu.Unlock()
	if ent, ok := goIndexCache[dir]; ok && ent.modTime.Equal(mt) {
		return ent.pkg
	}
	pkg, _ := indexGoPackage(dir)
	goIndexCache[dir] = &goIndexEntry{pkg: pkg, modTime: mt}
	return pkg
}

var jsonrtMu sync.Mutex
var jsonrtCached *goPackage

// jsonrtPackage indexes the jsonrt runtime source (internal/jsonrt/json.go,
// embedded as jsonrt.Source) the way indexGoPackage indexes a Go package
// directory: exported top-level names, methods and fields, with doc
// comments and positions in json.go coordinates. The runtime file only
// exists as a virtual generated file, so this index — read straight from
// the embedded source — is what hover, definition
// and implementation use for Json, its methods and the runtime helpers.
// Positions are in json.go coordinates; locations built from them use
// the goo-builtin:/json.go URI.
func jsonrtPackage() *goPackage {
	jsonrtMu.Lock()
	defer jsonrtMu.Unlock()
	if jsonrtCached != nil {
		return jsonrtCached
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "json.go", jsonrt.Source, parser.ParseComments)
	if err != nil {
		return nil
	}
	gp := &goPackage{
		Name:       "gooruntime",
		Top:        map[string]*goSymbol{},
		Methods:    map[string][]*goSymbol{},
		Fields:     map[string]map[string]*goSymbol{},
		Unexported: map[string]*goSymbol{},
	}
	embedded := map[string][]string{}
	methodsByRecv := map[string]map[string]*goSymbol{}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			gp.indexGenDecl(fset, d, embedded)
		case *ast.FuncDecl:
			gp.indexFuncDecl(fset, d, methodsByRecv)
		}
	}
	for _, ms := range methodsByRecv {
		for name, m := range ms {
			gp.Methods[name] = append(gp.Methods[name], m)
		}
	}
	jsonrtCached = gp
	return gp
}

// goSymbolFor resolves a checked Go object to its indexed declaration.
// Runtime (jsonrt) symbols come from the jsonrt source index, not from a
// directory: the runtime file only exists as a virtual generated file.
func (s *Server) goSymbolFor(f *compiler.File, obj types.Object, recvType string) *goSymbol {
	pkg := obj.Pkg()
	if pkg == nil {
		return nil
	}
	if pkg.Path() == f.Engine.RuntimePath {
		return lookupGoSymbol(jsonrtPackage(), obj, recvType)
	}
	dir := resolveImportDir(pkg.Path(), filepath.Dir(f.Name))
	if dir == "" {
		return nil
	}
	idx := goPackageIndex(dir)
	if idx == nil {
		return nil
	}
	return lookupGoSymbol(idx, obj, recvType)
}

// goSymbolLocation jumps a Go object to its declaration in Go source.
// A runtime symbol lands on goo-builtin:/json.go, with json.go coordinates.
func (s *Server) goSymbolLocation(f *compiler.File, obj types.Object, recvType string) (map[string]any, bool) {
	gs := s.goSymbolFor(f, obj, recvType)
	if gs == nil {
		return nil, false
	}
	if obj.Pkg() != nil && obj.Pkg().Path() == f.Engine.RuntimePath {
		return jsonrtSymbolRange(gs, obj.Name())
	}
	return goSymbolRange(gs, obj.Name())
}

// jsonrtSymbolRange converts an indexed jsonrt symbol to a LocationLink
// on goo-builtin:/json.go, in json.go coordinates.
func jsonrtSymbolRange(gs *goSymbol, name string) (map[string]any, bool) {
	start := offsetFromLineCol(jsonrt.Source, gs.Line, gs.Column)
	end := start + len(name)
	r := sourceRange(jsonrt.Source, start, end)
	return map[string]any{"targetUri": builtinURI, "targetRange": r, "targetSelectionRange": r}, true
}

// goSymbolRange converts an indexed Go symbol to a LocationLink.
func goSymbolRange(gs *goSymbol, name string) (map[string]any, bool) {
	data, err := os.ReadFile(gs.File)
	if err != nil {
		return nil, false
	}
	src := string(data)
	start := offsetFromLineCol(src, gs.Line, gs.Column)
	end := start + len(name)
	r := sourceRange(src, start, end)
	return map[string]any{"targetUri": URI(gs.File), "targetRange": r, "targetSelectionRange": r}, true
}

// goClauseLocation jumps a package name to its package clause.
func goClauseLocation(idx *goPackage, name string) (map[string]any, bool) {
	data, err := os.ReadFile(idx.ClauseFile)
	if err != nil {
		return nil, false
	}
	src := string(data)
	start := offsetFromLineCol(src, idx.ClauseLine, idx.ClauseColumn)
	end := start + len(name)
	r := sourceRange(src, start, end)
	return map[string]any{"targetUri": URI(idx.ClauseFile), "targetRange": r, "targetSelectionRange": r}, true
}

// lookupGoSymbol finds a checked object in a Go package index. A nil
// index (jsonrt source failed to parse) answers nothing.
func lookupGoSymbol(idx *goPackage, obj types.Object, recvType string) *goSymbol {
	if idx == nil {
		return nil
	}
	switch o := obj.(type) {
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
			recv := recvType
			if recv == "" {
				recv = namedTypeName(sig.Recv().Type())
			}
			if recv != "" {
				for _, m := range idx.Methods[o.Name()] {
					if m.Receiver == recv {
						return m
					}
				}
			}
			return nil
		}
		if gs := idx.Top[o.Name()]; gs != nil {
			return gs
		}
		return idx.Unexported[o.Name()]
	case *types.Var:
		if o.IsField() {
			if recvType != "" {
				if fields, ok := idx.Fields[recvType]; ok {
					return fields[o.Name()]
				}
			}
			for _, fields := range idx.Fields {
				if gs, ok := fields[o.Name()]; ok {
					return gs
				}
			}
			return nil
		}
		if gs := idx.Top[o.Name()]; gs != nil {
			return gs
		}
		return idx.Unexported[o.Name()]
	case *types.TypeName, *types.Const:
		if gs := idx.Top[obj.Name()]; gs != nil {
			return gs
		}
		return idx.Unexported[obj.Name()]
	}
	return nil
}

// ---------- import path resolution ----------

// resolveImportDir maps an import path to a directory: same module first
// (walk up to go.mod), then go list. Borrowed from zgo's importdir.
func resolveImportDir(importPath, fromDir string) string {
	if dir, ok := moduleImportDir(importPath, fromDir); ok {
		return dir
	}
	return goListDir(importPath, fromDir)
}

func moduleImportDir(importPath, fromDir string) (string, bool) {
	dir := fromDir
	for {
		modPath, ok := readModulePath(filepath.Join(dir, "go.mod"))
		if ok {
			if importPath == modPath {
				return dir, true
			}
			if strings.HasPrefix(importPath, modPath+"/") {
				return filepath.Join(dir, strings.TrimPrefix(importPath, modPath+"/")), true
			}
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func readModulePath(goModPath string) (string, bool) {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "module "))
			if rest == "" {
				return "", false
			}
			return strings.Fields(rest)[0], true
		}
	}
	return "", false
}

// goListDir asks go list for a package directory. No network, no toolchain
// download; gives up after 10 seconds.
func goListDir(importPath, dir string) string {
	if _, err := exec.LookPath("go"); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-e", "-f", "{{.Dir}}", importPath)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return ""
	}
	return strings.TrimSpace(stdout.String())
}

// ---------- Go package indexing ----------

// indexGoPackage indexes the pure Go package in dir: exported top-level
// names, methods and struct fields, with embedded promotion. A directory
// mixing in .goo files is not a pure Go package.
func indexGoPackage(dir string) (*goPackage, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	hasGo := false
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".zgo") {
			return nil, false
		}
		if strings.HasSuffix(e.Name(), ".go") {
			hasGo = true
		}
	}
	if !hasGo {
		return nil, false
	}
	fset := token.NewFileSet()
	pkgs, _ := parser.ParseDir(fset, dir, func(fi os.FileInfo) bool {
		name := fi.Name()
		return !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") &&
			!strings.HasSuffix(name, "_test.go")
	}, parser.ParseComments)
	if len(pkgs) == 0 {
		return nil, false
	}
	var pkg *ast.Package
	for _, p := range pkgs {
		if pkg == nil || len(p.Files) > len(pkg.Files) {
			pkg = p
		}
	}
	gp := &goPackage{
		Name:       pkg.Name,
		Dir:        dir,
		Top:        map[string]*goSymbol{},
		Methods:    map[string][]*goSymbol{},
		Fields:     map[string]map[string]*goSymbol{},
		Unexported: map[string]*goSymbol{},
	}
	embedded := map[string][]string{}
	methodsByRecv := map[string]map[string]*goSymbol{}
	files := make([]string, 0, len(pkg.Files))
	for name := range pkg.Files {
		files = append(files, name)
	}
	sort.Strings(files)
	for _, name := range files {
		f := pkg.Files[name]
		if gp.ClauseFile == "" {
			pos := fset.Position(f.Package)
			gp.ClauseFile = pos.Filename
			gp.ClauseLine = pos.Line
			gp.ClauseColumn = pos.Column
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				gp.indexGenDecl(fset, d, embedded)
			case *ast.FuncDecl:
				gp.indexFuncDecl(fset, d, methodsByRecv)
			}
		}
	}
	for _, ms := range methodsByRecv {
		for name, m := range ms {
			gp.Methods[name] = append(gp.Methods[name], m)
		}
	}
	byRecv := map[string]map[string]*goSymbol{}
	for name, ms := range gp.Methods {
		for _, m := range ms {
			if byRecv[m.Receiver] == nil {
				byRecv[m.Receiver] = map[string]*goSymbol{}
			}
			byRecv[m.Receiver][name] = m
		}
	}
	gp.promote(embedded, byRecv)
	return gp, true
}

// promote copies methods and fields from embedded types onto the outer
// type when the outer type does not define them itself.
func (gp *goPackage) promote(embedded map[string][]string, methodsByRecv map[string]map[string]*goSymbol) {
	var methodsOf func(typ string, seen map[string]bool) map[string]*goSymbol
	methodsOf = func(typ string, seen map[string]bool) map[string]*goSymbol {
		if seen[typ] {
			return map[string]*goSymbol{}
		}
		seen[typ] = true
		out := map[string]*goSymbol{}
		for name, m := range methodsByRecv[typ] {
			out[name] = m
		}
		for _, emb := range embedded[typ] {
			for name, m := range methodsOf(emb, seen) {
				if _, ok := out[name]; !ok {
					out[name] = m
				}
			}
		}
		return out
	}
	var fieldsOf func(typ string, seen map[string]bool) map[string]*goSymbol
	fieldsOf = func(typ string, seen map[string]bool) map[string]*goSymbol {
		if seen[typ] {
			return map[string]*goSymbol{}
		}
		seen[typ] = true
		out := map[string]*goSymbol{}
		for name, f := range gp.Fields[typ] {
			out[name] = f
		}
		for _, emb := range embedded[typ] {
			for name, f := range fieldsOf(emb, seen) {
				if _, ok := out[name]; !ok {
					out[name] = f
				}
			}
		}
		return out
	}
	for typ := range embedded {
		for name, m := range methodsOf(typ, map[string]bool{}) {
			if _, own := methodsByRecv[typ][name]; own {
				continue
			}
			cp := *m
			cp.Receiver = typ
			gp.Methods[name] = append(gp.Methods[name], &cp)
		}
		for name, f := range fieldsOf(typ, map[string]bool{}) {
			if _, own := gp.Fields[typ][name]; own {
				continue
			}
			if gp.Fields[typ] == nil {
				gp.Fields[typ] = map[string]*goSymbol{}
			}
			gp.Fields[typ][name] = f
		}
	}
}

func (gp *goPackage) indexGenDecl(fset *token.FileSet, d *ast.GenDecl, embedded map[string][]string) {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			gs := &goSymbol{
				Name: s.Name.Name, Kind: "type",
				Doc: nativeDocText(s.Doc, d.Doc),
			}
			gs.File, gs.Line, gs.Column = goPos(fset, s.Name)
			switch t := s.Type.(type) {
			case *ast.StructType:
				gs.Detail = "type " + s.Name.Name + " struct"
				if ast.IsExported(s.Name.Name) {
					gp.indexStructFields(fset, s.Name.Name, t, embedded)
				}
			case *ast.InterfaceType:
				gs.Detail = "type " + s.Name.Name + " interface"
				gp.indexInterfaceMethods(fset, s.Name.Name, t, embedded)
			default:
				gs.Detail = "type " + s.Name.Name + " " + renderGoExpr(fset, s.Type)
			}
			if ast.IsExported(s.Name.Name) {
				gp.Top[s.Name.Name] = gs
			} else {
				gp.Unexported[s.Name.Name] = gs
			}
		case *ast.ValueSpec:
			kind := "var"
			if d.Tok == token.CONST {
				kind = "const"
			}
			typ := ""
			if s.Type != nil {
				typ = renderGoExpr(fset, s.Type)
			}
			for _, name := range s.Names {
				detail := kind + " " + name.Name
				if typ != "" {
					detail += " " + typ
				}
				gs := &goSymbol{
					Name: name.Name, Kind: kind, Detail: detail,
					Doc: nativeDocText(s.Doc, d.Doc), Type: typ,
				}
				gs.File, gs.Line, gs.Column = goPos(fset, name)
				if ast.IsExported(name.Name) {
					gp.Top[name.Name] = gs
				} else {
					gp.Unexported[name.Name] = gs
				}
			}
		}
	}
}

func (gp *goPackage) indexStructFields(fset *token.FileSet, typeName string, st *ast.StructType, embedded map[string][]string) {
	if st.Fields == nil {
		return
	}
	if gp.Fields[typeName] == nil {
		gp.Fields[typeName] = map[string]*goSymbol{}
	}
	for _, f := range st.Fields.List {
		typ := renderGoExpr(fset, f.Type)
		if len(f.Names) == 0 {
			if name, ok := embeddedTypeName(f.Type); ok {
				embedded[typeName] = append(embedded[typeName], name)
			}
			continue
		}
		for _, name := range f.Names {
			if !ast.IsExported(name.Name) {
				continue
			}
			gs := &goSymbol{
				Name: name.Name, Kind: "field",
				Detail: name.Name + " " + typ, Doc: nativeDocText(f.Doc, nil),
				Type: typ,
			}
			gs.File, gs.Line, gs.Column = goPos(fset, name)
			gp.Fields[typeName][name.Name] = gs
		}
	}
}

func (gp *goPackage) indexInterfaceMethods(fset *token.FileSet, typeName string, it *ast.InterfaceType, embedded map[string][]string) {
	if it.Methods == nil {
		return
	}
	for _, f := range it.Methods.List {
		if len(f.Names) == 0 {
			if name, ok := embeddedTypeName(f.Type); ok {
				embedded[typeName] = append(embedded[typeName], name)
			}
			continue
		}
		for _, name := range f.Names {
			ft, ok := f.Type.(*ast.FuncType)
			if !ok {
				continue
			}
			paramStr := goParamsStr(fset, ft.Params)
			resultsStr, returns := goResults(fset, ft.Results)
			gs := &goSymbol{
				Name: name.Name, Kind: "method",
				Detail:   "func " + name.Name + "(" + paramStr + ")" + resultsStr,
				Doc:      nativeDocText(f.Doc, nil),
				Returns:  returns,
				Receiver: typeName,
			}
			gs.File, gs.Line, gs.Column = goPos(fset, name)
			gp.Methods[name.Name] = append(gp.Methods[name.Name], gs)
		}
	}
}

func (gp *goPackage) indexFuncDecl(fset *token.FileSet, d *ast.FuncDecl, methodsByRecv map[string]map[string]*goSymbol) {
	paramStr := goParamsStr(fset, d.Type.Params)
	resultsStr, returns := goResults(fset, d.Type.Results)
	if d.Recv == nil {
		gs := &goSymbol{
			Name: d.Name.Name, Kind: "func",
			Detail:  "func " + d.Name.Name + "(" + paramStr + ")" + resultsStr,
			Doc:     nativeDocText(d.Doc, nil),
			Returns: returns,
		}
		gs.File, gs.Line, gs.Column = goPos(fset, d.Name)
		if ast.IsExported(d.Name.Name) {
			gp.Top[d.Name.Name] = gs
		} else {
			gp.Unexported[d.Name.Name] = gs
		}
		return
	}
	recvName, recvDisp, recvType := goReceiver(fset, d.Recv)
	if recvType == "" {
		return
	}
	gs := &goSymbol{
		Name: d.Name.Name, Kind: "method",
		Detail:   "func (" + recvName + " " + recvDisp + ") " + d.Name.Name + "(" + paramStr + ")" + resultsStr,
		Doc:      nativeDocText(d.Doc, nil),
		Returns:  returns,
		Receiver: recvType,
	}
	gs.File, gs.Line, gs.Column = goPos(fset, d.Name)
	if methodsByRecv[recvType] == nil {
		methodsByRecv[recvType] = map[string]*goSymbol{}
	}
	methodsByRecv[recvType][d.Name.Name] = gs
}

func embeddedTypeName(expr ast.Expr) (string, bool) {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name, true
	case *ast.StarExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return id.Name, true
		}
	}
	return "", false
}

func goReceiver(fset *token.FileSet, recv *ast.FieldList) (varName, dispType, baseName string) {
	if recv == nil || len(recv.List) == 0 {
		return "", "", ""
	}
	f := recv.List[0]
	varName = "r"
	if len(f.Names) > 0 {
		varName = f.Names[0].Name
	}
	dispType = renderGoExpr(fset, f.Type)
	id, ok := unwrapGoIdent(f.Type)
	if !ok {
		return "", "", ""
	}
	return varName, dispType, id.Name
}

func unwrapGoIdent(expr ast.Expr) (*ast.Ident, bool) {
	switch t := expr.(type) {
	case *ast.Ident:
		return t, true
	case *ast.StarExpr:
		return unwrapGoIdent(t.X)
	case *ast.IndexExpr:
		return unwrapGoIdent(t.X)
	case *ast.IndexListExpr:
		return unwrapGoIdent(t.X)
	}
	return nil, false
}

func goParamsStr(fset *token.FileSet, fl *ast.FieldList) string {
	parts := []string{}
	if fl == nil {
		return ""
	}
	for _, f := range fl.List {
		typ := renderGoExpr(fset, f.Type)
		if len(f.Names) == 0 {
			parts = append(parts, typ)
			continue
		}
		for _, n := range f.Names {
			parts = append(parts, n.Name+" "+typ)
		}
	}
	return strings.Join(parts, ", ")
}

func goResults(fset *token.FileSet, fl *ast.FieldList) (string, string) {
	if fl == nil || len(fl.List) == 0 {
		return "", ""
	}
	types := []string{}
	for _, f := range fl.List {
		types = append(types, renderGoExpr(fset, f.Type))
	}
	if len(types) == 1 {
		return " " + types[0], types[0]
	}
	return " (" + strings.Join(types, ", ") + ")", types[0]
}

func renderGoExpr(fset *token.FileSet, expr ast.Expr) string {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, expr); err != nil {
		return ""
	}
	return buf.String()
}

func goPos(fset *token.FileSet, node ast.Node) (string, int, int) {
	pos := fset.Position(node.Pos())
	return pos.Filename, pos.Line, pos.Column
}
