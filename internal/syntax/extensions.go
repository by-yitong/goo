package parser

import (
	"go/ast"
	"go/token"
)

// Extensions records Goo constructs while retaining standard go/ast nodes.
const question token.Token = 1000

type Catch struct {
	Pos  token.Pos
	Name *ast.Ident
	Body *ast.BlockStmt
}
type Extensions struct {
	Catch        map[*ast.ParenExpr]Catch
	Yield        map[*ast.ReturnStmt]bool
	Public       map[*ast.FuncDecl]token.Pos
	PublicTypes  map[*ast.TypeSpec]token.Pos
	PublicVars   map[*ast.ValueSpec]token.Pos
	PublicFields map[*ast.Field]token.Pos
	// StructShorthand records TypeSpecs written as `struct Name { ... }`
	// instead of `type Name struct { ... }`, keyed by the struct keyword
	// position, so the formatter can keep the shorthand form.
	StructShorthand map[*ast.TypeSpec]token.Pos
	Try             map[*ast.ParenExpr]token.Pos
	Named    map[*ast.Field]ast.Expr
	Groups   []Group
	Lambdas  []*ast.FuncLit
	Trailing map[*ast.CallExpr]*ast.FuncLit
	JSON     map[*ast.CompositeLit]bool // true: array
}
type Group struct{ Open, Close token.Pos }

func newExtensions() *Extensions {
	return &Extensions{Catch: map[*ast.ParenExpr]Catch{}, Yield: map[*ast.ReturnStmt]bool{}, Public: map[*ast.FuncDecl]token.Pos{}, PublicTypes: map[*ast.TypeSpec]token.Pos{}, PublicVars: map[*ast.ValueSpec]token.Pos{}, PublicFields: map[*ast.Field]token.Pos{}, StructShorthand: map[*ast.TypeSpec]token.Pos{}, Try: map[*ast.ParenExpr]token.Pos{}, Named: map[*ast.Field]ast.Expr{}, Trailing: map[*ast.CallExpr]*ast.FuncLit{}, JSON: map[*ast.CompositeLit]bool{}}
}
func Parse(fset *token.FileSet, name string, src []byte) (file *ast.File, ext *Extensions, err error) {
	p := &parser{ext: newExtensions()}
	tf := fset.AddFile(name, -1, len(src))
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(bailout); !ok {
				panic(v)
			}
		}
		p.errors.Sort()
		err = p.errors.Err()
		ext = p.ext
		if file != nil {
			file.FileStart = tf.Pos(0)
			file.FileEnd = tf.End()
		}
	}()
	p.init(tf, src, ParseComments|AllErrors|SkipObjectResolution)
	file = p.parseFile()
	return
}
func (p *parser) parseNamedGroup() []*ast.Field {
	open := p.expect(token.LBRACE)
	var list []*ast.Field
	for p.tok != token.RBRACE && p.tok != token.EOF {
		name := p.parseIdent()
		typ := p.parseType()
		field := &ast.Field{Names: []*ast.Ident{name}, Type: typ}
		var value ast.Expr
		if p.tok == token.ASSIGN {
			p.next()
			value = p.parseRhs()
		}
		p.ext.Named[field] = value
		list = append(list, field)
		if !p.atComma("named parameter group", token.RBRACE) {
			break
		}
		p.next()
	}
	close := p.expect(token.RBRACE)
	p.ext.Groups = append(p.ext.Groups, Group{open, close})
	if p.tok == token.COMMA {
		p.next()
	}
	if p.tok != token.RPAREN {
		p.error(p.pos, "named parameter group must be last")
	}
	return list
}
func (p *parser) look() (token.Pos, token.Token, string) {
	s := p.scanner
	for {
		pos, t, l := s.Scan()
		if t != token.COMMENT {
			return pos, t, l
		}
	}
}
func (p *parser) isLambda() (yes bool) {
	if p.exprLev < 0 {
		return false
	}
	q := *p
	q.errors = nil
	q.trace = false
	q.ext = newExtensions()
	defer func() {
		if recover() != nil {
			yes = false
		}
	}()
	q.parseParameters(false)
	q.parseParameters(true)
	return len(q.errors) == 0 && q.tok == token.LBRACE
}
func (p *parser) parseLambda() ast.Expr {
	pos := p.pos
	params := p.parseParameters(false)
	results := p.parseParameters(true)
	p.exprLev++
	body := p.parseBody()
	p.exprLev--
	fn := &ast.FuncLit{Type: &ast.FuncType{Func: pos, Params: params, Results: results}, Body: body}
	p.ext.Lambdas = append(p.ext.Lambdas, fn)
	return fn
}
func (p *parser) isJSONArray() bool {
	// The first closing bracket is followed by an element type for a Go array.
	s := p.scanner
	depth := 1
	for depth > 0 {
		_, t, _ := s.Scan()
		switch t {
		case token.LBRACK:
			depth++
		case token.RBRACK:
			depth--
		case token.EOF:
			return true
		}
	}
	for {
		_, t, _ := s.Scan()
		if t == token.COMMENT {
			continue
		}
		switch t {
		case token.IDENT, token.MUL, token.LBRACK, token.MAP, token.CHAN, token.ARROW, token.FUNC, token.STRUCT, token.INTERFACE, token.LPAREN:
			return false
		}
		return true
	}
}
func (p *parser) parseJSONObject() ast.Expr {
	p.jsonDepth++
	lit := p.parseLiteralValue(nil).(*ast.CompositeLit)
	p.jsonDepth--
	p.ext.JSON[lit] = false
	return lit
}
func (p *parser) parseJSONArray() ast.Expr {
	open := p.expect(token.LBRACK)
	p.exprLev++
	var values []ast.Expr
	for p.tok != token.RBRACK && p.tok != token.EOF {
		values = append(values, p.parseRhs())
		if !p.atComma("JSON array", token.RBRACK) {
			break
		}
		p.next()
	}
	p.exprLev--
	close := p.expectClosing(token.RBRACK, "JSON array")
	lit := &ast.CompositeLit{Lbrace: open, Rbrace: close, Elts: values}
	p.ext.JSON[lit] = true
	return lit
}

func falseIfControl(level int) bool { return level >= 0 }

// ResolveBindings uses upstream Go lexical resolution before Goo symbol lowering.
func ResolveBindings(file *ast.File, handle *token.File) { resolveFile(file, handle, nil) }
