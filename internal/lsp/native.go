// Native LSP dispatch layer.
//
// The native backend is the only backend: it answers LSP requests from
// the goo analysis directly (positions and URIs are .goo source
// positions). There is no proxy behind it, so a handler that fails
// reports an error instead of falling back, and a handler that declines
// (nothing at the cursor, no action to offer) gets the method-appropriate
// empty result from handle(). Plain .go files are never handled here:
// the extension routes them to the Go extension.
package lsp

import (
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
// with a nil error declines: handle() answers with the method-appropriate
// empty result. Returning false with a non-nil error fails: handle()
// answers with that error. Handlers run with s.mu held, like the rest of
// handle(); they must not call s.handle or block waiting for an analysis
// (handle() already queued the request until the analysis is fresh).
type nativeHandler func(s *Server, m Message) (bool, error)

var nativeHandlers = map[string]nativeHandler{}

// registerNative registers a native handler for one LSP method. Each
// feature lives in its own file and registers itself from init, so no two
// features ever edit the same file to wire up.
func registerNative(method string, h nativeHandler) {
	nativeHandlers[method] = h
}

// tryNative dispatches a request to its native handler when one is
// registered. It reports whether the request was answered and, when a
// handler fails, the error. .go files are never handled natively.
func (s *Server) tryNative(m Message, method, uri string) (bool, error) {
	h, ok := nativeHandlers[method]
	if !ok {
		return false, nil
	}
	if uri != "" && !strings.HasSuffix(uri, ".goo") {
		return false, nil
	}
	return h(s, m)
}

func (s *Server) replyResult(m Message, result any) error {
	return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": result})
}

// nativeCapabilities advertises exactly what the registered native handlers
// implement. This is the server's only capability table.
func (s *Server) nativeCapabilities() map[string]any {
	// textDocumentSync must be advertised or the client never sends
	// didOpen/didChange and the server works off the on-disk text:
	// member completion after typing "fmt." then sees no dot at the
	// cursor. Full sync keeps the server's copy identical to the
	// editor's without relying on incremental offset splicing.
	caps := map[string]any{"documentFormattingProvider": true, "textDocumentSync": map[string]any{"openClose": true, "change": 1}}
	for method := range nativeHandlers {
		switch method {
		case "textDocument/completion":
			caps["completionProvider"] = map[string]any{"triggerCharacters": []string{".", "(", "`", "\""}}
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
			caps["codeActionProvider"] = map[string]any{"codeActionKinds": []string{"quickfix", "refactor.rewrite", "source.organizeImports"}}
		case "textDocument/codeLens":
			caps["codeLensProvider"] = map[string]any{"resolveProvider": false}
		case "textDocument/documentLink":
			caps["documentLinkProvider"] = map[string]any{"resolveProvider": false}
		case "textDocument/formatting":
			caps["documentFormattingProvider"] = true
		case "textDocument/rangeFormatting":
			caps["documentRangeFormattingProvider"] = true
		case "textDocument/onTypeFormatting":
			caps["documentOnTypeFormattingProvider"] = map[string]any{"firstTriggerCharacter": ",", "moreTriggerCharacter": []string{}}
		case "textDocument/rename", "textDocument/prepareRename":
			caps["renameProvider"] = map[string]any{"prepareProvider": true}
		case "textDocument/foldingRange":
			caps["foldingRangeProvider"] = true
		case "textDocument/selectionRange":
			caps["selectionRangeProvider"] = true
		case "textDocument/semanticTokens/full", "textDocument/semanticTokens/range":
			caps["semanticTokensProvider"] = map[string]any{"legend": map[string]any{"tokenTypes": semanticTokenTypes, "tokenModifiers": semanticTokenModifiers}, "range": true, "full": map[string]any{"delta": false}}
		case "textDocument/inlayHint":
			caps["inlayHintProvider"] = map[string]any{"resolveProvider": false}
		case "textDocument/signatureHelp":
			caps["signatureHelpProvider"] = map[string]any{"triggerCharacters": []string{"(", ","}}
		case "callHierarchy/incomingCalls", "callHierarchy/outgoingCalls":
			caps["callHierarchyProvider"] = true
		case "textDocument/prepareCallHierarchy":
			caps["callHierarchyProvider"] = true
		case "textDocument/prepareTypeHierarchy":
			caps["typeHierarchyProvider"] = true
		}
		// textDocument/diagnostic is deliberately not advertised:
		// diagnostics are pushed via publishDiagnostics, and a client
		// that also pulls (VS Code) would show every diagnostic twice.
		// gopls does the same. The pull handler stays registered for
		// clients that ask anyway.
	}
	return caps
}
