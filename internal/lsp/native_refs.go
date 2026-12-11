// Native references, rename, workspace symbols and call hierarchy.
//
// All four are answered from a whole-module reference index built over the
// checked types.Info of every .goo file (Defs/Uses/Selections) plus the
// module's .go files. The .go scan exists only to detect references the
// native path must not touch: a rename that also lives in a .go file, or
// on a lowering-synthesised node, fails with an error instead of writing
// an edit the server cannot keep consistent. Positions in the index are
// .goo source positions: lowering renames identifiers in place, so a
// checked ident's position still points at the identifier as spelled in
// the source; the range is always re-derived from the source text, never
// from the (generated) identifier length.
//
// A handler returns false whenever it cannot answer, and the request is
// answered with the method-appropriate empty result (references: empty
// list). Rename is the exception: it has no empty result, so its
// cannot-answer cases return an error instead.
package lsp

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

func init() {
	registerNative("textDocument/references", nativeReferences)
	registerNative("textDocument/rename", nativeRename)
	registerNative("textDocument/prepareRename", nativePrepareRename)
	registerNative("workspace/symbol", nativeWorkspaceSymbol)
	registerNative("textDocument/prepareCallHierarchy", nativePrepareCallHierarchy)
	registerNative("callHierarchy/incomingCalls", nativeIncomingCalls)
	registerNative("callHierarchy/outgoingCalls", nativeOutgoingCalls)
}

// refOcc is one occurrence of a types.Object in a .goo file.
type refOcc struct {
	uri  string
	rng  sourcemap.Range
	name string // source spelling of the identifier
	decl bool   // declaration (from Defs) rather than a use
}

// refIndex maps every object to its occurrences in .goo files. goOcc marks
// objects that also occur in a module .go file, and goByObj records those
// .go occurrences with ranges so references can return them; synthetic
// marks objects with at least one .goo occurrence that cannot be mapped
// back to a source identifier (a lowering-synthesised node). hier maps a
// call-hierarchy item (uri + selection start) back to the object it was
// built for, so incoming/outgoing calls can resolve items that point at
// .go files, stdlib or builtins, where no .goo cursor position exists.
type refIndex struct {
	byObj     map[types.Object][]refOcc
	goOcc     map[types.Object]bool
	goByObj   map[types.Object][]refOcc
	synthetic map[types.Object]bool
	hier      map[string]types.Object
}

// originFunc maps an instantiated generic method back to the method it was
// instantiated from, so a declaration and its uses share one index key.
// go/types hands out a fresh *types.Func for a method selected on an
// instantiated receiver (栈[int].长度 vs the declared 栈[T].长度); without
// this, references, rename and callHierarchy split one method in two:
// renaming from the declaration missed the uses, renaming from a use
// declined for having no declaration. Plain and generic functions are
// already single objects, and Origin is the identity for them.
func originFunc(obj types.Object) types.Object {
	if fn, ok := obj.(*types.Func); ok {
		return fn.Origin()
	}
	return obj
}

// The index is cached per analysis. applyAnalysis replaces s.Outputs
// wholesale, so the identity of that map is the cache key; the entry keeps
// the old map alive so its address can never be reused by a later map while
// the entry exists. Keyed by server because dual tests run two servers in
// one process.
type refIndexEntry struct {
	outputs map[string]*compiler.Output
	index   *refIndex
}

var refIndexMu sync.Mutex
var refIndexByServer = map[*Server]*refIndexEntry{}

func sameOutputMap(a, b map[string]*compiler.Output) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func (s *Server) refIndex() *refIndex {
	refIndexMu.Lock()
	defer refIndexMu.Unlock()
	if e, ok := refIndexByServer[s]; ok && sameOutputMap(e.outputs, s.Outputs) {
		return e.index
	}
	idx := buildRefIndex(s.Outputs)
	refIndexByServer[s] = &refIndexEntry{outputs: s.Outputs, index: idx}
	return idx
}

func buildRefIndex(outputs map[string]*compiler.Output) *refIndex {
	idx := &refIndex{
		byObj:     map[types.Object][]refOcc{},
		goOcc:     map[types.Object]bool{},
		goByObj:   map[types.Object][]refOcc{},
		synthetic: map[types.Object]bool{},
		hier:      map[string]types.Object{},
	}
	names := make([]string, 0, len(outputs))
	for name := range outputs {
		names = append(names, name)
	}
	sort.Strings(names)
	var engine *compiler.Engine
	for _, name := range names {
		out := outputs[name]
		if out == nil || out.File == nil {
			continue
		}
		engine = out.File.Engine
		scanRefFile(idx, out.File, URI(out.Name), false)
	}
	// .go files: only the goOcc signal matters. A declaration in a .go
	// file, or any use of a .goo symbol from .go code, forces a rename
	// (and only a rename) to fail with an error.
	if engine != nil {
		goNames := make([]string, 0, len(engine.CheckedFiles))
		for name := range engine.CheckedFiles {
			goNames = append(goNames, name)
		}
		sort.Strings(goNames)
		for _, name := range goNames {
			scanRefFile(idx, engine.CheckedFiles[name], URI(name), true)
		}
	}
	return idx
}

