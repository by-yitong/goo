package compiler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"goo/internal/sourcemap"
	"strings"
)

type anchor struct {
	text string
	pos  token.Pos
}

func leaves(a *ast.File) []anchor {
	var out []anchor
	ast.Inspect(a, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			out = append(out, anchor{x.Name, x.Pos()})
		case *ast.BasicLit:
			out = append(out, anchor{x.Value, x.Pos()})
		}
		return true
	})
	return out
}
func (f *File) astMap(generated string) *sourcemap.Map {
	fs := token.NewFileSet()
	a, err := parser.ParseFile(fs, "generated.go", generated, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return Align(f.Source, generated)
	}
	original := map[int]lexeme{}
	for _, t := range lex(f.Source) {
		original[t.off] = t
	}
	old, fresh := leaves(f.AST), leaves(a)
	tf := fs.File(a.Pos())
	anchors := map[int]anchor{}
	j := 0
	for _, n := range fresh {
		for j < len(old) && old[j].text != n.text {
			j++
		}
		if j >= len(old) {
			break
		}
		o := old[j]
		j++
		if o.pos < f.Token.Pos(0) || o.pos > f.Token.End() {
			continue
		}
		offset := f.Token.Offset(o.pos)
		t, ok := original[offset]
		if !ok {
			continue
		}
		if t.text != o.text && "Goo_"+t.text != o.text {
			continue
		}
		anchors[tf.Offset(n.pos)] = anchor{t.text, token.Pos(offset)}
	}
	var pieces []sourcemap.Piece
	cursor := 0
	lastOrigin := 0
	for _, t := range lex(generated) {
		if t.off > cursor {
			pieces = append(pieces, sourcemap.Piece{Text: generated[cursor:t.off], Origin: lastOrigin})
		}
		if a, ok := anchors[t.off]; ok {
			o := int(a.pos)
			if t.text == a.text {
				pieces = append(pieces, sourcemap.Piece{Text: t.text, Origin: o, Exact: true})
			} else if strings.HasPrefix(t.text, "Goo_") {
				pieces = append(pieces, sourcemap.Piece{Text: "Goo_", Origin: o}, sourcemap.Piece{Text: a.text, Origin: o, Exact: true})
			}
			lastOrigin = o + len(a.text)
		} else {
			pieces = append(pieces, sourcemap.Piece{Text: generated[t.off:t.end], Origin: lastOrigin})
		}
		cursor = t.end
	}
	if cursor < len(generated) {
		pieces = append(pieces, sourcemap.Piece{Text: generated[cursor:], Origin: lastOrigin})
	}
	return sourcemap.Build(f.Source, pieces)
}
