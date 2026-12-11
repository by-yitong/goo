package lsp

// JSON-to-struct conversion for the code action on a JSON selection:
// the same conversion the extension does on paste, server-side so a
// selection anywhere (inside a function too) can become a struct.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"goo/internal/sourcemap"
)

type jsonPair struct {
	key string
	val *jsonValue
}

type jsonValue struct {
	kind string // object, array, string, number, bool, null
	num  json.Number
	raw  string // scalar source text (string literal, bool, null)
	arr  []*jsonValue
	obj  []jsonPair
}

func parseJSONValue(text string) (*jsonValue, error) {
	dec := json.NewDecoder(strings.NewReader(stripTrailingCommas(text)))
	dec.UseNumber()
	v, err := readJSONValue(dec)
	if err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data")
	}
	return v, nil
}

// stripTrailingCommas removes commas before } or ] outside strings:
// expanded goo Json literals carry Go-style trailing commas, which
// JSON itself forbids.
func stripTrailingCommas(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '"' {
			j := skipString(text, i)
			b.WriteString(text[i : j+1])
			i = j
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(text) && (text[j] == ' ' || text[j] == '\t' || text[j] == '\n' || text[j] == '\r') {
				j++
			}
			if j < len(text) && (text[j] == '}' || text[j] == ']') {
				continue
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

func readJSONValue(dec *json.Decoder) (*jsonValue, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			v := &jsonValue{kind: "object"}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				val, err := readJSONValue(dec)
				if err != nil {
					return nil, err
				}
				v.obj = append(v.obj, jsonPair{kt.(string), val})
			}
			_, err := dec.Token()
			return v, err
		case '[':
			v := &jsonValue{kind: "array"}
			for dec.More() {
				val, err := readJSONValue(dec)
				if err != nil {
					return nil, err
				}
				v.arr = append(v.arr, val)
			}
			_, err := dec.Token()
			return v, err
		}
	case string:
		raw, _ := json.Marshal(t)
		return &jsonValue{kind: "string", raw: string(raw)}, nil
	case json.Number:
		return &jsonValue{kind: "number", num: t}, nil
	case bool:
		return &jsonValue{kind: "bool", raw: fmt.Sprint(t)}, nil
	case nil:
		return &jsonValue{kind: "null", raw: "null"}, nil
	}
	return nil, fmt.Errorf("unexpected token")
}

var jsonInitialisms = map[string]string{
	"id": "ID", "url": "URL", "api": "API", "json": "JSON", "xml": "XML",
	"html": "HTML", "http": "HTTP", "https": "HTTPS", "sql": "SQL",
	"ip": "IP", "ui": "UI", "uid": "UID", "uuid": "UUID", "cpu": "CPU",
	"gpu": "GPU", "os": "OS",
}