// scanRefFile records one file's Defs/Uses/Selections for every object it
// mentions. f.Info is the package's shared TypesInfo, so idents are
// filtered to this file's token.File. A use and a selection of the same
// identifier (a selector's Sel is in both Uses and Selections) is recorded
// once, preferring the declaration entry.
func scanRefFile(idx *refIndex, f *compiler.File, uri string, isGo bool) {
	if f == nil || f.Info == nil || f.Token == nil {
		return
	}
	type cand struct {
		obj  types.Object
		decl bool
		id   *ast.Ident
	}
	byPos := map[token.Pos]cand{}
	add := func(id *ast.Ident, obj types.Object, decl bool) {
		if id == nil || obj == nil || !inTokenFile(f.Token, id.Pos()) {
			return
		}
		// Generic methods: one index key for the declaration and every
		// use, whatever the receiver was instantiated with.
		obj = originFunc(obj)
		if old, ok := byPos[id.Pos()]; ok {
			if decl && !old.decl {
				byPos[id.Pos()] = cand{obj, decl, id}
			}
			return
		}
		byPos[id.Pos()] = cand{obj, decl, id}
	}
	for id, obj := range f.Info.Defs {
		add(id, obj, true)
	}
	for id, obj := range f.Info.Uses {
		add(id, obj, false)
	}
	for sel, selection := range f.Info.Selections {
		if selection == nil {
			continue
		}
		add(sel.Sel, selection.Obj(), false)
	}
	for _, c := range byPos {
		if isGo {
			idx.goOcc[c.obj] = true
			// A .go occurrence is a real source position (the generated
			// Goo_ spelling), so references can return it; rename fails
			// whenever goOcc is set.
			if rng, name, ok := sourceIdentRange(f, c.id.Pos()); ok {
				idx.goByObj[c.obj] = append(idx.goByObj[c.obj], refOcc{uri: uri, rng: rng, name: name, decl: c.decl})
			}
			continue
		}
		rng, name, ok := sourceIdentRange(f, c.id.Pos())
		if !ok || (name != c.id.Name && compiler.ExportName(name) != c.id.Name) {
			// A lowering-synthesised node: no source identifier spells
			// this occurrence, so it can never be edited safely.
			idx.synthetic[c.obj] = true
			continue
		}
		idx.byObj[c.obj] = append(idx.byObj[c.obj], refOcc{uri: uri, rng: rng, name: name, decl: c.decl})
	}
}

func inTokenFile(tf *token.File, pos token.Pos) bool {
	if tf == nil || pos == token.NoPos {
		return false
	}
	base := tf.Pos(0)
	return pos >= base && pos < base+token.Pos(tf.Size())
}

// sourceIdentAt returns the identifier as spelled in the source at the
// byte offset, or false when the offset is not at an identifier start.
func sourceIdentAt(src string, off int) (string, bool) {
	if off < 0 || off >= len(src) {
		return "", false
	}
	r, _ := utf8.DecodeRuneInString(src[off:])
	if r != '_' && !unicode.IsLetter(r) {
		return "", false
	}
	end := off
	for end < len(src) {
		r, n := utf8.DecodeRuneInString(src[end:])
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		end += n
	}
	return src[off:end], true
}

// sourceIdentRange is the source range of the identifier starting at pos.
// The lowered AST keeps original positions but renamed (longer) spellings,
// so the end is always derived from the source text.
func sourceIdentRange(f *compiler.File, pos token.Pos) (sourcemap.Range, string, bool) {
	off := f.Token.Offset(pos)
	name, ok := sourceIdentAt(f.Source, off)
	if !ok {
		return sourcemap.Range{}, "", false
	}
	return sourcemap.Range{Start: sourcemap.At(f.Source, off), End: sourcemap.At(f.Source, off+len(name))}, name, true
}

// objectAtCursor resolves the identifier under the cursor to its checked
// object (Engine.Objects is keyed by file name + source offset). The
// cursor may sit just past the end of the identifier.
func (s *Server) objectAtCursor(uri string, pos sourcemap.Position) (types.Object, *compiler.File) {
	f := s.completionFile(uri)
	if f == nil || f.Info == nil || f.Engine == nil || f.Token == nil {
		return nil, nil
	}
	off := sourcemap.Offset(f.Source, pos)
	for _, x := range f.Original {
		id, ok := x.(*ast.Ident)
		if !ok {
			continue
		}
		start := f.Token.Offset(id.Pos())
		name, ok := sourceIdentAt(f.Source, start)
		if !ok {
			continue
		}
		if off < start || off > start+len(name) {
			continue
		}
		if o := f.Engine.Objects[f.Name+":"+strconv.Itoa(start)]; o != nil {
			return originFunc(o), f
		}
	}
	return nil, f
}

