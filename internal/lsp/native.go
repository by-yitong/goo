// Native LSP dispatch layer.
//
// The native backend answers LSP requests from the goo analysis directly
// (positions and URIs are .goo source positions), instead of forwarding
// them to gopls and mapping the results back. The gopls backend stays as
// the fallback and as the backend for .go files.
//
// Backend selection is per server: GOO_LSP_BACKEND=gopls|native (default
// native; GOO_LSP_BACKEND=gopls opts back into the gopls proxy). GOO_LSP_NATIVE_METHODS optionally lists the methods answered
// natively, comma-separated; unset means every registered native handler.
// A native handler that returns false (or an error) falls back to gopls,
// so a half-migrated method never breaks the editor: it just costs one
// gopls round trip.
package lsp

import (
	"os"
	"strings"
)

// Semantic token legend for the native backend. The token worker
// (native_tokens.go) classifies .goo tokens into these types; the legend
// here must match its indices.
var semanticTokenTypes = []string{
	"namespace", "type", "class", "enum", "interface", "struct",
	"typeParameter", "parameter", "variable", "property", "enumMember",
	"event", "function", "method", "macro", "keyword", "modifier",
	"comment", "string", "number", "regexp", "operator", "decorator",
}

var semanticTokenModifiers = []string{
	"declaration", "definition", "readonly", "static", "deprecated",
	"abstract", "async", "modification", "documentation", "defaultLibrary",
}

// m carries source (.goo) positions and URIs. The handler must write its
// reply to s.Client itself and return true when it did. Returning false
// (or an error) falls back to the gopls backend. Handlers run with s.mu
// held, like the rest of handle(); they must not call s.handle or block
// waiting for an analysis (handle() already queued the request until the
// analysis is fresh).
type nativeHandler func(s *Server, m Message) (bool, error)

var nativeHandlers = map[string]nativeHandler{}

// registerNative registers a native handler for one LSP method. Each
// feature lives in its own file and registers itself from init, so no two
// features ever edit the same file to wire up.
func registerNative(method string, h nativeHandler) {
	nativeHandlers[method] = h
}

// nativeMethods returns the set of methods answered natively, or nil for
// every registered handler. The server field wins over the environment so
// tests can flip a server without touching process-global state.
func (s *Server) nativeMethods() map[string]bool {
	if s.NativeMethods != nil {
		return s.NativeMethods
	}
	allow := os.Getenv("GOO_LSP_NATIVE_METHODS")
	if allow == "" {
		return nil
	}
	methods := map[string]bool{}
	for _, m := range strings.Split(allow, ",") {
		if m = strings.TrimSpace(m); m != "" {
			methods[m] = true
		}
	}
	return methods
}

func (s *Server) nativeEnabled(method string) bool {
	if !s.Native {
		return false
	}
	if methods := s.nativeMethods(); methods != nil && !methods[method] {
		return false
	}
	return true
}

// tryNative dispatches a request to its native handler when one is
// registered and enabled. It reports whether the request was answered
// natively; anything else falls through to the gopls backend. .go files
// always stay on gopls (decision: no downgrade for plain Go).
func (s *Server) tryNative(m Message, method, uri string) bool {
	h, ok := nativeHandlers[method]
	if !ok || !s.nativeEnabled(method) {
		return false
	}
	if uri != "" && !strings.HasSuffix(uri, ".goo") {
		return false
	}
	handled, err := h(s, m)
	if err != nil {
		s.Log.Printf("native %s failed, falling back to gopls: %v", method, err)
		return false
	}
	return handled
}

func (s *Server) replyResult(m Message, result any) error {
	return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": result})
}

// nativeCapabilities advertises exactly what the registered native handlers
// implement. Used when gopls is unavailable (native-only mode); while gopls
// still runs as fallback its capabilities are advertised instead.
func (s *Server) nativeCapabilities() map[string]any {
	caps := map[string]any{"documentFormattingProvider": true}
	for method := range nativeHandlers {
		switch method {
		case "textDocument/completion":
			caps["completionProvider"] = map[string]any{"triggerCharacters": []string{".", "("}}
		case "textDocument/hover":
			caps["hoverProvider"] = true
		case "textDocument/definition":
			caps["definitionProvider"] = true
		case "textDocument/typeDefinition":
			caps["typeDefinitionProvider"] = true
		case "textDocument/implementation":
			caps["implementationProvider"] = true
		case "textDocument/references":
			caps["referencesProvider"] = true
		case "textDocument/documentHighlight":
			caps["documentHighlightProvider"] = true
		case "textDocument/documentSymbol":
			caps["documentSymbolProvider"] = true
		case "workspace/symbol":
			caps["workspaceSymbolProvider"] = true
		case "textDocument/codeAction":
			caps["codeActionProvider"] = map[string]any{"codeActionKinds": []string{"quickfix", "source.organizeImports"}}
		case "textDocument/codeLens":
			caps["codeLensProvider"] = map[string]any{"resolveProvider": false}
		case "textDocument/documentLink":
			caps["documentLinkProvider"] = map[string]any{"resolveProvider": false}
		case "textDocument/formatting":
			caps["documentFormattingProvider"] = true
		case "textDocument/rangeFormatting":
			caps["documentRangeFormattingProvider"] = true
		case "textDocument/onTypeFormatting":
			caps["documentOnTypeFormattingProvider"] = map[string]any{"firstTriggerCharacter": "}", "moreTriggerCharacter": []string{}}
		case "textDocument/rename":
			caps["renameProvider"] = map[string]any{"prepareProvider": false}
		case "textDocument/foldingRange":
			caps["foldingRangeProvider"] = true
		case "textDocument/selectionRange":
			caps["selectionRangeProvider"] = true
		case "textDocument/semanticTokens/full":
			caps["semanticTokensProvider"] = map[string]any{"legend": map[string]any{"tokenTypes": semanticTokenTypes, "tokenModifiers": semanticTokenModifiers}, "range": false, "full": map[string]any{"delta": false}}
		case "textDocument/inlayHint":
			caps["inlayHintProvider"] = map[string]any{"resolveProvider": false}
		case "textDocument/signatureHelp":
			caps["signatureHelpProvider"] = map[string]any{"triggerCharacters": []string{"(", ","}}
		case "callHierarchy/incomingCalls", "callHierarchy/outgoingCalls":
			caps["callHierarchyProvider"] = true
		case "textDocument/prepareCallHierarchy":
			caps["callHierarchyProvider"] = true
		case "textDocument/diagnostic":
			caps["diagnosticProvider"] = map[string]any{"interFileDependencies": true, "workspaceDiagnostics": false}
		}
	}
	return caps
}