func jsonFieldName(key string) string {
	var b strings.Builder
	for _, part := range strings.FieldsFunc(key, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	}) {
		if init, ok := jsonInitialisms[strings.ToLower(part)]; ok {
			b.WriteString(init)
		} else {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	name := b.String()
	if name == "" || (name[0] >= '0' && name[0] <= '9') {
		name = "Field" + name
	}
	return name
}

func jsonGoType(v *jsonValue, indent string) string {
	switch v.kind {
	case "string":
		return "string"
	case "bool":
		return "bool"
	case "number":
		if _, err := v.num.Int64(); err == nil {
			return "int"
		}
		return "float64"
	case "array":
		if len(v.arr) == 0 {
			return "[]any"
		}
		merged := mergeJSONObjectElements(v.arr)
		if merged != nil {
			return "[]" + jsonGoType(merged, indent)
		}
		elem := jsonGoType(v.arr[0], indent)
		for _, item := range v.arr[1:] {
			t := jsonGoType(item, indent)
			if t != elem {
				if (elem == "int" && t == "float64") || (elem == "float64" && t == "int") {
					elem = "float64"
				} else {
					elem = "any"
				}
			}
		}
		return "[]" + elem
	case "object":
		if len(v.obj) == 0 {
			return "map[string]any"
		}
		var b bytes.Buffer
		b.WriteString("struct {\n")
		used := map[string]bool{}
		for _, p := range v.obj {
			// Distinct keys can map to one field name (user-id and
			// user_id both become UserID); suffix repeats so the
			// generated struct still compiles.
			name := jsonFieldName(p.key)
			for i := 2; used[name]; i++ {
				name = fmt.Sprintf("%s%d", jsonFieldName(p.key), i)
			}
			used[name] = true
			fmt.Fprintf(&b, "%s\t%s %s `json:%q`\n", indent, name, jsonGoType(p.val, indent+"\t"), p.key)
		}
		b.WriteString(indent + "}")
		return b.String()
	default:
		return "any"
	}
}

// mergeJSONObjectElements unions the keys of object elements so later
// keys are not lost; nil when elements are not all objects.
func mergeJSONObjectElements(arr []*jsonValue) *jsonValue {
	merged := &jsonValue{kind: "object"}
	seen := map[string]int{}
	for _, item := range arr {
		if item.kind != "object" {
			return nil
		}
		for _, p := range item.obj {
			if i, ok := seen[p.key]; ok {
				merged.obj[i].val = p.val
			} else {
				seen[p.key] = len(merged.obj)
				merged.obj = append(merged.obj, p)
			}
		}
	}
	return merged
}

// jsonStructDecl renders a JSON object/array as a struct declaration.
func jsonStructDecl(v *jsonValue) string {
	if v.kind == "array" {
		return "type Root " + jsonGoType(v, "")
	}
	if len(v.obj) == 0 {
		// jsonGoType renders an empty object as map[string]any, which
		// is right for a field but not after "struct Root".
		return "struct Root {}"
	}
	return "struct Root " + strings.TrimPrefix(jsonGoType(v, ""), "struct ")
}

// jsonStructAction offers converting a JSON selection to a struct.
func jsonStructAction(source, uri string, rng sourcemap.Range) any {
	start := sourcemap.Offset(source, rng.Start)
	end := sourcemap.Offset(source, rng.End)
	if start < 0 || end > len(source) || end <= start {
		return nil
	}
	text := strings.TrimSpace(source[start:end])
	if len(text) < 2 || (text[0] != '{' && text[0] != '[') {
		return nil
	}
	v, err := parseJSONValue(text)
	if err != nil || (v.kind != "object" && v.kind != "array") {
		return nil
	}
	edit := map[string]any{"range": rng, "newText": jsonStructDecl(v)}
	return map[string]any{
		"title": "JSON 转为结构体",
		"kind":  "quickfix",
		"edit":  map[string]any{"changes": map[string]any{uri: []any{edit}}},
	}
}

// renderJSON writes the value back as JSON text, compact or pretty
// with tab indent under the given line prefix. Key order and scalar
// spellings are preserved.
func renderJSON(v *jsonValue, prefix string, pretty bool) string {
	var b strings.Builder
	writeJSON(&b, v, prefix, pretty)
	return b.String()
}

func writeJSON(b *strings.Builder, v *jsonValue, indent string, pretty bool) {
	switch v.kind {
	case "object":
		if len(v.obj) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{")
		for i, p := range v.obj {
			if i > 0 && !pretty {
				b.WriteString(",")
			}
			if pretty {
				b.WriteString("\n" + indent + "\t")
			} else if i > 0 {
				b.WriteString(" ")
			}
			key, _ := json.Marshal(p.key)
			b.Write(key)
			b.WriteString(": ")
			writeJSON(b, p.val, indent+"\t", pretty)
			if pretty {
				b.WriteString(",")
			}
		}
		if pretty {
			b.WriteString("\n" + indent)
		}
		b.WriteString("}")
	case "array":
		if len(v.arr) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[")
		for i, item := range v.arr {
			if i > 0 && !pretty {
				b.WriteString(",")
			}
			if pretty {
				b.WriteString("\n" + indent + "\t")
			} else if i > 0 {
				b.WriteString(" ")
			}
			writeJSON(b, item, indent+"\t", pretty)
			if pretty {
				b.WriteString(",")
			}
		}
		if pretty {
			b.WriteString("\n" + indent)
		}
		b.WriteString("]")
	case "number":
		b.WriteString(v.num.String())
	default:
		b.WriteString(v.raw)
	}
}

// jsonLiteralSpan finds the innermost brace/bracket span around the
// offset whose text parses as a JSON object or array.
func jsonLiteralSpan(source string, offset int) (int, int, *jsonValue) {
	// Candidate starts: every { or [ at or before the offset, nearest
	// first; the first whose balanced span covers the offset and
	// parses as JSON wins.
	type cand struct{ start, end int }
	var cands []cand
	for i := 0; i < len(source); i++ {
		c := source[i]
		if c == '"' || c == '`' || c == '\'' {
			i = skipString(source, i)
			continue
		}
		if c == '{' || c == '[' {
			if end := balancedEnd(source, i); end > 0 {
				cands = append(cands, cand{i, end})
			}
		}
	}
	best := cand{-1, -1}
	var bestVal *jsonValue
	for _, c := range cands {
		if offset < c.start || offset > c.end {
			continue
		}
		if best.start >= 0 && c.end-c.start >= best.end-best.start {
			continue
		}
		v, err := parseJSONValue(source[c.start:c.end])
		if err != nil || (v.kind != "object" && v.kind != "array") {
			continue
		}
		best, bestVal = c, v
	}
	return best.start, best.end, bestVal
}

func skipString(source string, i int) int {
	quote := source[i]
	for i++; i < len(source); i++ {
		if source[i] == '\\' && quote != '`' {
			i++
			continue
		}
		if source[i] == quote {
			return i
		}
		if source[i] == '\n' && quote != '`' {
			return i
		}
	}
	return len(source) - 1
}

func balancedEnd(source string, start int) int {
	depth := 0
	for i := start; i < len(source); i++ {
		c := source[i]
		if c == '"' || c == '`' || c == '\'' {
			i = skipString(source, i)
			continue
		}
		switch c {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// jsonExpandCollapseActions offers expanding a one-line JSON literal
// at the cursor/selection to multi-line, or collapsing a multi-line
// one back to a single line.
func jsonExpandCollapseActions(source, uri string, rng sourcemap.Range) []any {
	offset := sourcemap.Offset(source, rng.Start)
	start, end, v := jsonLiteralSpan(source, offset)
	if v == nil {
		return nil
	}
	span := sourcemap.Range{Start: sourcemap.At(source, start), End: sourcemap.At(source, end)}
	lineStart := strings.LastIndexByte(source[:start], '\n') + 1
	prefix := source[lineStart:start]
	indent := prefix[:len(prefix)-len(strings.TrimLeft(prefix, " \t"))]
	multi := strings.Contains(source[start:end], "\n")
	action := func(title, text string) any {
		edit := map[string]any{"range": span, "newText": text}
		return map[string]any{
			"title": title,
			"kind":  "refactor.rewrite",
			"edit":  map[string]any{"changes": map[string]any{uri: []any{edit}}},
		}
	}
	if multi {
		return []any{action("收缩 JSON 为一行", renderJSON(v, indent, false))}
	}
	return []any{action("展开 JSON", renderJSON(v, indent, true))}
}