func validGoIdent(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

func nativeReferences(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	pos := decodePosition(params["position"])
	target, _ := s.objectAtCursor(uri, pos)
	if target == nil {
		return false, nil
	}
	idx := s.refIndex()
	occs := append(append([]refOcc{}, idx.byObj[target]...), idx.goByObj[target]...)
	if len(occs) == 0 {
		return false, nil
	}
	includeDecl := false
	if ctx, ok := params["context"].(map[string]any); ok {
		if v, ok := ctx["includeDeclaration"].(bool); ok {
			includeDecl = v
		}
	}
	// Deterministic order: the declaration first, then every other
	// occurrence by file and position, .goo and .go alike.
	sort.Slice(occs, func(i, j int) bool {
		if occs[i].decl != occs[j].decl {
			return occs[i].decl
		}
		if occs[i].uri != occs[j].uri {
			return occs[i].uri < occs[j].uri
		}
		a, b := occs[i].rng.Start, occs[j].rng.Start
		return a.Line < b.Line || a.Line == b.Line && a.Character < b.Character
	})
	locs := []any{}
	for _, o := range occs {
		if o.decl && !includeDecl {
			continue
		}
		locs = append(locs, map[string]any{"uri": o.uri, "range": o.rng})
	}
	if err := s.replyResult(m, locs); err != nil {
		return false, err
	}
	return true, nil
}

// nativePrepareRename validates that the symbol at the cursor can be
// renamed (the same checks rename itself applies) and returns the
// identifier range to edit, so the client can refuse up front with the
// reason instead of after the user types a new name.
func nativePrepareRename(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	pos := decodePosition(params["position"])
	target, f := s.objectAtCursor(uri, pos)
	if target == nil || f == nil {
		return false, fmt.Errorf("no symbol at this position")
	}
	if _, ok := target.(*types.PkgName); ok {
		return false, fmt.Errorf("cannot rename a package")
	}
	idx := s.refIndex()
	if idx.goOcc[target] {
		return false, fmt.Errorf("cannot rename: symbol is also referenced from .go files")
	}
	if idx.synthetic[target] {
		return false, fmt.Errorf("cannot rename: symbol has generated occurrences with no source identifier")
	}
	occs := idx.byObj[target]
	if len(occs) == 0 {
		return false, fmt.Errorf("symbol has no occurrences in this module")
	}
	hasDecl := false
	for _, o := range occs {
		if o.decl {
			hasDecl = true
			break
		}
	}
	if !hasDecl {
		return false, fmt.Errorf("cannot rename a symbol declared outside this module")
	}
	off := sourcemap.Offset(f.Source, pos)
	for _, x := range f.Original {
		id, ok := x.(*ast.Ident)
		if !ok {
			continue
		}
		start := f.Token.Offset(id.Pos())
		name, ok := sourceIdentAt(f.Source, start)
		if !ok || off < start || off > start+len(name) {
			continue
		}
		rng := sourcemap.Range{Start: sourcemap.At(f.Source, start), End: sourcemap.At(f.Source, start+len(name))}
		if err := s.replyResult(m, map[string]any{"range": rng, "placeholder": name}); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, fmt.Errorf("no symbol at this position")
}

func nativeRename(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	newName := text(params["newName"])
	if !validGoIdent(newName) {
		return false, fmt.Errorf("not a valid identifier: %q", newName)
	}
	pos := decodePosition(params["position"])
	target, _ := s.objectAtCursor(uri, pos)
	if target == nil {
		return false, fmt.Errorf("no symbol at this position")
	}
	switch target.(type) {
	case *types.PkgName:
		// Renaming a package is not a symbol rename.
		return false, fmt.Errorf("cannot rename a package")
	}
	idx := s.refIndex()
	// Any occurrence in a .go file, or any occurrence on a lowering
	// synthesised node, cannot be renamed: the .go side needs the
	// generated Goo_ name, and a synthesised node has no source
	// identifier to edit. There is no backend left that could rename
	// the Go side, so this fails instead of renaming half the uses.
	if idx.goOcc[target] {
		return false, fmt.Errorf("cannot rename: symbol is also referenced from .go files")
	}
	if idx.synthetic[target] {
		return false, fmt.Errorf("cannot rename: symbol has generated occurrences with no source identifier")
	}
	occs := idx.byObj[target]
	if len(occs) == 0 {
		return false, fmt.Errorf("symbol has no occurrences in this module")
	}
	hasDecl := false
	for _, o := range occs {
		if o.decl {
			hasDecl = true
			break
		}
	}
	if !hasDecl {
		// Declared outside the module (stdlib, runtime): nothing in
		// .goo owns this symbol.
		return false, fmt.Errorf("cannot rename a symbol declared outside this module")
	}
	byFile := map[string][]refOcc{}
	for _, o := range occs {
		byFile[o.uri] = append(byFile[o.uri], o)
	}
	uris := make([]string, 0, len(byFile))
	for u := range byFile {
		uris = append(uris, u)
	}
	sort.Strings(uris)
	changes := []any{}
	for _, u := range uris {
		fileOccs := byFile[u]
		sort.Slice(fileOccs, func(i, j int) bool {
			a, b := fileOccs[i].rng.Start, fileOccs[j].rng.Start
			return a.Line < b.Line || a.Line == b.Line && a.Character < b.Character
		})
		edits := []any{}
		for _, o := range fileOccs {
			edits = append(edits, map[string]any{"range": o.rng, "newText": newName})
		}
		doc := map[string]any{"uri": u}
		if v, ok := s.Versions[u]; ok {
			doc["version"] = v
		}
		changes = append(changes, map[string]any{"textDocument": doc, "edits": edits})
	}
	if err := s.replyResult(m, map[string]any{"documentChanges": changes}); err != nil {
		return false, err
	}
	return true, nil
}

// sortedOutputs returns the module's .goo outputs in name order so results
// are deterministic (s.Outputs is a map).
func sortedOutputs(s *Server) []*compiler.Output {
	names := make([]string, 0, len(s.Outputs))
	for name := range s.Outputs {
		names = append(names, name)
	}
	sort.Strings(names)
	outs := make([]*compiler.Output, 0, len(names))
	for _, name := range names {
		if out := s.Outputs[name]; out != nil && out.File != nil && out.File.AST != nil {
			outs = append(outs, out)
		}
	}
	return outs
}

// declRange validates a declaration's full span; lowering never moves a
// declaration's endpoints, but a rewritten node can leave an end behind
// its start, in which case the name range is the safe span.
func declRange(f *compiler.File, start, end token.Pos, fallback sourcemap.Range) sourcemap.Range {
	if !start.IsValid() || !end.IsValid() {
		return fallback
	}
	a, b := f.Token.Offset(start), f.Token.Offset(end)
	if a < 0 || b <= a || b > len(f.Source) {
		return fallback
	}
	return sourcemap.Range{Start: sourcemap.At(f.Source, a), End: sourcemap.At(f.Source, b)}
}

func nativeWorkspaceSymbol(s *Server, m Message) (bool, error) {
	query := text(obj(m["params"])["query"])
	symbols := []any{}
	for _, out := range sortedOutputs(s) {
		f := out.File
		uri := URI(out.Name)
		pkgName := ""
		if f.AST.Name != nil {
			pkgName = f.AST.Name.Name
		}
		add := func(name string, kind int, full sourcemap.Range, container string) {
			if query != "" && !strings.HasPrefix(strings.ToLower(name), strings.ToLower(query)) && !MatchPinyin(name, query) {
				return
			}
			symbols = append(symbols, map[string]any{
				"name": name, "kind": kind,
				"location":      map[string]any{"uri": uri, "range": full},
				"containerName": container,
			})
		}
		for _, decl := range f.AST.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				name, ok := sourceIdentAt(f.Source, f.Token.Offset(d.Name.Pos()))
				if !ok {
					continue
				}
				sel, _, ok := sourceIdentRange(f, d.Name.Pos())
				if !ok {
					continue
				}
				kind := 12
				container := pkgName
				if d.Recv != nil && len(d.Recv.List) > 0 {
					kind = 6
					if recv, ok := sourceIdentAt(f.Source, f.Token.Offset(d.Recv.List[0].Type.Pos())); ok {
						container = recv
					} else {
						// Pointer receiver: the ident sits one byte in.
						if recv, ok := sourceIdentAt(f.Source, f.Token.Offset(d.Recv.List[0].Type.Pos())+1); ok {
							container = recv
						}
					}
				}
				add(name, kind, declRange(f, d.Pos(), d.End(), sel), container)
			case *ast.GenDecl:
				switch d.Tok {
				case token.TYPE:
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok {
							continue
						}
						name, ok := sourceIdentAt(f.Source, f.Token.Offset(ts.Name.Pos()))
						if !ok {
							continue
						}
						sel, _, ok := sourceIdentRange(f, ts.Name.Pos())
						if !ok {
							continue
						}
						kind := 5
						switch ts.Type.(type) {
						case *ast.StructType:
							kind = 23
						case *ast.InterfaceType:
							kind = 11
						}
						add(name, kind, declRange(f, ts.Pos(), ts.End(), sel), pkgName)
						// Struct fields and interface methods are
						// symbols of the type, not of the package:
						// they are searchable with the type as
						// container.
						typeName := name
						fieldRange := func(field *ast.Field, fallback sourcemap.Range) sourcemap.Range {
							return declRange(f, field.Pos(), field.End(), fallback)
						}
						if st, ok := ts.Type.(*ast.StructType); ok {
							for _, field := range st.Fields.List {
								if len(field.Names) == 0 {
									// Embedded field: named by its
									// type expression, as in
									// documentSymbol.
									typeSrc := strings.TrimSpace(f.Source[f.Token.Offset(field.Type.Pos()):f.Token.Offset(field.Type.End())])
									typeRng := sourcemap.Range{Start: sourcemap.At(f.Source, f.Token.Offset(field.Type.Pos())), End: sourcemap.At(f.Source, f.Token.Offset(field.Type.End()))}
									add(typeSrc, 8, fieldRange(field, typeRng), typeName)
									continue
								}
								for _, id := range field.Names {
									fname, ok := sourceIdentAt(f.Source, f.Token.Offset(id.Pos()))
									if !ok {
										continue
									}
									fsel, _, ok := sourceIdentRange(f, id.Pos())
									if !ok {
										continue
									}
									add(fname, 8, fieldRange(field, fsel), typeName)
								}
							}
						}
						if it, ok := ts.Type.(*ast.InterfaceType); ok {
							for _, field := range it.Methods.List {
								if _, ok := field.Type.(*ast.FuncType); !ok {
									continue
								}
								for _, id := range field.Names {
									mname, ok := sourceIdentAt(f.Source, f.Token.Offset(id.Pos()))
									if !ok {
										continue
									}
									msel, _, ok := sourceIdentRange(f, id.Pos())
									if !ok {
										continue
									}
									add(mname, 6, fieldRange(field, msel), typeName)
								}
							}
						}
					}
				case token.VAR, token.CONST:
					kind := 13
					if d.Tok == token.CONST {
						kind = 14
					}
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for _, id := range vs.Names {
							name, ok := sourceIdentAt(f.Source, f.Token.Offset(id.Pos()))
							if !ok {
								continue
							}
							sel, _, ok := sourceIdentRange(f, id.Pos())
							if !ok {
								continue
							}
							add(name, kind, declRange(f, vs.Pos(), vs.End(), sel), pkgName)
						}
					}
				}
			}
		}
	}
	if len(symbols) > 200 {
		symbols = symbols[:200]
	}
	if err := s.replyResult(m, symbols); err != nil {
		return false, err
	}
	return true, nil
}

