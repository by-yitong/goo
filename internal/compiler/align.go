package compiler

import (
	"go/scanner"
	"go/token"
	"goo/internal/sourcemap"
	"strings"
)

type lexeme struct {
	off, end int
	text     string
}

func lex(src string) []lexeme {
	fs := token.NewFileSet()
	f := fs.AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(f, []byte(src), func(token.Position, string) {}, scanner.ScanComments)
	var out []lexeme
	for {
		p, t, l := s.Scan()
		if t == token.EOF {
			break
		}
		if t == token.SEMICOLON && l == "\n" {
			continue
		}
		if l == "" {
			l = t.String()
		}
		o := f.Offset(p)
		out = append(out, lexeme{o, min(o+len(l), len(src)), l})
	}
	return out
}
func Align(original, generated string) *sourcemap.Map {
	a, b := lex(original), lex(generated)
	by := map[string][]int{}
	for i, t := range a {
		by[t.text] = append(by[t.text], i)
	}
	pieces := []sourcemap.Piece{}
	cursor, previous := 0, -1
	for _, t := range b {
		if cursor < t.off {
			pieces = append(pieces, sourcemap.Piece{Text: generated[cursor:t.off], Origin: 0})
		}
		best := -1
		for _, i := range by[t.text] {
			if i > previous {
				best = i
				break
			}
		}
		if best < 0 && len(by[t.text]) > 0 {
			best = by[t.text][0]
		}
		if best >= 0 {
			pieces = append(pieces, sourcemap.Piece{Text: generated[t.off:t.end], Origin: a[best].off, Exact: true})
			previous = best
		} else if strings.HasPrefix(t.text, "Goo_") {
			name := strings.TrimPrefix(t.text, "Goo_")
			for _, i := range by[name] {
				if i > previous {
					best = i
					break
				}
			}
			if best < 0 && len(by[name]) > 0 {
				best = by[name][0]
			}
			if best >= 0 {
				pieces = append(pieces, sourcemap.Piece{Text: "Goo_", Origin: a[best].off}, sourcemap.Piece{Text: name, Origin: a[best].off, Exact: true})
				previous = best
			} else {
				pieces = append(pieces, sourcemap.Piece{Text: t.text})
			}
		} else {
			pieces = append(pieces, sourcemap.Piece{Text: generated[t.off:t.end]})
		}
		cursor = t.end
	}
	if cursor < len(generated) {
		pieces = append(pieces, sourcemap.Piece{Text: generated[cursor:]})
	}
	return sourcemap.Build(original, pieces)
}
