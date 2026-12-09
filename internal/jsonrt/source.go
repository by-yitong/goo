package gooruntime

import _ "embed"

// Source is materialized into the user's module by goo build and goo lsp.
//
//go:embed json.go
var Source string