// --- call hierarchy ---

// declOcc returns the .goo declaration occurrence of an object, if any.
func (idx *refIndex) declOcc(obj types.Object) (refOcc, bool) {
	for _, o := range idx.byObj[obj] {
		if o.decl {
			return o, true
		}
	}
	return refOcc{}, false
}

// funcDeclAt finds the FuncDecl whose name starts at the given source
// offset in f.
func funcDeclAt(f *compiler.File, nameOff int) *ast.FuncDecl {
	for _, d := range f.Declarations {
		if f.Token.Offset(d.Name.Pos()) == nameOff {
			return d
		}
	}
	return nil
}

// hierarchyItem builds a CallHierarchyItem for a FuncDecl in f.
func hierarchyItem(f *compiler.File, uri string, d *ast.FuncDecl) (map[string]any, bool) {
	sel, name, ok := sourceIdentRange(f, d.Name.Pos())
	if !ok {
		return nil, false
	}
	kind := 12
	if d.Recv != nil {
		kind = 6
	}
	return map[string]any{
		"name": name, "kind": kind, "uri": uri,
		"range":          declRange(f, d.Pos(), d.End(), sel),
		"selectionRange": sel,
	}, true
}

// hierKey identifies a call-hierarchy item the native side built, so
// incoming/outgoing calls can resolve it back to its object even when the
// item points at a .go file, stdlib or a builtin, where no .goo cursor
// position exists to re-resolve from. The registry lives in the refIndex
// and dies with the analysis it was built from, so a registered object is
// always from the current analysis and compares equal with the objects
// calleeObject hands out.
func hierKey(uri string, sel sourcemap.Range) string {
	return uri + "\x00" + strconv.Itoa(sel.Start.Line) + ":" + strconv.Itoa(sel.Start.Character)
}

