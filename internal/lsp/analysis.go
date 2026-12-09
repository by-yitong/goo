package lsp

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"time"

	"goo/internal/project"
)

func (s *Server) scheduleAnalysis(p *project.Project) {
	if s.AnalysisCancel != nil {
		s.AnalysisCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.AnalysisCancel = cancel
	s.AnalysisVersion++
	version := s.AnalysisVersion
	s.AnalysisPending = true
	go func() {
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		result, err := p.CompileContext(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() != nil || s.Closing || s.AnalysisVersion != version {
			return
		}
		s.AnalysisPending = false
		if err != nil {
			s.Log.Print(err)
		} else if err = s.applyAnalysis(p, result); err != nil {
			s.Log.Print(err)
		}
		pending := s.Pending
		s.Pending = nil
		for _, message := range pending {
			if err := s.handle(message); err != nil {
				s.Log.Print(err)
			}
		}
	}()
}
func (s *Server) cancelPending(id any) {
	for i, message := range s.Pending {
		if idKey(message["id"]) == idKey(id) {
			s.Pending = append(s.Pending[:i], s.Pending[i+1:]...)
			s.replyError(message, -32800, "Request cancelled")
			return
		}
	}
}

// Queued coordinates belong to the version at request time. Never replay them
// against a later edit of the same source document.
func (s *Server) invalidatePending(uri string) {
	remaining := s.Pending[:0]
	for _, message := range s.Pending {
		params := obj(message["params"])
		u := text(obj(params["textDocument"])["uri"])
		if u != "" && samePath(Path(u), Path(uri)) {
			s.replyError(message, -32801, "Document changed before analysis completed")
		} else {
			remaining = append(remaining, message)
		}
	}
	s.Pending = remaining
}
func (s *Server) source(uri string) string {
	name := Path(uri)
	for key, source := range s.Documents {
		if samePath(key, name) {
			return source
		}
	}
	if out := s.output(uri); out != nil {
		return out.File.Source
	}
	data, _ := os.ReadFile(name)
	return string(data)
}
func (s *Server) readySource(uri string) bool {
	out := s.output(uri)
	if out == nil {
		return false
	}
	return hasPackage(out.File.Source) && hasPackage(out.Generated)
}
func (s *Server) emptySourceReply(message Message, method, uri string, params map[string]any) error {
	var result any
	switch method {
	case "textDocument/completion":
		result = mergeCompletion(nil, s.sourceCompletions(uri, decodePosition(params["position"])))
	case "textDocument/semanticTokens/full":
		result = map[string]any{"data": []any{}}
	case "textDocument/documentSymbol", "textDocument/inlayHint", "textDocument/codeAction", "textDocument/foldingRange", "textDocument/documentHighlight", "textDocument/references":
		result = []any{}
	case "textDocument/diagnostic":
		result = map[string]any{"kind": "full", "items": []any{}}
	default:
		result = nil
	}
	return s.Client.Write(Message{"jsonrpc": "2.0", "id": message["id"], "result": result})
}

// A missing package clause has no semantic backend yet, but source completion
// still works and parser diagnostics stay attached to the editable document.
func hasPackage(source string) bool {
	a, _ := parser.ParseFile(token.NewFileSet(), "source.goo", source, parser.PackageClauseOnly)
	return a != nil && a.Name != nil && strings.TrimSpace(a.Name.Name) != "" && a.Name.Name != "_"
}
