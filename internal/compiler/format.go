package compiler

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"golang.org/x/tools/go/ast/astutil"
	syntax "goo/internal/syntax"
	"strings"
)

// Format delegates Go layout to the official printer. Goo constructs are rendered
// as reversible placeholders, then restored at their printed indentation level.
func Format(source string) (string, error) {
	// Only take the gofmt shortcut when the source parses as Go:
	// format.Source logs "format.Node internal error" to stderr on
	// unparseable input, which is noise for code still being typed.
	if _, err := parser.ParseFile(token.NewFileSet(), "", source, parser.SkipObjectResolution); err == nil {
		if out, err := format.Source([]byte(source)); err == nil {
			return string(out), nil
		}
	}
	fs := token.NewFileSet()
	a, ext, err := syntax.Parse(fs, "format.goo", []byte(source))
	if err != nil {
		return "", err
	}
	replacements := map[string]string{}
	// placeholderEnd records, for placeholders whose replacement text spans
	// several lines (catch / trailing block / lambda), the source line the
	// replacement ends on. The printer measures the gap to the next
	// statement from the placeholder's first line, so it overstates the gap
	// and inserts a blank line the source did not have; the end line lets
	// the repair below tell a spurious blank line from a real one.
	placeholderEnd := map[string]int{}
	serial := 0
	placeholder := func(pos token.Pos, value string) *ast.Ident {
		serial++
		name := fmt.Sprintf("__goo_format_%d__", serial)
		for strings.Contains(source, name) {
			name += "_"
		}
		replacements[name] = value
		id := ast.NewIdent(name)
		// The placeholder stands in for the node at pos: without a real
		// position the printer's line-break math misfires against the
		// surrounding positioned nodes (e.g. a stray blank line appears
		// after a `yield` placeholder).
		id.NamePos = pos
		return id
	}
	// Render with the FileSet the source was parsed with. A fresh empty
	// FileSet makes every position resolve to unknown, and go/printer then
	// misplaces free-floating comments: a doc comment above a `pub func`
	// (whose Doc is nil because the parser consumes `pub` before the
	// comment can attach) gets printed between `func` and the function
	// name, breaking the contiguous `func __goo_format_N__` key the
	// placeholder restoration below looks for, so the placeholder leaks
	// into the output and `pub` is lost. Real positions keep the comment
	// before `func` and the replacement intact.
	// Render with go/printer, not format.Node: the placeholder AST is
	// deliberately not valid Go (a named-parameter group becomes a bare
	// placeholder identifier in the parameter list), and format.Node
	// re-parses its own output to sort a grouped import block, which
	// fails on the placeholder ("missing parameter type") and returns
	// empty. The printer only walks the AST, so it prints placeholders
	// fine; import sorting is done on the AST below instead.
	printerConfig := printer.Config{Mode: printer.UseSpaces | printer.TabIndent, Tabwidth: 8}
	render := func(n any) string { var b bytes.Buffer; printerConfig.Fprint(&b, fs, n); return b.String() }
	// Walk nested extension bodies first, including metadata detached from Go AST.
	var transform func(ast.Node) ast.Node
	transform = func(root ast.Node) ast.Node {
		return astutil.Apply(root, nil, func(c *astutil.Cursor) bool {
			switch x := c.Node().(type) {
			case *ast.FuncDecl:
				if _, ok := ext.Public[x]; ok {
					id := placeholder(x.Name.Pos(), "pub func "+x.Name.Name) // Replace the printer's declaration prefix after formatting.
					prefix := "func "
					if x.Recv != nil {
						fields := []string{}
						for _, field := range x.Recv.List {
							names := []string{}
							for _, n := range field.Names {
								names = append(names, n.Name)
							}
							fields = append(fields, strings.TrimSpace(strings.Join(names, ", ")+" "+render(field.Type)))
						}
						prefix += "(" + strings.Join(fields, ", ") + ") "
						replacements[id.Name] = "pub " + prefix + x.Name.Name
					}
					replacements[prefix+id.Name] = replacements[id.Name]
					delete(replacements, id.Name)
					x.Name = id
				}
			case *ast.GenDecl:
				// Struct shorthand: `struct Name { ... }` lowers to
				// `type Name struct { ... }`, so the printer emits the
				// type form. Restore the shorthand spelling with one
				// replacement covering the whole
				// `type __goo_format_N__ struct` prefix: the `type`
				// keyword and the second `struct` collapse into the
				// single leading `struct` (or `pub struct`). The
				// parser only produces shorthand as a single
				// unparenthesised spec whose type is a struct, so a
				// grouped or multi-spec decl can never match.
				shorthand := false
				if len(x.Specs) == 1 && !x.Lparen.IsValid() {
					if spec, ok := x.Specs[0].(*ast.TypeSpec); ok {
						if _, isStruct := spec.Type.(*ast.StructType); isStruct {
							if _, ok := ext.StructShorthand[spec]; ok {
								shorthand = true
								_, pub := ext.PublicTypes[spec]
								name := spec.Name.Name
								id := placeholder(spec.Name.Pos(), "struct "+name)
								replacement := "struct " + name
								if pub {
									replacement = "pub struct " + name
								}
								replacements["type "+id.Name+" struct"] = replacement
								delete(replacements, id.Name)
								spec.Name = id
							}
						}
					}
				}
				if shorthand {
					break
				}
				keyword := x.Tok.String()
				var first *ast.Ident
				for _, spec := range x.Specs {
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						if _, pub := ext.PublicTypes[spec]; pub && first == nil {
							first = spec.Name
						}
					case *ast.ValueSpec:
						if _, pub := ext.PublicVars[spec]; pub && first == nil && len(spec.Names) > 0 {
							first = spec.Names[0]
						}
					}
					if first != nil {
						break
					}
				}
				if first == nil {
					break
				}
				id := placeholder(first.Pos(), "pub "+keyword+" "+first.Name)
				if x.Lparen.IsValid() {
					// The printer renders a group as "<keyword> (\n\t<name> ...".
					replacements[keyword+" (\n\t"+id.Name] = "pub " + keyword + " (\n\t" + first.Name
				} else {
					replacements[keyword+" "+id.Name] = "pub " + keyword + " " + first.Name
				}
				delete(replacements, id.Name)
				first.Name = id.Name
			case *ast.Field:
				// A field marked pub: the printer drops pub (it is not in
				// the AST), so restore it before the field's first name.
				if _, ok := ext.PublicFields[x]; ok && len(x.Names) > 0 {
					first := x.Names[0]
					id := placeholder(first.Pos(), "pub "+first.Name)
					first.Name = id.Name
				}
			case *ast.FuncType:
				if x.Params == nil {
					break
				}
				list := []*ast.Field{}
				named := []string{}
				var namedPos token.Pos
				for _, field := range x.Params.List {
					value, ok := ext.Named[field]
					if !ok {
						list = append(list, field)
						continue
					}
					namedPos = field.Pos()
					names := []string{}
					for _, n := range field.Names {
						names = append(names, n.Name)
					}
					text := strings.Join(names, ", ") + " " + render(field.Type)
					if value != nil {
						value = transform(value).(ast.Expr)
						text += " = " + render(value)
					}
					named = append(named, text)
				}
				if len(named) > 0 {
					id := placeholder(namedPos, "{"+strings.Join(named, ", ")+"}")
					list = append(list, &ast.Field{Type: id})
					x.Params.List = list
				}
			case *ast.FuncLit:
				for _, lambda := range ext.Lambdas {
					if lambda == x {
						id := placeholder(x.Pos(), strings.TrimPrefix(render(x), "func"))
						placeholderEnd[id.Name] = fs.Position(x.End()).Line
						c.Replace(id)
						break
					}
				}
			case *ast.ParenExpr:
				if _, ok := ext.Try[x]; ok {
					c.Replace(placeholder(x.Pos(), render(x.X)+"?"))
					break
				}
				if block, ok := ext.Catch[x]; ok {
					body := transform(block.Body)
					id := placeholder(x.Pos(), render(x.X)+" catch ("+block.Name.Name+") "+render(body))
					placeholderEnd[id.Name] = fs.Position(block.Body.End()).Line
					c.Replace(id)
				}
			case *ast.ReturnStmt:
				if ext.Yield[x] {
					items := []string{}
					for _, v := range x.Results {
						items = append(items, render(v))
					}
					id := placeholder(x.Pos(), "yield"+func() string {
						if len(items) > 0 {
							return " " + strings.Join(items, ", ")
						}
						return ""
					}())
					c.Replace(&ast.ExprStmt{X: id})
				}
			case *ast.CallExpr:
				if trailing := ext.Trailing[x]; trailing != nil {
					body := transform(trailing.Body)
					id := placeholder(x.Pos(), render(x)+" "+render(body))
					placeholderEnd[id.Name] = fs.Position(trailing.Body.End()).Line
					c.Replace(id)
				}
			case *ast.CompositeLit:
				if array, ok := ext.JSON[x]; ok {
					items := []string{}
					for _, v := range x.Elts {
						items = append(items, render(v))
					}
					open, close := "{", "}"
					if array {
						open, close = "[", "]"
					}
					c.Replace(placeholder(x.Pos(), open+strings.Join(items, ", ")+close))
				}
			}
			return true
		}).(ast.Node)
	}
	a = transform(a).(*ast.File)
	// Find the blank lines the printer is about to insert by mistake: a
	// statement (or top-level declaration) whose last token is a multi-line
	// placeholder is followed by a blank line whenever the next statement
	// sits more than one source line below the placeholder's first line —
	// even when it directly follows the line the replacement text ends on.
	// Only a gap of exactly one source line past the replacement's end
	// line proves the source had no blank line there.
	dropBlankAfter, dropBlankBeforeBrace := map[string]bool{}, map[string]bool{}
	checkEnds := func(items []ast.Node, close token.Pos) {
		for i, item := range items {
			var last *ast.Ident
			ast.Inspect(item, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if _, multi := placeholderEnd[id.Name]; multi && item.End() == id.End() {
						last = id
					}
				}
				return true
			})
			if last == nil {
				continue
			}
			endLine := placeholderEnd[last.Name]
			if i+1 < len(items) {
				if next := fs.Position(items[i+1].Pos()).Line; next-endLine == 1 {
					dropBlankAfter[last.Name] = true
				}
			} else if close.IsValid() {
				if closeLine := fs.Position(close).Line; closeLine-endLine == 1 {
					dropBlankBeforeBrace[last.Name] = true
				}
			}
		}
	}
	decls := make([]ast.Node, len(a.Decls))
	for i, d := range a.Decls {
		decls[i] = d
	}
	checkEnds(decls, token.NoPos)
	ast.Inspect(a, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BlockStmt:
			items := make([]ast.Node, len(x.List))
			for i, s := range x.List {
				items[i] = s
			}
			checkEnds(items, x.Rbrace)
		case *ast.CaseClause:
			items := make([]ast.Node, len(x.Body))
			for i, s := range x.Body {
				items[i] = s
			}
			checkEnds(items, token.NoPos)
		case *ast.CommClause:
			items := make([]ast.Node, len(x.Body))
			for i, s := range x.Body {
				items[i] = s
			}
			checkEnds(items, token.NoPos)
		}
		return true
	})
	// Sort grouped imports on the AST (what format.Node would do by
	// re-parsing, which the placeholders cannot survive).
	ast.SortImports(fs, a)
	output := render(a)
	if len(dropBlankAfter) > 0 || len(dropBlankBeforeBrace) > 0 {
		output = dropSpuriousBlankLines(output, dropBlankAfter, dropBlankBeforeBrace)
	}
	// Outer placeholders can contain inner placeholders. Replace until exhausted.
	for iteration := 0; iteration <= serial; iteration++ {
		changed := false
		for key, value := range replacements {
			for {
				index := strings.Index(output, key)
				if index < 0 {
					break
				}
				lineStart := strings.LastIndex(output[:index], "\n") + 1
				indent := ""
				for j := lineStart; j < index && output[j] == '\t'; j++ {
					indent += "\t"
				}
				restored := strings.ReplaceAll(value, "\n", "\n"+indent)
				output = output[:index] + restored + output[index+len(key):]
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	output = strings.TrimRight(output, "\n") + "\n"
	// Never emit a leaked placeholder: a remaining __goo_format_N__ means
	// a replacement key did not match the printed text (e.g. a comment was
	// printed inside it). Fail loudly instead of corrupting the source.
	if strings.Contains(output, "__goo_format_") {
		return "", fmt.Errorf("format Goo: placeholder leaked into output\n%s", output)
	}
	if _, _, err = syntax.Parse(token.NewFileSet(), "formatted.goo", []byte(output)); err != nil {
		return "", fmt.Errorf("format Goo: %w\n%s", err, output)
	}
	return output, nil
}

// dropSpuriousBlankLines removes the blank lines recorded by Format's
// placeholder-end analysis from text printed with placeholders still in
// place. dropAfter names placeholders whose statement line is followed by
// a spurious blank line; dropBeforeBrace names placeholders whose block's
// closing brace is preceded by one. Only blank lines are ever removed, and
// only directly next to the recorded placeholder.
func dropSpuriousBlankLines(output string, dropAfter, dropBeforeBrace map[string]bool) string {
	lines := strings.Split(output, "\n")
	drop := map[int]bool{}
	endsWithIdent := func(line, name string) bool {
		line = strings.TrimRight(line, " \t")
		if !strings.HasSuffix(line, name) {
			return false
		}
		if i := len(line) - len(name); i > 0 {
			if c := line[i-1]; c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
				return false
			}
		}
		return true
	}
	isBlank := func(line string) bool { return strings.TrimSpace(line) == "" }
	for i, line := range lines {
		for name := range dropAfter {
			if endsWithIdent(line, name) && i+1 < len(lines) && isBlank(lines[i+1]) {
				drop[i+1] = true
			}
		}
		for name := range dropBeforeBrace {
			if !strings.Contains(line, name) {
				continue
			}
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimLeft(lines[j], "\t ") == "}" {
					if isBlank(lines[j-1]) {
						drop[j-1] = true
					}
					break
				}
				if !isBlank(lines[j]) {
					break
				}
			}
		}
	}
	if len(drop) == 0 {
		return output
	}
	kept := lines[:0]
	for i, line := range lines {
		if !drop[i] {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}
