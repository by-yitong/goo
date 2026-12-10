package lsp

import (
	"fmt"
	"go/scanner"
	"goo/internal/compiler"
	"goo/internal/sourcemap"
	"sort"
	"strconv"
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
		// Engine.Public is the original-to-generated map for both public
		// functions and public types; it covers type names, which have no
		// entry in Engine.Functions. PublicFields maps generated field
		// names of public struct types back to their source names.
		for _, pub := range out.File.Engine.Public {
			for original, generated := range pub {
				if generated != original {
					names[generated] = original
				}
			}
		}
		for _, fields := range out.File.Engine.PublicFields {
			for generated, original := range fields {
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
	if s.DiagSource == nil {
		s.DiagSource = map[string]string{}
		s.DiagFormat = map[string][]any{}
	}
	for uri := range s.Open {
		diagnostics := s.diagnosticsFor(uri, result.Errors)
		s.Client.Write(Message{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": map[string]any{"uri": uri, "diagnostics": diagnostics}})
	}
}

// diagnosticsFor returns the diagnostics for one open document: format
// diagnostics (cached per document version) + lowering diagnostics, and
// (native mode only) the type errors from the direct check parsed out of
// Result.Errors. Entries are deduplicated by start position + message,
// so an error reported both as a lowering diagnostic and as a type error
// shows up once. In gopls mode the type errors stay off: gopls's
// mapped-back diagnostics would duplicate them.
func (s *Server) diagnosticsFor(uri string, errs []error) []any {
	source := s.Documents[Path(uri)]
	formatDiags, ok := s.DiagFormat[uri]
	if !ok || s.DiagSource[uri] != source {
		formatDiags = nil
		if _, err := compiler.Format(source); err != nil {
			if list, ok := err.(scanner.ErrorList); ok {
				for _, e := range list {
					formatDiags = append(formatDiags, map[string]any{"range": diagnosticRange(source, e.Pos.Offset), "severity": 1, "source": "goo", "message": e.Msg})
				}
			} else {
				formatDiags = append(formatDiags, map[string]any{"range": sourcemap.Range{}, "severity": 1, "source": "goo", "message": err.Error()})
			}
		}
		s.DiagSource[uri] = source
		s.DiagFormat[uri] = formatDiags
	}
	diagnostics := append([]any{}, formatDiags...)
	// gopls supplies type diagnostics; Goo supplies parser and lowering diagnostics.
	if out := s.output(uri); out != nil {
		for _, e := range out.File.Errors {
			msg := e.Error()
			rng := sourcemap.Range{}
			if pe, ok := e.(*compiler.PosError); ok {
				msg = pe.Msg
				rng = diagnosticRange(source, pe.Fset.Position(pe.Pos).Offset)
			}
			diagnostics = append(diagnostics, map[string]any{"range": rng, "severity": 1, "source": "goo", "message": msg})
		}
	}
	if s.Native && strings.HasSuffix(uri, ".goo") {
		for _, e := range errs {
			// Lowering diagnostics are already published via File.Errors
			// above; only type errors live here as plain strings.
			if _, ok := e.(*compiler.PosError); ok {
				continue
			}
			file, line, col, msg, ok := parseResultError(e.Error(), s.errorFiles())
			if !ok || !samePath(file, Path(uri)) {
				continue
			}
			rng := diagnosticRange(source, sourcemap.Offset(source, sourcemap.Position{Line: line - 1, Character: col - 1}))
			diagnostics = append(diagnostics, map[string]any{"range": rng, "severity": 1, "source": "goo", "message": s.originalNames(msg)})
		}
	}
	seen := map[string]bool{}
	unique := []any{}
	for _, d := range diagnostics {
		dm := obj(d)
		rng := decodeRange(dm["range"])
		key := fmt.Sprintf("%d:%d:%s", rng.Start.Line, rng.Start.Character, text(dm["message"]))
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, d)
	}
	return unique
}

// errorFiles lists the source files a Result.Errors position can point
// at: open documents plus every analyzed source file, longest first so a
// path that is a prefix of another cannot win the match.
func (s *Server) errorFiles() []string {
	seen := map[string]bool{}
	var files []string
	for name := range s.Documents {
		if seen[name] {
			continue
		}
		seen[name] = true
		files = append(files, name)
	}
	for _, out := range s.Outputs {
		if out == nil || seen[out.Name] {
			continue
		}
		seen[out.Name] = true
		files = append(files, out.Name)
	}
	sort.Slice(files, func(i, j int) bool { return len(files[i]) > len(files[j]) })
	return files
}

// parseResultError parses a "file:line:col: message" error string (the
// shape go/types errors take in Result.Errors) against the known source
// files. It reports the file, 1-based line/column and message. The
// column may be absent ("file:line: message"); messages containing
// colons are not misparsed because only the segment before the first
// colon after the line number is tried as a column.
func parseResultError(msg string, files []string) (file string, line, col int, rest string, ok bool) {
	for _, f := range files {
		if !strings.HasPrefix(msg, f+":") {
			continue
		}
		rest := msg[len(f)+1:]
		colon := strings.Index(rest, ":")
		if colon < 0 {
			continue
		}
		l, err := strconv.Atoi(strings.TrimSpace(rest[:colon]))
		if err != nil || l < 1 {
			continue
		}
		rest = strings.TrimSpace(rest[colon+1:])
		col = 1
		if i := strings.Index(rest, ":"); i >= 0 {
			if c, err := strconv.Atoi(strings.TrimSpace(rest[:i])); err == nil && c >= 1 {
				col = c
				rest = strings.TrimSpace(rest[i+1:])
			}
		}
		return f, l, col, rest, true
	}
	return "", 0, 0, "", false
}

// diagnosticRange covers the identifier or literal at the offset so the
// squiggle lands on the token instead of collapsing to a point (or to the
// top of the file when no range was given at all).
func diagnosticRange(source string, offset int) sourcemap.Range {
	if offset < 0 {
		offset = 0
	}
	if offset > len(source) {
		offset = len(source)
	}
	start := offset
	for start > 0 {
		r, n := utf8.DecodeLastRuneInString(source[:start])
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		start -= n
	}
	end := offset
	for end < len(source) {
		r, n := utf8.DecodeRuneInString(source[end:])
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		end += n
	}
	if end == start {
		if end < len(source) {
			end++
		} else if start > 0 {
			start--
		}
	}
	return sourcemap.Range{Start: sourcemap.At(source, start), End: sourcemap.At(source, end)}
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
			// Resolve entries are only needed for completion items the
			// client is showing right now; bound the map so a long session
			// does not accumulate stale entries forever.
			if len(s.ResolveURIs) > 1024 {
				s.ResolveURIs = map[string]string{}
			}
			s.ResolveURIs[idKey(data)] = uri
		}
		for key, child := range v {
			if key != "data" {
				s.recordResolveURIs(child, uri)
			}
		}
	}
}
