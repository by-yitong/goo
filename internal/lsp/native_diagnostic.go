// Native diagnostics: textDocument/diagnostic (pull) answered from the
// latest analysis, the same diagnostics the push path publishes.
// .go documents fall back to gopls; a document with no analysis yet
// falls back too.
package lsp

import (
	"strings"
)

func init() {
	registerNative("textDocument/diagnostic", nativeDiagnostic)
}

func nativeDiagnostic(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	if !strings.HasSuffix(uri, ".goo") {
		return false, nil
	}
	if s.output(uri) == nil {
		return false, nil
	}
	items := s.diagnosticsFor(uri, s.LastErrors)
	if items == nil {
		items = []any{}
	}
	return true, s.replyResult(m, map[string]any{"kind": "full", "items": items})
}
