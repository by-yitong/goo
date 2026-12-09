package compiler

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"golang.org/x/tools/go/ast/astutil"
	syntax "goo/internal/syntax"
	"strings"
)

// Format delegates Go layout to the official printer. Goo constructs are rendered
// as reversible placeholders, then restored at their printed indentation level.
func Format(source string) (string, error) {
	if out, err := format.Source([]byte(source)); err == nil {
		return string(out), nil
	}
	fs := token.NewFileSet()
	a, ext, err := syntax.Parse(fs, "format.goo", []byte(source))
	if err != nil {
		return "", err
	}
	replacements := map[string]string{}
	serial := 0
	placeholder := func(value string) *ast.Ident {
		serial++
		name := fmt.Sprintf("__goo_format_%d__", serial)
		for strings.Contains(source, name) {
			name += "_"
		}
		replacements[name] = value
		return ast.NewIdent(name)
	}
	render := func(n any) string { var b bytes.Buffer; format.Node(&b, token.NewFileSet(), n); return b.String() }
	// Walk nested extension bodies first, including metadata detached from Go AST.
	var transform func(ast.Node) ast.Node
	transform = func(root ast.Node) ast.Node {
		return astutil.Apply(root, nil, func(c *astutil.Cursor) bool {
			switch x := c.Node().(type) {
			case *ast.FuncDecl:
				if _, ok := ext.Public[x]; ok {
					id := placeholder("pub func " + x.Name.Name) // Replace the printer's declaration prefix after formatting.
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
					x.Name = ast.NewIdent(id.Name)
				}
			case *ast.GenDecl:
				if x.Tok != token.TYPE {
					break
				}
				var first *ast.TypeSpec
				for _, spec := range x.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						if _, pub := ext.PublicTypes[ts]; pub {
							first = ts
							break
						}
					}
				}
				if first == nil {
					break
				}
				id := placeholder("pub type " + first.Name.Name)
				if x.Lparen.IsValid() {
					// The printer renders a group as "type (\n\t<name> ...".
					replacements["type (\n\t"+id.Name] = "pub type (\n\t" + first.Name.Name
				} else {
					replacements["type "+id.Name] = "pub type " + first.Name.Name
				}
				delete(replacements, id.Name)
				first.Name = ast.NewIdent(id.Name)
			case *ast.FuncType:
				if x.Params == nil {
					break
				}
				list := []*ast.Field{}
				named := []string{}
				for _, field := range x.Params.List {
					value, ok := ext.Named[field]
					if !ok {
						list = append(list, field)
						continue
					}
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
					id := placeholder("{" + strings.Join(named, ", ") + "}")
					list = append(list, &ast.Field{Type: id})
					x.Params.List = list
				}
			case *ast.FuncLit:
				for _, lambda := range ext.Lambdas {
					if lambda == x {
						c.Replace(placeholder(strings.TrimPrefix(render(x), "func")))
						break
					}
				}
			case *ast.ParenExpr:
				if _, ok := ext.Try[x]; ok {
					c.Replace(placeholder(render(x.X) + "?"))
					break
				}
				if block, ok := ext.Catch[x]; ok {
					body := transform(block.Body)
					c.Replace(placeholder(render(x.X) + " catch (" + block.Name.Name + ") " + render(body)))
				}
			case *ast.ReturnStmt:
				if ext.Yield[x] {
					items := []string{}
					for _, v := range x.Results {
						items = append(items, render(v))
					}
					id := placeholder("yield" + func() string {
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
					c.Replace(placeholder(render(x) + " " + render(body)))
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
					c.Replace(placeholder(open + strings.Join(items, ", ") + close))
				}
			}
			return true
		}).(ast.Node)
	}
	a = transform(a).(*ast.File)
	output := render(a)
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
	if _, _, err = syntax.Parse(token.NewFileSet(), "formatted.goo", []byte(output)); err != nil {
		return "", fmt.Errorf("format Goo: %w\n%s", err, output)
	}
	return output, nil
}