// goDeclItem builds a CallHierarchyItem for a FuncDecl parsed from a plain
// Go file (a module .go file or a stdlib file). The source is the file's
// own text, so ranges come straight from its token file.
func goDeclItem(src string, tf *token.File, d *ast.FuncDecl, uri string) (map[string]any, bool) {
	start := tf.Offset(d.Name.Pos())
	name, ok := sourceIdentAt(src, start)
	if !ok {
		return nil, false
	}
	sel := sourcemap.Range{Start: sourcemap.At(src, start), End: sourcemap.At(src, start+len(name))}
	full := sourcemap.Range{Start: sourcemap.At(src, tf.Offset(d.Pos())), End: sourcemap.At(src, tf.Offset(d.End()))}
	kind := 12
	if d.Recv != nil {
		kind = 6
	}
	return map[string]any{
		"name": name, "kind": kind, "uri": uri,
		"range": full, "selectionRange": sel,
	}, true
}

// recvTypeNameOf is the receiver type name of a FuncDecl, unwrapping
// pointers and generic instantiations.
func recvTypeNameOf(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return ""
	}
	t := d.Recv.List[0].Type
	for {
		switch x := t.(type) {
		case *ast.StarExpr:
			t = x.X
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		default:
			if id, ok := t.(*ast.Ident); ok {
				return id.Name
			}
			return ""
		}
	}
}

// recvTypeNameOfObj is the receiver's named type of a method object, or ""
// for a plain function.
func recvTypeNameOfObj(fn *types.Func) string {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return ""
	}
	t := sig.Recv().Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}

// moduleGoDecl finds the FuncDecl of fn in a module .go file, matched by
// object identity through the file's type info (the same analysis, so
// pointers compare equal).
func (s *Server) moduleGoDecl(fn *types.Func) (map[string]any, bool) {
	var engine *compiler.Engine
	for _, out := range s.Outputs {
		if out != nil && out.File != nil && out.File.Engine != nil {
			engine = out.File.Engine
			break
		}
	}
	if engine == nil {
		return nil, false
	}
	for _, cf := range engine.CheckedFiles {
		if cf == nil || cf.Info == nil || cf.AST == nil {
			continue
		}
		for _, d := range cf.Declarations {
			if d.Name.Name != fn.Name() {
				continue
			}
			if cf.Info.ObjectOf(d.Name) != types.Object(fn) {
				continue
			}
			if item, ok := goDeclItem(cf.Source, cf.Token, d, URI(cf.Name)); ok {
				return item, true
			}
		}
	}
	return nil, false
}

