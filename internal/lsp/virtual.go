package lsp

import (
	"goo/internal/compiler"
	"path/filepath"
	"strings"
)

func sourceDocument(uri string) bool {
	return strings.HasSuffix(uri, ".goo") || strings.HasSuffix(uri, ".go")
}

// URI spellings from VS Code can differ in drive letter and escaping.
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

// builtinURI is where runtime (jsonrt) symbols point: the embedded
// runtime source the native hover/definition handlers read directly,
// not a file on disk.
const builtinURI = "goo-builtin:/json.go"
