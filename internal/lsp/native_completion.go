// Native completion: answers textDocument/completion and
// completionItem/resolve straight from the goo analysis, with no gopls
// round trip. The item list is the same local list the gopls path merges
// in (s.sourceCompletions: checked scopes, package members, named
// arguments, pinyin, keywords, universe, local packages, import paths);
// resolve enriches an item from Engine.Functions and the AST instead of
// asking gopls to resolve its own data.
package lsp

import (
	"go/types"
	"sort"
	"strings"

	"goo/internal/compiler"
)

func init() {
	registerNative("textDocument/completion", nativeCompletion)
	registerNative("completionItem/resolve", nativeCompletionResolve)
}

func nativeCompletion(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	ctx := s.sourceCompletions(uri, decodePosition(params["position"]))
	if ctx == nil {
		return false, nil
	}
	// The source list can repeat a label (checked members plus the
	// package-member fallback); keep the first, like mergeCompletion.
	seen := map[string]bool{}
	items := []any{}
	for _, v := range ctx.Items {
		label := text(obj(v)["label"])
		if seen[label] {
			continue
		}
		seen[label] = true
		item := obj(v)
		data := map[string]any{"uri": uri, "label": label}
		item["data"] = data
		// handle() resolves the resolve request's URI from this table.
		s.ResolveURIs[idKey(data)] = uri
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool {
		return text(obj(items[i])["sortText"]) < text(obj(items[j])["sortText"])
	})
	err := s.replyResult(m, map[string]any{"isIncomplete": false, "items": items})
	return true, err
}

func nativeCompletionResolve(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	item := params
	data := obj(params["data"])
	uri, label := text(data["uri"]), text(data["label"])
	// Items the client did not get from us (or without data) come back
	// unchanged; resolve must never fail a completion the user already
	// sees. Named arguments, keywords and import paths already carry
	// their full detail.
	if uri == "" || label == "" || text(item["detail"]) == "命名参数" || text(item["detail"]) == "Go keyword" || integer(item["kind"]) == 9 {
		return true, s.replyResult(m, item)
	}
	if f := s.completionFile(uri); f != nil {
		if fn := resolveFunction(f, label); fn != nil {
			item["detail"] = sourceSignature(fn)
			if doc := functionDoc(fn); doc != "" {
				item["documentation"] = map[string]any{"kind": "plaintext", "value": doc}
			}
		} else if o := lookupSourceObject(f, label); o != nil {
			detail := types.ObjectString(o, func(p *types.Package) string { return p.Name() })
			item["detail"] = strings.ReplaceAll(detail, o.Name(), label)
		}
	}
	return true, s.replyResult(m, item)
}

// resolveFunction finds the goo function behind a completion label.
// Same-file declarations win over same-package ones, which win over any
// other package (a cross-package member completion can share a label with
// a local function).
func resolveFunction(f *compiler.File, label string) *compiler.Function {
	for _, sameFile := range []bool{true, false} {
		for _, fn := range f.Engine.Functions {
			if fn.Decl.Name.Name != label {
				continue
			}
			if (fn.File == f) == sameFile {
				return fn
			}
		}
		if sameFile {
			for _, fn := range f.Engine.Functions {
				if fn.Decl.Name.Name == label && fn.File.PackagePath == f.PackagePath {
					return fn
				}
			}
		}
	}
	for _, fn := range f.Engine.Functions {
		if fn.Decl.Name.Name == label {
			return fn
		}
	}
	return nil
}

// functionDoc returns the doc comment of a function. A plain func
// carries it on Decl.Doc; a pub func does not, because the parser
// consumes `pub` before parsing the declaration, so the comment ends up
// as a free-floating group in File.Comments. Recover it: the group that
// ends on the line directly above the declaration (counting from `pub`)
// and starts after the previous declaration ends.
func functionDoc(fn *compiler.Function) string {
	if fn.Decl.Doc != nil {
		return strings.TrimSpace(fn.Decl.Doc.Text())
	}
	f := fn.File
	if f == nil || f.AST == nil || f.Fset == nil {
		return ""
	}
	start := fn.Decl.Pos()
	if pub, ok := f.Ext.Public[fn.Decl]; ok {
		start = pub
	}
	startLine := f.Fset.Position(start).Line
	prevEnd := 0
	for _, decl := range f.AST.Decls {
		if decl == fn.Decl {
			break
		}
		prevEnd = f.Fset.Position(decl.End()).Line
	}
	for _, cg := range f.AST.Comments {
		if f.Fset.Position(cg.End()).Line == startLine-1 && f.Fset.Position(cg.Pos()).Line > prevEnd {
			return strings.TrimSpace(cg.Text())
		}
	}
	return ""
}

// lookupSourceObject finds a package-level type, variable, constant or
// struct field behind a completion label, translating the source name
// back to the generated name the type checker knows.
func lookupSourceObject(f *compiler.File, label string) types.Object {
	if f.Package == nil {
		return nil
	}
	generated := label
	if g, ok := f.Engine.Public[f.PackagePath][label]; ok {
		generated = g
	}
	if o := f.Package.Scope().Lookup(generated); o != nil {
		return o
	}
	// Struct fields live on their type, not in the package scope.
	for _, name := range f.Package.Scope().Names() {
		tn, ok := f.Package.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		named, ok := types.Unalias(tn.Type()).(*types.Named)
		if !ok {
			continue
		}
		st, ok := named.Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := 0; i < st.NumFields(); i++ {
			field := st.Field(i)
			original := field.Name()
			if o, ok := f.Engine.PublicFields[f.PackagePath][field.Name()]; ok {
				original = o
			}
			if original == label || field.Name() == label {
				return field
			}
		}
	}
	return nil
}
