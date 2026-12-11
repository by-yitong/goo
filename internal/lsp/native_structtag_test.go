package lsp

import (
	"strings"
	"testing"
)

func TestStructTagCompletions(t *testing.T) {
	labels := func(src string) []string {
		ctx := structTagCompletions(src, len(src))
		if ctx == nil {
			return nil
		}
		out := []string{}
		for _, item := range ctx.Items {
			out = append(out, text(obj(item)["label"]))
		}
		return out
	}
	// Empty tag: whole key:"value" pairs with the converted name.
	got := labels("package main\n\nstruct Name {\n\tNick string `")
	if len(got) == 0 || got[0] != `json:"nick"` {
		t.Fatalf("empty tag completions = %v", got)
	}
	// Inside the json value: name variants.
	got = labels("package main\n\nstruct Name {\n\tUserName string `json:\"")
	if len(got) < 2 || got[0] != "userName" || got[1] != "user_name" {
		t.Fatalf("json value completions = %v", got)
	}
	// Partial key filters.
	got = labels("package main\n\nstruct Name {\n\tNick string `js")
	for _, l := range got {
		if !strings.HasPrefix(l, "js") {
			t.Fatalf("partial key completions = %v", got)
		}
	}
	if len(got) == 0 {
		t.Fatal("partial key completions empty")
	}
	// Not a struct tag: no completions.
	if got := labels("package main\n\nfunc main() {\n\ts := `"); got != nil {
		t.Fatalf("raw string completions = %v", got)
	}
	if camel, snake := tagNameVariants("UserID"); camel != "userId" || snake != "user_id" {
		t.Fatalf("UserID variants = %q %q", camel, snake)
	}
	if camel, snake := tagNameVariants("ID"); camel != "id" || snake != "id" {
		t.Fatalf("ID variants = %q %q", camel, snake)
	}
}
