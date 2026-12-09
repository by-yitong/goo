package lsp

import (
	"goo/internal/compiler"
	"path/filepath"
	"strings"
)

func sourceDocument(uri string) bool {
	return strings.HasSuffix(uri, ".goo") || strings.HasSuffix(uri, ".go")
}

// URI spellings from VS Code and gopls can differ in drive letter and escaping.
func (s *Server) generatedOutput(uri string) *compiler.Output {
	if out := s.Outputs[uri]; out != nil {
		return out
	}
	name := Path(uri)
	for key, out := range s.Outputs {
		if samePath(Path(key), name) {
			return out
		}
	}
	return nil
}
func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if filepath.VolumeName(a) != "" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// Every generated file stays open only in the private backend, including files
// whose Goo source was never opened by the user. gopls sees a complete module.
func (s *Server) syncVirtual(next map[string]string) {
	if s.Virtual == nil {
		s.Virtual = map[string]string{}
	}
	for uri, source := range next {
		previous, exists := s.Virtual[uri]
		if exists && previous == source && s.Versions[uri] > 0 {
			continue
		}
		s.Versions[uri]++
		method := "textDocument/didChange"
		params := map[string]any{"textDocument": map[string]any{"uri": uri, "version": s.Versions[uri]}, "contentChanges": []any{map[string]any{"text": source}}}
		if !exists || s.Versions[uri] == 1 {
			method = "textDocument/didOpen"
			params = map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "go", "version": s.Versions[uri], "text": source}}
		}
		s.Backend.Write(Message{"jsonrpc": "2.0", "method": method, "params": params})
	}
	for uri := range s.Virtual {
		if _, ok := next[uri]; !ok {
			s.Backend.Write(Message{"jsonrpc": "2.0", "method": "textDocument/didClose", "params": map[string]any{"textDocument": map[string]any{"uri": uri}}})
		}
	}
}

const builtinURI = "goo-builtin:/json.go"

func runtimeURI(uri string) bool {
	return strings.HasSuffix(strings.ReplaceAll(Path(uri), "\\", "/"), "/internal/gooruntime/goo_runtime_gen.go")
}
func (s *Server) sourceVersion(name string) (int, bool) {
	for uri := range s.Open {
		if samePath(Path(uri), name) {
			return s.Versions[uri], true
		}
	}
	return 0, false
}
