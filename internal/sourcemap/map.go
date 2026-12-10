// Package sourcemap holds the LSP position helpers shared by the
// compiler and the language server: line/character positions in a
// source document, and conversion between positions and byte offsets
// (LSP character offsets are UTF-16 code units).
package sourcemap

import (
	"unicode/utf16"
	"unicode/utf8"
)

type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

func Offset(text string, p Position) int {
	off := 0
	for line := 0; line < p.Line && off < len(text); off++ {
		if text[off] == '\n' {
			line++
		}
	}
	units := 0
	for off < len(text) && text[off] != '\n' && units < p.Character {
		r, n := utf8.DecodeRuneInString(text[off:])
		u := 1
		if r > 0xffff {
			u = 2
		}
		if units+u > p.Character {
			break
		}
		units += u
		off += n
	}
	return off
}
func At(text string, offset int) Position {
	offset = max(0, min(offset, len(text)))
	p := Position{}
	start := 0
	for i := 0; i < offset; i++ {
		if text[i] == '\n' {
			p.Line++
			start = i + 1
		}
	}
	p.Character = len(utf16.Encode([]rune(text[start:offset])))
	return p
}
