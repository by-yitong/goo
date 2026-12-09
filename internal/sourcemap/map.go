// Package sourcemap maps generated Go bytes to the original Goo document.
package sourcemap

import (
	"sort"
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
type Piece struct {
	Text   string
	Origin int
	Exact  bool
}
type Map struct {
	Original, Generated string
	ToOriginal          []int
	ToGenerated         []int
	Exact               []bool
}

func Build(original string, pieces []Piece) *Map {
	m := &Map{Original: original, ToGenerated: make([]int, len(original)+1)}
	for i := range m.ToGenerated {
		m.ToGenerated[i] = -1
	}
	for _, p := range pieces {
		start := len(m.Generated)
		m.Generated += p.Text
		for i := range len(p.Text) {
			o := p.Origin
			if p.Exact {
				o += i
			}
			o = max(0, min(o, len(original)))
			m.ToOriginal = append(m.ToOriginal, o)
			m.Exact = append(m.Exact, p.Exact)
			if p.Exact && m.ToGenerated[o] < 0 {
				m.ToGenerated[o] = start + i
			}
		}
	}
	m.ToOriginal = append(m.ToOriginal, len(original))
	m.Exact = append(m.Exact, true)
	m.ToGenerated[len(original)] = len(m.Generated)
	// Missing original positions (syntax sugar) map to the closest following token.
	next := len(m.Generated)
	for i := len(m.ToGenerated) - 1; i >= 0; i-- {
		if m.ToGenerated[i] < 0 {
			m.ToGenerated[i] = next
		} else {
			next = m.ToGenerated[i]
		}
	}
	return m
}
func (m *Map) OriginalOffset(g int) int  { return m.ToOriginal[max(0, min(g, len(m.ToOriginal)-1))] }
func (m *Map) GeneratedOffset(o int) int { return m.ToGenerated[max(0, min(o, len(m.ToGenerated)-1))] }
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
func (m *Map) OriginalPosition(p Position) Position {
	return At(m.Original, m.OriginalOffset(Offset(m.Generated, p)))
}
func (m *Map) GeneratedPosition(p Position) Position {
	return At(m.Generated, m.GeneratedOffset(Offset(m.Original, p)))
}
func (m *Map) OriginalRange(r Range) Range {
	return Range{m.OriginalPosition(r.Start), m.OriginalPosition(r.End)}
}
func (m *Map) GeneratedRange(r Range) Range {
	return Range{m.GeneratedPosition(r.Start), m.GeneratedPosition(r.End)}
}

// Editable rejects edits crossing generated boilerplate or reordered source spans.
func (m *Map) Editable(r Range) bool {
	a, b := Offset(m.Generated, r.Start), Offset(m.Generated, r.End)
	if a == b {
		return a < len(m.Exact) && m.Exact[a]
	}
	for i := a; i < b; i++ {
		if i >= len(m.Exact) || !m.Exact[i] || m.ToOriginal[i] != m.ToOriginal[a]+i-a {
			return false
		}
	}
	return true
}
func SortedOffsets(values []int) { sort.Ints(values) }
