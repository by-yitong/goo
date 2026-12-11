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
	arr  []*jsonValue
	obj  []jsonPair
}

func parseJSONValue(text string) (*jsonValue, error) {
	dec := json.NewDecoder(strings.NewReader(text))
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
		return &jsonValue{kind: "string"}, nil
	case json.Number:
		return &jsonValue{kind: "number", num: t}, nil
	case bool:
		return &jsonValue{kind: "bool"}, nil
	case nil:
		return &jsonValue{kind: "null"}, nil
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
		for _, p := range v.obj {
			fmt.Fprintf(&b, "%s\t%s %s `json:%q`\n", indent, jsonFieldName(p.key), jsonGoType(p.val, indent+"\t"), p.key)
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
