package lsp

import (
	"go/scanner"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

func (s *Server) originalNames(value string) string {
	names := map[string]string{}
	for generated, original := range s.RenameNames {
		names[generated] = original
	}
	for _, out := range s.Outputs {
		for _, fn := range out.File.Engine.Functions {
			if _, ok := fn.File.Ext.Public[fn.Decl]; ok {
				original := fn.Decl.Name.Name
				generated := compiler.ExportName(original)
				if generated != original {
					names[generated] = original
				}
			}
		}
	}
	var b strings.Builder
	for i := 0; i < len(value); {
		r, n := utf8.DecodeRuneInString(value[i:])
		if unicode.IsLetter(r) || r == '_' {
			j := i + n
			for j < len(value) {
				r, n = utf8.DecodeRuneInString(value[j:])
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
					break
				}
				j += n
			}
			word := value[i:j]
			if original, ok := names[word]; ok {
				word = original
			}
			b.WriteString(word)
			i = j
		} else {
			b.WriteString(value[i : i+n])
			i += n
		}
	}
	return b.String()
}
func (s *Server) publishSyntaxDiagnostics(result *compiler.Result) {
	for uri := range s.Open {
		source := s.Documents[Path(uri)]
		_, err := compiler.Format(source)
		diagnostics := []any{}
		if err != nil {
			if list, ok := err.(scanner.ErrorList); ok {
				for _, e := range list {
					at := sourcemap.At(source, e.Pos.Offset)
					diagnostics = append(diagnostics, map[string]any{"range": sourcemap.Range{Start: at, End: at}, "severity": 1, "source": "goo", "message": e.Msg})
				}
			} else {
				diagnostics = append(diagnostics, map[string]any{"range": sourcemap.Range{}, "severity": 1, "source": "goo", "message": err.Error()})
			}
		}
		// gopls supplies type diagnostics; Goo supplies parser and lowering diagnostics.
		if out := s.output(uri); out != nil {
			for _, e := range out.File.Errors {
				diagnostics = append(diagnostics, map[string]any{"range": sourcemap.Range{}, "severity": 1, "source": "goo", "message": e.Error()})
			}
		}
		s.Client.Write(Message{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": map[string]any{"uri": uri, "diagnostics": diagnostics}})
	}
}
func (s *Server) mapSemanticTokens(result map[string]any, out *compiler.Output) {
	if out == nil {
		return
	}
	data, _ := result["data"].([]any)
	type semantic struct{ line, char, length, kind, mods int }
	tokens := []semantic{}
	line, col := 0, 0
	for i := 0; i+4 < len(data); i += 5 {
		dl, dc := integer(data[i]), integer(data[i+1])
		line += dl
		if dl == 0 {
			col += dc
		} else {
			col = dc
		}
		start := sourcemap.Offset(out.Generated, sourcemap.Position{Line: line, Character: col})
		end := sourcemap.Offset(out.Generated, sourcemap.Position{Line: line, Character: col + integer(data[i+2])})
		for start < end && (start >= len(out.Map.Exact) || !out.Map.Exact[start]) {
			start++
		}
		if start == end {
			continue
		}
		for end > start && !out.Map.Exact[end-1] {
			end--
		}
		r := sourcemap.Range{Start: sourcemap.At(out.Generated, start), End: sourcemap.At(out.Generated, end)}
		if !out.Map.Editable(r) {
			continue
		}
		mapped := out.Map.OriginalRange(r)
		if mapped.Start.Line != mapped.End.Line || mapped.End.Character <= mapped.Start.Character {
			continue
		}
		tokens = append(tokens, semantic{mapped.Start.Line, mapped.Start.Character, mapped.End.Character - mapped.Start.Character, integer(data[i+3]), integer(data[i+4])})
	}
	sort.Slice(tokens, func(i, j int) bool {
		if tokens[i].line != tokens[j].line {
			return tokens[i].line < tokens[j].line
		}
		return tokens[i].char < tokens[j].char
	})
	mapped := []int{}
	line, col = 0, 0
	for _, t := range tokens {
		dl := t.line - line
		dc := t.char
		if dl == 0 {
			dc -= col
		}
		if dc < 0 {
			continue
		}
		mapped = append(mapped, dl, dc, t.length, t.kind, t.mods)
		line, col = t.line, t.char
	}
	result["data"] = mapped
	delete(result, "resultId")
}

func editablePublicRange(out *compiler.Output, r sourcemap.Range) bool {
	if out.Map.Editable(r) || sameSourceRange(out, r) {
		return true
	}
	a, b := sourcemap.Offset(out.Generated, r.Start), sourcemap.Offset(out.Generated, r.End)
	if a+4 <= b && strings.HasPrefix(out.Generated[a:b], "Goo_") {
		r.Start = sourcemap.At(out.Generated, a+4)
		return out.Map.Editable(r)
	}
	return false
}

func (s *Server) recordResolveURIs(value any, uri string) {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			s.recordResolveURIs(child, uri)
		}
	case map[string]any:
		if data, ok := v["data"]; ok && uri != "" {
			s.ResolveURIs[idKey(data)] = uri
		}
		for key, child := range v {
			if key != "data" {
				s.recordResolveURIs(child, uri)
			}
		}
	}
}