// stdlibDeclItem finds fn's declaration in the standard library by
// package path, receiver and name, honouring build constraints for the
// current platform. Positions are never trusted across analyses: external
// packages are cached between check rounds, so an object position may
// belong to an older FileSet. The name scan needs no positions at all.
func stdlibDeclItem(fn *types.Func) (map[string]any, bool) {
	if fn.Pkg() == nil {
		return nil, false
	}
	dir := filepath.Join(runtime.GOROOT(), "src", filepath.FromSlash(fn.Pkg().Path()))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	recv := recvTypeNameOfObj(fn)
	names := []string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		if ok, err := build.Default.MatchFile(dir, e.Name()); err != nil || !ok {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(dir, name)
		src, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, path, src, 0)
		if err != nil || af == nil {
			continue
		}
		tf := fset.File(af.Pos())
		for _, decl := range af.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || d.Name.Name != fn.Name() || recvTypeNameOf(d) != recv {
				continue
			}
			if item, ok := goDeclItem(string(src), tf, d, URI(path)); ok {
				return item, true
			}
		}
	}
	return nil, false
}

// builtinItem builds a CallHierarchyItem for a builtin from
// $GOROOT/src/builtin/builtin.go.
func builtinItem(b *types.Builtin) (map[string]any, bool) {
	path := filepath.Join(runtime.GOROOT(), "src", "builtin", "builtin.go")
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, path, src, 0)
	if err != nil || af == nil {
		return nil, false
	}
	tf := fset.File(af.Pos())
	for _, decl := range af.Decls {
		d, ok := decl.(*ast.FuncDecl)
		if !ok || d.Name.Name != b.Name() {
			continue
		}
		if item, ok := goDeclItem(string(src), tf, d, URI(path)); ok {
			return item, true
		}
	}
	return nil, false
}

// hierarchyItemForObject builds a CallHierarchyItem for any function-like
// object: a .goo declaration first, then a module .go declaration, then a
// stdlib declaration, then a builtin. The item is registered in the
// refIndex so hierarchyTarget can resolve it back later. A third-party
// dependency has no source on hand and is not resolvable, so the
// request declines.
func (s *Server) hierarchyItemForObject(obj types.Object) (map[string]any, bool) {
	idx := s.refIndex()
	register := func(item map[string]any) (map[string]any, bool) {
		if item == nil {
			return nil, false
		}
		sel := decodeRange(item["selectionRange"])
		idx.hier[hierKey(text(item["uri"]), sel)] = obj
		return item, true
	}
	switch o := obj.(type) {
	case *types.Builtin:
		item, ok := builtinItem(o)
		if !ok {
			return nil, false
		}
		return register(item)
	case *types.Func:
		fn := o
		if decl, ok := idx.declOcc(fn); ok {
			f := s.completionFile(decl.uri)
			if f != nil {
				off := sourcemap.Offset(f.Source, decl.rng.Start)
				if item, ok := hierarchyItem(f, decl.uri, funcDeclAt(f, off)); ok {
					return register(item)
				}
				// The declaration exists but its FuncDecl cannot be
				// found (an interface method, a generated wrapper):
				// answer with the name range.
				kind := 12
				if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
					kind = 6
				}
				return register(map[string]any{
					"name": decl.name, "kind": kind, "uri": decl.uri,
					"range": decl.rng, "selectionRange": decl.rng,
				})
			}
		}
		if item, ok := s.moduleGoDecl(fn); ok {
			return register(item)
		}
		if item, ok := stdlibDeclItem(fn); ok {
			return register(item)
		}
		return nil, false
	}
	return nil, false
}

// calleeObject resolves a call's callee: a plain identifier, or the Sel of
// a selector call. Anything else (a call result, a function variable, a
// parenthesised call) has no single declaration to point at.
func (s *Server) calleeObject(f *compiler.File, c *ast.CallExpr) types.Object {
	if f == nil || f.Engine == nil {
		return nil
	}
	var pos token.Pos
	switch fun := c.Fun.(type) {
	case *ast.Ident:
		pos = fun.Pos()
	case *ast.SelectorExpr:
		pos = fun.Sel.Pos()
	default:
		return nil
	}
	obj := f.Engine.Objects[f.Name+":"+strconv.Itoa(f.Token.Offset(pos))]
	if obj == nil {
		return nil
	}
	if v, ok := obj.(*types.Var); ok {
		// A call through a variable holding a function or method value:
		// resolve the variable to what it was bound to.
		if _, ok := v.Type().(*types.Signature); ok {
			return s.resolveMethodValue(f, v)
		}
		return nil
	}
	return originFunc(obj)
}

