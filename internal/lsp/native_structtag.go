package lsp

// Struct tag completion: inside a field's backtick tag, offer the
// usual keys with the field name converted (Nick -> json:"nick"),
// and inside a tag value offer the name variants. Accepting replaces
// only the part already typed.

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"goo/internal/sourcemap"
)

var structTagLineRe = regexp.MustCompile(`^([ \t]*)([\p{L}_][\p{L}\p{N}_]*)[ \t]+[^` + "`" + `=:\n]*` + "`" + `([^` + "`" + `\n]*)$`)

// structTagCompletions returns completions when the caret is inside a
// struct field tag on its line, or nil otherwise.
func structTagCompletions(source string, end int) *completionContext {
	lineStart := strings.LastIndexByte(source[:end], '\n') + 1
	line := source[lineStart:end]
	m := structTagLineRe.FindStringSubmatchIndex(line)
	if m == nil {
		return nil
	}
	field := line[m[4]:m[5]]
	tag := line[m[6]:m[7]]
	tagStart := lineStart + m[6]
	camel, snake := tagNameVariants(field)

	// Inside a quoted tag value: json:"<caret>".
	if i := strings.LastIndex(tag, `:"`); i >= 0 && !strings.Contains(tag[i+2:], `"`) {
		typed := tag[i+2:]
		ctx := &completionContext{
			Query:      typed,
			Range:      sourcemap.Range{Start: sourcemap.At(source, tagStart+i+2), End: sourcemap.At(source, end)},
			Items:      []any{},
			Incomplete: true,
		}
		for _, v := range []struct{ value, detail string }{
			{camel, "json 字段名"},
			{snake, "json 字段名（蛇形）"},
			{camel + ",omitempty", "为空时省略"},
			{"-", "不序列化"},
		} {
			if strings.HasPrefix(v.value, typed) {
				ctx.Items = append(ctx.Items, tagItem(v.value, v.detail, len(ctx.Items), ctx))
			}
		}
		return ctx
	}
	// Typing the tag itself (empty or a partial key, possibly after
	// a completed key): offer whole key:"value" pairs.
	typed := tag
	if i := strings.LastIndex(tag, " "); i >= 0 {
		typed = tag[i+1:]
	}
	ctx := &completionContext{
		Query:      typed,
		Range:      sourcemap.Range{Start: sourcemap.At(source, end-len(typed)), End: sourcemap.At(source, end)},
		Items:      []any{},
		Incomplete: true,
	}
	for _, kv := range []struct{ text, detail string }{
		{`json:"` + camel + `"`, "json 字段名"},
		{`json:"` + snake + `"`, "json 字段名（蛇形）"},
		{`json:"` + camel + `,omitempty"`, "为空时省略"},
		{`json:"-"`, "不序列化"},
		{`yaml:"` + snake + `"`, "yaml 字段名"},
		{`xml:"` + camel + `"`, "xml 字段名"},
		{`form:"` + snake + `"`, "表单字段名"},
	} {
		if strings.HasPrefix(kv.text, typed) {
			ctx.Items = append(ctx.Items, tagItem(kv.text, kv.detail, len(ctx.Items), ctx))
		}
	}
	return ctx
}

// tagNameVariants converts a field name to camelCase and snake_case:
// Nick -> nick/nick, UserName -> userName/user_name, UserID ->
// userId/user_id, ID -> id/id.
func tagNameVariants(field string) (camel, snake string) {
	words := splitFieldWords(field)
	if len(words) == 0 {
		return field, field
	}
	lower := make([]string, len(words))
	for i, w := range words {
		lower[i] = strings.ToLower(w)
	}
	snake = strings.Join(lower, "_")
	var b strings.Builder
	b.WriteString(lower[0])
	for _, w := range lower[1:] {
		r, n := utf8.DecodeRuneInString(w)
		b.WriteRune(unicode.ToUpper(r))
		b.WriteString(w[n:])
	}
	return b.String(), snake
}

func splitFieldWords(field string) []string {
	runes := []rune(field)
	var words []string
	start := 0
	for i := 1; i < len(runes); i++ {
		prev, cur := runes[i-1], runes[i]
		boundary := unicode.IsLower(prev) && unicode.IsUpper(cur) ||
			unicode.IsLetter(prev) && unicode.IsDigit(cur) ||
			unicode.IsDigit(prev) && unicode.IsLetter(cur) ||
			// Acronym end: IDValue -> ID, Value.
			unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(runes) && unicode.IsLower(runes[i+1])
		if boundary {
			words = append(words, string(runes[start:i]))
			start = i
		}
	}
	return append(words, string(runes[start:]))
}

// tagItem builds one tag completion in list order: the plain
// json:"name" first, not whatever alphabetical order makes of
// json:"-" vs json:"nick".
func tagItem(label, detail string, order int, ctx *completionContext) any {
	item := obj(completionItem(label, label, detail, 10, ctx))
	item["filterText"] = label
	item["sortText"] = string(rune('0' + order))
	return item
}
