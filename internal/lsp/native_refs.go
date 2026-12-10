// Native references, rename, workspace symbols and call hierarchy.
//
// All four are answered from a whole-module reference index built over the
// checked types.Info of every .goo file (Defs/Uses/Selections) plus the
// module's .go files. The .go scan exists only to detect references the
// native path must not touch: a rename that also lives in a .go file falls
// back to gopls, where the generated Goo_ name is renamed consistently.
// Positions in the index are .goo source positions: lowering renames
// identifiers in place, so a checked ident's position still points at the
// identifier as spelled in the source; the range is always re-derived from
// the source text, never from the (generated) identifier length.
//
// A handler returns false whenever it cannot answer, and the request falls
// back to gopls.
package lsp

import (
	"go/ast"
	"go/token"
	"go/types"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"reflect"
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
// objects that also occur in a module .go file; synthetic marks objects
// with at least one .goo occurrence that cannot be mapped back to a source
// identifier (a lowering-synthesised node).
type refIndex struct {
	byObj     map[types.Object][]refOcc
	goOcc     map[types.Object]bool
	synthetic map[types.Object]bool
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
		synthetic: map[types.Object]bool{},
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
	// (and only a rename) back to gopls.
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
// object, the same way the gopls rename path does (Engine.Objects is keyed
// by file name + source offset). The cursor may sit just past the end of
// the identifier.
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
			return o, f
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
	occs := idx.byObj[target]
	if len(occs) == 0 {
		return false, nil
	}
	includeDecl := false
	if ctx, ok := params["context"].(map[string]any); ok {
		if v, ok := ctx["includeDeclaration"].(bool); ok {
			includeDecl = v
		}
	}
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

func nativeRename(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	newName := text(params["newName"])
	if !validGoIdent(newName) {
		return false, nil
	}
	pos := decodePosition(params["position"])
	target, _ := s.objectAtCursor(uri, pos)
	if target == nil {
		return false, nil
	}
	switch target.(type) {
	case *types.PkgName:
		// Renaming a package is not a symbol rename.
		return false, nil
	}
	idx := s.refIndex()
	// Any occurrence in a .go file, or any occurrence on a lowering
	// synthesised node, must go through gopls: the .go side needs the
	// generated Goo_ name, and a synthesised node has no source
	// identifier to edit.
	if idx.goOcc[target] || idx.synthetic[target] {
		return false, nil
	}
	occs := idx.byObj[target]
	if len(occs) == 0 {
		return false, nil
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
		return false, nil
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
	return f.Engine.Objects[f.Name+":"+strconv.Itoa(f.Token.Offset(pos))]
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
// function object. Items from other backends (or for .go files) decline
// so the request falls back to gopls.
func (s *Server) hierarchyTarget(item map[string]any) (*types.Func, *compiler.File, refOcc, bool) {
	uri := text(item["uri"])
	if !strings.HasSuffix(uri, ".goo") {
		return nil, nil, refOcc{}, false
	}
	sel := decodeRange(item["selectionRange"])
	obj, f := s.objectAtCursor(uri, sel.Start)
	fn, ok := obj.(*types.Func)
	if !ok {
		return nil, nil, refOcc{}, false
	}
	decl, ok := s.refIndex().declOcc(fn)
	if !ok {
		return nil, nil, refOcc{}, false
	}
	return fn, f, decl, true
}

func nativePrepareCallHierarchy(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	pos := decodePosition(params["position"])
	obj, _ := s.objectAtCursor(uri, pos)
	fn, ok := obj.(*types.Func)
	if !ok {
		return false, nil
	}
	decl, ok := s.refIndex().declOcc(fn)
	if !ok {
		return false, nil
	}
	f := s.completionFile(decl.uri)
	if f == nil {
		return false, nil
	}
	off := sourcemap.Offset(f.Source, decl.rng.Start)
	item, ok := hierarchyItem(f, decl.uri, funcDeclAt(f, off))
	if !ok {
		// The declaration exists but its FuncDecl cannot be found (a
		// generated wrapper, for example): answer with the name range.
		kind := 12
		if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
			kind = 6
		}
		item = map[string]any{
			"name": decl.name, "kind": kind, "uri": decl.uri,
			"range": decl.rng, "selectionRange": decl.rng,
		}
	}
	if detail := s.originalNames(types.ObjectString(fn, func(p *types.Package) string { return p.Name() })); detail != "" {
		item["detail"] = detail
	}
	if err := s.replyResult(m, []any{item}); err != nil {
		return false, err
	}
	return true, nil
}

func nativeIncomingCalls(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	target, _, _, ok := s.hierarchyTarget(obj(params["item"]))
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
	_, _, decl, ok := s.hierarchyTarget(obj(params["item"]))
	if !ok {
		return false, nil
	}
	f := s.completionFile(decl.uri)
	if f == nil {
		return false, nil
	}
	off := sourcemap.Offset(f.Source, decl.rng.Start)
	fnDecl := funcDeclAt(f, off)
	if fnDecl == nil || fnDecl.Body == nil {
		return false, nil
	}
	idx := s.refIndex()
	toRanges := map[types.Object][]any{}
	toItems := map[types.Object]map[string]any{}
	ast.Inspect(fnDecl.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		callee, ok := s.calleeObject(f, c).(*types.Func)
		if !ok {
			return true
		}
		calleeDecl, ok := idx.declOcc(callee)
		if !ok {
			// Declared in a .go file or outside the module: the native
			// path only reports .goo callees.
			return true
		}
		rng, ok := callFunRange(f, c)
		if !ok {
			return true
		}
		toRanges[callee] = append(toRanges[callee], rng)
		if _, ok := toItems[callee]; !ok {
			cf := s.completionFile(calleeDecl.uri)
			if cf == nil {
				return true
			}
			coff := sourcemap.Offset(cf.Source, calleeDecl.rng.Start)
			item, ok := hierarchyItem(cf, calleeDecl.uri, funcDeclAt(cf, coff))
			if !ok {
				kind := 12
				if sig, ok := callee.Type().(*types.Signature); ok && sig.Recv() != nil {
					kind = 6
				}
				item = map[string]any{
					"name": calleeDecl.name, "kind": kind, "uri": calleeDecl.uri,
					"range": calleeDecl.rng, "selectionRange": calleeDecl.rng,
				}
			}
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