// resolveMethodValue finds the function or method a local variable holds:
// `f := t.方法`, `var f = t.方法` or `f = t.方法` in the same function
// (or at package level). Chained bindings (`g := f`) are followed a few
// steps. A parameter or anything else has no static target to point at.
func (s *Server) resolveMethodValue(f *compiler.File, v *types.Var) *types.Func {
	if f == nil || f.Info == nil || v == nil {
		return nil
	}
	seen := map[types.Object]bool{}
	cur := types.Object(v)
	for depth := 0; depth < 4 && cur != nil && !seen[cur]; depth++ {
		seen[cur] = true
		next := s.methodValueBinding(f, cur)
		if next == nil {
			return nil
		}
		if fn, ok := next.(*types.Func); ok {
			return fn
		}
		cur = next
	}
	return nil
}

// methodValueBinding finds the binding of v in its enclosing function (or
// at package level) and returns the object the right-hand side denotes: a
// *types.Func for a method or function value, a *types.Var for a chained
// binding, or nil.
func (s *Server) methodValueBinding(f *compiler.File, v types.Object) types.Object {
	var scope ast.Node
	for _, d := range f.Declarations {
		if d.Body != nil && v.Pos() >= d.Pos() && v.Pos() < d.End() {
			scope = d
			break
		}
	}
	if scope == nil {
		scope = f.AST
	}
	var found types.Object
	bind := func(lhs, rhs []ast.Expr) {
		if found != nil {
			return
		}
		for i, e := range lhs {
			id, ok := e.(*ast.Ident)
			if !ok || f.Info.ObjectOf(id) != v {
				continue
			}
			if len(rhs) != len(lhs) {
				continue // multi-value call or bare var: not this binding
			}
			switch r := rhs[i].(type) {
			case *ast.SelectorExpr:
				if sel, ok := f.Info.Selections[r]; ok && sel != nil {
					found = sel.Obj()
				} else {
					found = f.Info.ObjectOf(r.Sel)
				}
			case *ast.Ident:
				found = f.Info.ObjectOf(r)
			}
			return
		}
	}
	ast.Inspect(scope, func(n ast.Node) bool {
		if found != nil {
			return false
		}
		switch n := n.(type) {
		case *ast.AssignStmt:
			bind(n.Lhs, n.Rhs)
		case *ast.ValueSpec:
			names := make([]ast.Expr, len(n.Names))
			for i, id := range n.Names {
				names[i] = id
			}
			bind(names, n.Values)
		}
		return true
	})
	if fn, ok := found.(*types.Func); ok {
		return originFunc(fn)
	}
	return found
}

// callFunRange is the source range of the callee reference in a call:
// the identifier for a plain call, the whole selector for a selector call.
func callFunRange(f *compiler.File, c *ast.CallExpr) (sourcemap.Range, bool) {
	switch fun := c.Fun.(type) {
	case *ast.Ident:
		rng, _, ok := sourceIdentRange(f, fun.Pos())
		return rng, ok
	case *ast.SelectorExpr:
		start := f.Token.Offset(fun.Pos())
		_, _, ok := sourceIdentRange(f, fun.Sel.Pos())
		if !ok {
			return sourcemap.Range{}, false
		}
		end := f.Token.Offset(fun.Sel.Pos())
		name, ok := sourceIdentAt(f.Source, end)
		if !ok {
			return sourcemap.Range{}, false
		}
		return sourcemap.Range{Start: sourcemap.At(f.Source, start), End: sourcemap.At(f.Source, end+len(name))}, true
	}
	return sourcemap.Range{}, false
}

// enclosingFuncDecl is the FuncDecl whose body contains pos, or nil for a
// call at package level (a var initializer has no call-hierarchy item).
func enclosingFuncDecl(f *compiler.File, pos token.Pos) *ast.FuncDecl {
	var best *ast.FuncDecl
	for _, d := range f.Declarations {
		if d.Body == nil || pos < d.Pos() || pos >= d.End() {
			continue
		}
		if best == nil || (d.Pos() >= best.Pos() && d.End() <= best.End()) {
			best = d
		}
	}
	return best
}

// hierarchyTarget resolves a client's CallHierarchyItem back to its
// function object. Items the native side built are found in the
// per-analysis registry; .goo items also resolve through the cursor, and
// builtin items through the universe lookup (the same object the type
// checker hands out). Anything else declines, and the request is
// answered with the empty result.
func (s *Server) hierarchyTarget(item map[string]any) (types.Object, bool) {
	uri := text(item["uri"])
	sel := decodeRange(item["selectionRange"])
	if obj, ok := s.refIndex().hier[hierKey(uri, sel)]; ok {
		return obj, true
	}
	if strings.HasSuffix(uri, "/builtin/builtin.go") {
		if b := types.Universe.Lookup(text(item["name"])); b != nil {
			return b, true
		}
	}
	if !strings.HasSuffix(uri, ".goo") {
		return nil, false
	}
	obj, _ := s.objectAtCursor(uri, sel.Start)
	if b, ok := obj.(*types.Builtin); ok {
		return b, true
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		return nil, false
	}
	if _, ok := s.refIndex().declOcc(fn); !ok {
		return nil, false
	}
	return fn, true
}

