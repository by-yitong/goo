package lsp

// On-type formatting for one edit: turning a single return type into
// multiple returns. Typing the comma after `func f() string` wraps
// the return type in parentheses, `func f() (string, )`, so the user
// just types the next return type. Everything else declines.

import (
	"go/scanner"
	"go/token"
	"strings"

	"goo/internal/sourcemap"
)

func init() {
	registerNative("textDocument/onTypeFormatting", nativeOnTypeFormatting)
}

func nativeOnTypeFormatting(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	if text(params["ch"]) != "," {
		return false, nil
	}
	uri := text(obj(params["textDocument"])["uri"])
	source := s.source(uri)
	if source == "" {
		return false, nil
	}
	position := decodePosition(params["position"])
	offset := sourcemap.Offset(source, position)
	edits := wrapReturnTypeEdits(source, offset)
	if edits == nil {
		return false, nil
	}
	return true, s.replyResult(m, edits)
}

type scanTok struct {
	tok token.Token
	lit string
	off int
}

// wrapReturnTypeEdits returns the two insertions that parenthesize a
// function signature's single return type when offset sits just after
// a comma typed at the end of that return type, or nil when the comma
// is anywhere else (call arguments, parameters, literals, ...).
func wrapReturnTypeEdits(source string, offset int) []any {
	if offset <= 0 || offset > len(source) || source[offset-1] != ',' {
		return nil
	}
	toks := scanTokens(source[:offset])
	if len(toks) == 0 || toks[len(toks)-1].tok != token.COMMA {
		return nil
	}
	// Find the last func keyword whose signature this comma could end.
	for i := len(toks) - 1; i >= 0; i-- {
		if toks[i].tok != token.FUNC {
			continue
		}
		if edits := wrapFromFunc(source, offset, toks, i); edits != nil {
			return edits
		}
		return nil
	}
	return nil
}

func scanTokens(src string) []scanTok {
	fs := token.NewFileSet()
	file := fs.AddFile("", -1, len(src))
	var scan scanner.Scanner
	scan.Init(file, []byte(src), func(token.Position, string) {}, 0)
	toks := []scanTok{}
	for {
		pos, tok, lit := scan.Scan()
		if tok == token.EOF {
			return toks
		}
		if tok == token.SEMICOLON && lit == "\n" {
			// Scanner-inserted semicolon: keep it as a boundary
			// marker, it stops a signature match crossing lines
			// it should not cross.
			toks = append(toks, scanTok{tok, lit, file.Offset(pos)})
			continue
		}
		toks = append(toks, scanTok{tok, lit, file.Offset(pos)})
	}
}

// matchGroup returns the index just past the group opened at toks[i]
// (one of ( [ {), or -1 when it never closes within toks.
func matchGroup(toks []scanTok, i int) int {
	depth := 0
	for j := i; j < len(toks); j++ {
		switch toks[j].tok {
		case token.LPAREN, token.LBRACK, token.LBRACE:
			depth++
		case token.RPAREN, token.RBRACK, token.RBRACE:
			depth--
			if depth == 0 {
				return j + 1
			}
		}
	}
	return -1
}

func wrapFromFunc(source string, offset int, toks []scanTok, i int) []any {
	j := i + 1
	if j >= len(toks) {
		return nil
	}
	if toks[j].tok == token.LPAREN {
		// Receiver (method) or parameters (anonymous func): a name
		// after the group means it was a receiver.
		end := matchGroup(toks, j)
		if end < 0 {
			return nil
		}
		if end < len(toks) && toks[end].tok == token.IDENT {
			j = end + 1 // receiver + method name
		} else {
			j = end // anonymous func parameters
			return wrapReturn(source, offset, toks, j)
		}
	} else if toks[j].tok == token.IDENT {
		j++ // function name
	} else {
		return nil
	}
	if j < len(toks) && toks[j].tok == token.LBRACK {
		end := matchGroup(toks, j) // type parameters
		if end < 0 {
			return nil
		}
		j = end
	}
	if j >= len(toks) || toks[j].tok != token.LPAREN {
		return nil
	}
	end := matchGroup(toks, j) // parameters
	if end < 0 {
		return nil
	}
	return wrapReturn(source, offset, toks, end)
}

// wrapReturn checks the tokens between the parameter list (index j)
// and the final comma: they must be exactly one unparenthesized
// return type.
func wrapReturn(source string, offset int, toks []scanTok, j int) []any {
	ret := toks[j : len(toks)-1] // exclude the typed comma
	if len(ret) == 0 || ret[0].tok == token.LPAREN {
		return nil
	}
	depth := 0
	for k, t := range ret {
		switch t.tok {
		case token.LPAREN, token.LBRACK, token.LBRACE:
			if t.tok == token.LBRACE && depth == 0 &&
				!(k > 0 && (ret[k-1].tok == token.INTERFACE || ret[k-1].tok == token.STRUCT)) {
				return nil // function body already started
			}
			depth++
		case token.RPAREN, token.RBRACK, token.RBRACE:
			depth--
			if depth < 0 {
				return nil
			}
		case token.COMMA, token.SEMICOLON, token.ASSIGN, token.DEFINE:
			if depth == 0 {
				return nil
			}
		}
	}
	if depth != 0 {
		return nil
	}
	open := ret[0].off
	close := closeParenOffset(source, offset)
	insert := func(at int, text string) map[string]any {
		p := sourcemap.At(source, at)
		return map[string]any{"range": sourcemap.Range{Start: p, End: p}, "newText": text}
	}
	return []any{insert(open, "("), insert(close, ")")}
}

// closeParenOffset decides where the closing parenthesis goes: after
// a following return type already typed on the same line
// (`string, error {`), otherwise just before the body brace or line
// end, leaving the caret inside the parentheses to type the next type.
func closeParenOffset(source string, offset int) int {
	rest := source[offset:]
	lineEnd := strings.IndexByte(rest, '\n')
	if lineEnd < 0 {
		lineEnd = len(rest)
	}
	segment := rest[:lineEnd]
	if brace := strings.IndexByte(segment, '{'); brace >= 0 {
		segment = segment[:brace]
	}
	trimmed := strings.TrimRight(segment, " \t\r")
	if strings.TrimSpace(trimmed) == "" {
		// Nothing typed after the comma yet: close right after it,
		// leaving the caret inside to type ` error` before the `)`.
		return offset
	}
	if strings.ContainsAny(trimmed, "=;") {
		return offset
	}
	return offset + len(trimmed)
}
