package lsp

// Type hierarchy: prepare on a named type, then supertypes (interfaces
// a concrete type implements, interfaces an interface embeds) and
// subtypes (types implementing an interface, types embedding a
// struct). Coverage matches implementation search: module types plus
// named types of imported packages.

import (
	"go/types"
	"sort"

	"goo/internal/compiler"
)

func init() {
	registerNative("textDocument/prepareTypeHierarchy", nativePrepareTypeHierarchy)
	registerNative("typeHierarchy/supertypes", nativeTypeSupertypes)
	registerNative("typeHierarchy/subtypes", nativeTypeSubtypes)
}

// typeHierarchyItem builds the LSP item for a named type. The data
// payload round-trips the checked package path and name so supertypes
// and subtypes can resolve the type again without a document position.
func (s *Server) typeHierarchyItem(f *compiler.File, nt *types.Named) (map[string]any, bool) {
	obj := nt.Obj()
	loc, ok := s.objectLocation(f, obj, "")
	if !ok {
		return nil, false
	}
	kind := 5 // Class
	switch nt.Underlying().(type) {
	case *types.Interface:
		kind = 11 // Interface
	case *types.Struct:
		kind = 23 // Struct
	}
	pkgPath := ""
	if obj.Pkg() != nil {
		pkgPath = obj.Pkg().Path()
	}
	return map[string]any{
		"name":           sourceName(f, obj, obj.Name()),
		"kind":           kind,
		"uri":            loc["targetUri"],
		"range":          loc["targetRange"],
		"selectionRange": loc["targetSelectionRange"],
		"data":           map[string]any{"pkg": pkgPath, "name": obj.Name()},
	}, true
}

func nativePrepareTypeHierarchy(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	pos := decodePosition(params["position"])
	target, f := s.objectAtCursor(uri, pos)
	if target == nil || f == nil {
		return false, nil
	}
	tn, ok := target.(*types.TypeName)
	if !ok {
		return false, nil
	}
	nt, ok := tn.Type().(*types.Named)
	if !ok {
		return false, nil
	}
	item, ok := s.typeHierarchyItem(f, nt)
	if !ok {
		return false, nil
	}
	return true, s.replyResult(m, []any{item})
}

// resolveHierarchyType finds the named type an item's data payload
// names, searching module and imported named types. It also returns a
// file for location/name resolution.
func (s *Server) resolveHierarchyType(item map[string]any) (*types.Named, *compiler.File, []*types.Named) {
	outs := sortedOutputs(s)
	if len(outs) == 0 {
		return nil, nil, nil
	}
	f := outs[0].File
	data := obj(item["data"])
	pkgPath, name := text(data["pkg"]), text(data["name"])
	namedTypes := s.moduleNamedTypes()
	seen := map[*types.Named]bool{}
	for _, nt := range namedTypes {
		seen[nt] = true
	}
	namedTypes = append(namedTypes, s.importedNamedTypes(f, seen)...)
	for _, nt := range namedTypes {
		o := nt.Obj()
		p := ""
		if o.Pkg() != nil {
			p = o.Pkg().Path()
		}
		if p == pkgPath && o.Name() == name {
			return nt, f, namedTypes
		}
	}
	// The universe error interface lives in no package scope.
	if pkgPath == "" && name == "error" {
		if tn, ok := types.Universe.Lookup("error").(*types.TypeName); ok {
			if nt, ok := tn.Type().(*types.Named); ok {
				return nt, f, namedTypes
			}
		}
	}
	return nil, f, namedTypes
}

func hierarchyItems(s *Server, f *compiler.File, types_ []*types.Named) []any {
	items := []any{}
	seen := map[*types.Named]bool{}
	for _, nt := range types_ {
		if nt == nil || seen[nt] {
			continue
		}
		seen[nt] = true
		if item, ok := s.typeHierarchyItem(f, nt); ok {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return text(obj(items[i])["name"]) < text(obj(items[j])["name"])
	})
	return items
}

func implementsIface(nt *types.Named, iface *types.Interface) bool {
	return types.Implements(nt, iface) || types.Implements(types.NewPointer(nt), iface) || implementsBySourceName(nt, iface)
}

func nativeTypeSupertypes(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	nt, f, namedTypes := s.resolveHierarchyType(obj(params["item"]))
	if nt == nil {
		return false, nil
	}
	var supers []*types.Named
	if iface, isIface := nt.Underlying().(*types.Interface); isIface {
		// An interface's supertypes are the interfaces it embeds.
		for i := 0; i < iface.NumEmbeddeds(); i++ {
			if embedded := unwrapNamed(iface.EmbeddedType(i)); embedded != nil {
				supers = append(supers, embedded)
			}
		}
	} else {
		// A concrete type's supertypes are the interfaces it implements.
		// Empty interfaces (any, json.Token) are implemented by every
		// type and are noise here, so they are left out.
		for _, cand := range namedTypes {
			if cand == nt {
				continue
			}
			if iface, isIface := cand.Underlying().(*types.Interface); isIface && iface.NumMethods() > 0 && implementsIface(nt, iface) {
				supers = append(supers, cand)
			}
		}
		if errIface, ok := types.Universe.Lookup("error").Type().Underlying().(*types.Interface); ok && implementsIface(nt, errIface) {
			if tn, ok := types.Universe.Lookup("error").(*types.TypeName); ok {
				if errNamed, ok := tn.Type().(*types.Named); ok {
					supers = append(supers, errNamed)
				}
			}
		}
	}
	return true, s.replyResult(m, hierarchyItems(s, f, supers))
}

func nativeTypeSubtypes(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	nt, f, namedTypes := s.resolveHierarchyType(obj(params["item"]))
	if nt == nil {
		return false, nil
	}
	var subs []*types.Named
	if iface, isIface := nt.Underlying().(*types.Interface); isIface {
		for _, cand := range namedTypes {
			if cand == nt {
				continue
			}
			if implementsIface(cand, iface) {
				subs = append(subs, cand)
			}
		}
	} else {
		// A concrete type's subtypes are the types embedding it.
		for _, cand := range namedTypes {
			if cand == nt {
				continue
			}
			if embedsType(cand, nt) {
				subs = append(subs, cand)
			}
		}
	}
	return true, s.replyResult(m, hierarchyItems(s, f, subs))
}

// embedsType reports whether cand's underlying struct or interface
// embeds nt (by value or pointer).
func embedsType(cand, nt *types.Named) bool {
	switch u := cand.Underlying().(type) {
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if u.Field(i).Embedded() && unwrapNamed(u.Field(i).Type()) == nt {
				return true
			}
		}
	case *types.Interface:
		for i := 0; i < u.NumEmbeddeds(); i++ {
			if unwrapNamed(u.EmbeddedType(i)) == nt {
				return true
			}
		}
	}
	return false
}