// hierarchyDecl resolves a client's CallHierarchyItem back to the .goo
// function declaration it names, for outgoingCalls: only .goo functions
// have a body to scan for callees.
func (s *Server) hierarchyDecl(item map[string]any) (*compiler.File, refOcc, bool) {
	uri := text(item["uri"])
	if !strings.HasSuffix(uri, ".goo") {
		return nil, refOcc{}, false
	}
	sel := decodeRange(item["selectionRange"])
	obj, f := s.objectAtCursor(uri, sel.Start)
	fn, ok := obj.(*types.Func)
	if !ok {
		return nil, refOcc{}, false
	}
	decl, ok := s.refIndex().declOcc(fn)
	if !ok {
		return nil, refOcc{}, false
	}
	return f, decl, true
}

func nativePrepareCallHierarchy(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	pos := decodePosition(params["position"])
	obj, f := s.objectAtCursor(uri, pos)
	if obj == nil {
		// The cursor is on the declaration itself, for example on the
		// `func` keyword rather than the function name: resolve the
		// enclosing function declaration's name instead.
		if f != nil && f.Info != nil {
			if d := enclosingFuncDecl(f, f.Token.Pos(sourcemap.Offset(f.Source, pos))); d != nil {
				obj = f.Info.Defs[d.Name]
			}
		}
		if obj == nil {
			return false, nil
		}
	}
	target := obj
	if v, ok := obj.(*types.Var); ok {
		// The cursor is on a variable holding a function or method
		// value: prepare on the function itself.
		if _, ok := v.Type().(*types.Signature); ok {
			if fn := s.resolveMethodValue(f, v); fn != nil {
				target = fn
			}
		}
	}
	item, ok := s.hierarchyItemForObject(target)
	if !ok {
		return false, nil
	}
	if fn, ok := target.(*types.Func); ok {
		if detail := s.originalNames(types.ObjectString(fn, func(p *types.Package) string { return p.Name() })); detail != "" {
			item["detail"] = detail
		}
	}
	if err := s.replyResult(m, []any{item}); err != nil {
		return false, err
	}
	return true, nil
}

func nativeIncomingCalls(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	target, ok := s.hierarchyTarget(obj(params["item"]))
	if !ok {
		return false, nil
	}
	type callerKey struct {
		uri string
		off int
	}
	fromRanges := map[callerKey][]any{}
	fromItems := map[callerKey]map[string]any{}
	for _, out := range sortedOutputs(s) {
		f := out.File
		if f == nil || f.Info == nil {
			continue
		}
		uri := URI(out.Name)
		for _, x := range f.Original {
			c, ok := x.(*ast.CallExpr)
			if !ok || s.calleeObject(f, c) != types.Object(target) {
				continue
			}
			encl := enclosingFuncDecl(f, c.Pos())
			if encl == nil {
				continue
			}
			rng, ok := callFunRange(f, c)
			if !ok {
				continue
			}
			key := callerKey{uri, f.Token.Offset(encl.Name.Pos())}
			fromRanges[key] = append(fromRanges[key], rng)
			if _, ok := fromItems[key]; !ok {
				item, ok := hierarchyItem(f, uri, encl)
				if !ok {
					continue
				}
				fromItems[key] = item
			}
		}
	}
	keys := make([]callerKey, 0, len(fromRanges))
	for k := range fromRanges {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].uri != keys[j].uri {
			return keys[i].uri < keys[j].uri
		}
		return keys[i].off < keys[j].off
	})
	calls := []any{}
	for _, k := range keys {
		if fromItems[k] == nil {
			continue
		}
		calls = append(calls, map[string]any{"from": fromItems[k], "fromRanges": fromRanges[k]})
	}
	if err := s.replyResult(m, calls); err != nil {
		return false, err
	}
	return true, nil
}

func nativeOutgoingCalls(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	f, decl, ok := s.hierarchyDecl(obj(params["item"]))
	if !ok {
		return false, nil
	}
	off := sourcemap.Offset(f.Source, decl.rng.Start)
	fnDecl := funcDeclAt(f, off)
	if fnDecl == nil || fnDecl.Body == nil {
		return false, nil
	}
	toRanges := map[types.Object][]any{}
	toItems := map[types.Object]map[string]any{}
	ast.Inspect(fnDecl.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		callee := s.calleeObject(f, c)
		if callee == nil {
			return true
		}
		item, ok := s.hierarchyItemForObject(callee)
		if !ok {
			// No native item (a third-party callee, a dynamic call):
			// skip this callee rather than the whole request.
			return true
		}
		rng, ok := callFunRange(f, c)
		if !ok {
			return true
		}
		toRanges[callee] = append(toRanges[callee], rng)
		if _, ok := toItems[callee]; !ok {
			toItems[callee] = item
		}
		return true
	})
	callees := make([]types.Object, 0, len(toRanges))
	for obj := range toRanges {
		callees = append(callees, obj)
	}
	sort.Slice(callees, func(i, j int) bool {
		return toItems[callees[i]]["name"].(string) < toItems[callees[j]]["name"].(string)
	})
	calls := []any{}
	for _, obj := range callees {
		if toItems[obj] == nil {
			continue
		}
		calls = append(calls, map[string]any{"to": toItems[obj], "fromRanges": toRanges[obj]})
	}
	if err := s.replyResult(m, calls); err != nil {
		return false, err
	}
	return true, nil
}
