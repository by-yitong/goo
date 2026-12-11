package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"go/types"
	"goo/internal/compiler"
	jsonrt "goo/internal/jsonrt"
	"goo/internal/project"
	"goo/internal/sourcemap"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type Server struct {
	mu               sync.Mutex
	AnalysisCancel   context.CancelFunc
	AnalysisVersion  int
	AnalysisPending  bool
	Pending          []Message
	Closing          bool
	Root             string
	Pruned           bool
	AnalysisDirty    bool
	AnalyzedVersions map[string]int
	DiagSource       map[string]string
	DiagFormat       map[string][]any
	Documents        map[string]string
	Outputs          map[string]*compiler.Output
	// LastErrors is the latest analysis's Result.Errors, kept so pull
	// diagnostics can answer from it without re-running the check.
	LastErrors []error
	// loader is the one PackageLoader for the server's lifetime. Its
	// caches (checked external packages, `go list` resolutions,
	// directory scans) survive across analyses, so fmt and its
	// transitive deps are type-checked once, not once per keystroke.
	// Each analysis swaps its own overlay in (see CompileContext).
	loader      *compiler.PackageLoader
	Open        map[string]bool
	Versions    map[string]int
	ResolveURIs map[string]string
	Client      *Writer
	Log         *log.Logger
	// stdImports caches the standard library import paths and package
	// names (from `go list std`) for import completion, loaded once.
	stdImports       map[string]string
	stdImportsLoaded bool
	// stdPackages caches standard library packages loaded on demand
	// (via go/importer) for auto-import member completion.
	stdPackages map[string]*types.Package
	stdImporter types.Importer
	// depImports caches dependency package paths/names for import
	// completion, keyed by module root and go.mod mtime.
	depImports map[string]string
	depRoot    string
	depModTime time.Time
}

func New(w io.Writer) *Server {
	return &Server{Documents: map[string]string{}, Outputs: map[string]*compiler.Output{}, Open: map[string]bool{}, Versions: map[string]int{}, AnalyzedVersions: map[string]int{}, ResolveURIs: map[string]string{}, Client: &Writer{w: w}, Log: log.New(os.Stderr, "goo lsp: ", log.LstdFlags)}
}

// logMessage sends a line to the client's Output channel via
// window/logMessage and mirrors it to stderr, so diagnostics are
// visible even when the server's stderr capture is not where the
// user is looking.
func (s *Server) logMessage(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	s.Log.Print(message)
	if s.Client != nil {
		s.Client.Write(Message{"jsonrpc": "2.0", "method": "window/logMessage", "params": map[string]any{"type": 3, "message": "goo lsp: " + message}})
	}
}
func URI(name string) string {
	name = filepath.ToSlash(name)
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return (&url.URL{Scheme: "file", Path: name}).String()
}
func Path(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	p := u.Path
	if runtime.GOOS == "windows" && len(p) > 2 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.Clean(filepath.FromSlash(p))
}
func idKey(v any) string { b, _ := json.Marshal(v); return string(b) }
func (s *Server) Serve(r io.Reader) error {
	reader := bufio.NewReader(r)
	defer func() {
		s.mu.Lock()
		s.Closing = true
		if s.AnalysisCancel != nil {
			s.AnalysisCancel()
		}
		s.mu.Unlock()
	}()
	for {
		m, err := Read(reader)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		err = s.handle(m)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if text(m["method"]) == "exit" {
			return nil
		}
	}
}
func (s *Server) start(params map[string]any) error {
	root := Path(text(params["rootUri"]))
	if root == "" {
		if folders, ok := params["workspaceFolders"].([]any); ok && len(folders) > 0 {
			root = Path(text(obj(folders[0])["uri"]))
		}
	}
	if root == "" {
		root, _ = os.Getwd()
	}
	s.Root = root
	if err := s.refresh(); err != nil {
		s.Log.Print(err)
	}
	return nil
}
func (s *Server) refresh() error {
	// Warm the import-candidate indexes at startup / first analysis so
	// the first quickfix already sees them: both load in the background
	// from `go list`, and would otherwise only start when the first
	// missing-import request arrives.
	ensureStdlibIndex()
	ensureThirdPartyIndex(s.Root)
	s.AnalysisDirty = true
	documents := map[string]string{}
	for name, source := range s.Documents {
		documents[name] = source
	}
	p, err := project.Open(s.Root, documents)
	if err != nil {
		return err
	}
	// The LSP always type-checks with the direct go/types entry point
	// instead of packages.Load. The CLI never sets this flag.
	p.NativeCheck = true
	p.SkipPrune = s.Pruned
	s.Pruned = true
	// One loader for the server's lifetime: its external-package cache
	// is what keeps the Nth analysis from re-type-checking fmt. A
	// failed build leaves p.Loader nil, which falls back to a fresh
	// loader per analysis (the old behaviour).
	if s.loader == nil || s.loader.Root() != s.Root {
		if l, err := compiler.NewPackageLoader(s.Root, nil); err == nil {
			s.loader = l
		}
	}
	p.Loader = s.loader
	// Analysis runs asynchronously; requests that arrive while it is
	// pending are queued in handle() until the analysis is fresh.
	s.scheduleAnalysis(p)
	return nil
}
func (s *Server) applyAnalysis(p *project.Project, r *compiler.Result) error {
	s.LastErrors = r.Errors
	next := map[string]*compiler.Output{}
	for name, out := range r.Files {
		next[URI(name)] = out
	}
	s.Outputs = next
	s.publishSyntaxDiagnostics(r)
	return nil
}
func (s *Server) generatedURI(uri string) string {
	if strings.HasSuffix(uri, ".goo") {
		return URI(compiler.GeneratedName(Path(uri)))
	}
	return uri
}

// output finds the analysis output for a document. s.Outputs is keyed
// by generated file name (see applyAnalysis), so a .goo URI is first
// tried as-is and then translated to its generated name.
func (s *Server) output(uri string) *compiler.Output {
	if out := s.generatedOutput(uri); out != nil {
		return out
	}
	return s.generatedOutput(s.generatedURI(uri))
}
func (s *Server) handle(m Message) error {
	method := text(m["method"])
	params := obj(m["params"])
	if method == "goo/builtinSource" {
		return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": jsonrt.Source})
	}
	if method == "initialize" {
		if err := s.start(params); err != nil {
			return s.replyError(m, -32002, err.Error())
		}
		// The native handlers are the only backend: advertise exactly
		// what they implement.
		return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{"capabilities": s.nativeCapabilities(), "serverInfo": map[string]any{"name": "goo", "version": "native"}}})
	}
	if method == "" {
		// The server never sends requests, so a response has nothing
		// to answer; drop it.
		return nil
	}
	if s.Root == "" {
		return s.replyError(m, -32002, "server not initialized")
	}
	if method == "textDocument/semanticTokens/full/delta" {
		method = "textDocument/semanticTokens/full"
		m["method"] = method
		delete(params, "previousResultId")
	}
	doc := obj(params["textDocument"])
	uri := text(doc["uri"])
	if uri == "" && (method == "completionItem/resolve" || method == "codeAction/resolve") {
		uri = s.ResolveURIs[idKey(params["data"])]
	}
	if method == "$/cancelRequest" {
		s.cancelPending(params["id"])
		return nil
	}
	if method == "shutdown" || method == "exit" {
		if s.AnalysisCancel != nil {
			s.AnalysisCancel()
		}
		s.AnalysisPending = false
		s.Closing = true
		if method == "shutdown" {
			return s.replyResult(m, nil)
		}
		return nil
	}
	// Completions only describe the requested document, so they can be
	// served as soon as that document is fresh. Definitions, references,
	// renames and hovers can point into any file, so they wait until the
	// whole analysis is fresh; otherwise a target in an edited file comes
	// back at its pre-edit position.
	fresh := s.freshSource(uri)
	if method != "textDocument/completion" {
		fresh = s.freshAll()
	}
	if m["id"] != nil && sourceDocument(uri) && s.AnalysisPending && method != "textDocument/formatting" && method != "textDocument/onTypeFormatting" && !fresh {
		s.Pending = append(s.Pending, m)
		return nil
	}
	switch method {
	case "initialized":
		return nil
	case "workspace/didChangeWatchedFiles":
		if err := s.refresh(); err != nil {
			s.Log.Print(err)
		}
		if changes, ok := params["changes"].([]any); ok {
			for _, c := range changes {
				change := obj(c)
				// A file changed on disk is no longer described by the last
				// analysis; drop it so its requests wait for the new one.
				delete(s.AnalyzedVersions, text(change["uri"]))
				// A generated file created outside the LSP re-enables the
				// one-time stale-file sweep on the next analysis.
				if strings.HasSuffix(text(change["uri"]), "_goo_gen.go") || strings.HasSuffix(text(change["uri"]), "_goo_gen_test.go") {
					s.Pruned = false
				}
			}
		}
		return nil
	case "textDocument/didOpen":
		if sourceDocument(uri) {
			s.Documents[Path(uri)] = text(doc["text"])
			s.Open[uri] = true
			s.Versions[uri] = integer(doc["version"])
			if err := s.refresh(); err != nil {
				s.Log.Print(err)
			}
		}
		return nil
	case "textDocument/didChange":
		if sourceDocument(uri) {
			s.invalidatePending(uri)
			source := s.Documents[Path(uri)]
			if changes, ok := params["contentChanges"].([]any); ok {
				for _, v := range changes {
					change := obj(v)
					if _, ok := change["range"]; ok {
						r := decodeRange(change["range"])
						a, b := sourcemap.Offset(source, r.Start), sourcemap.Offset(source, r.End)
						source = source[:a] + text(change["text"]) + source[b:]
					} else {
						source = text(change["text"])
					}
				}
			}
			s.Documents[Path(uri)] = source
			s.Versions[uri] = integer(doc["version"])
			if err := s.refresh(); err != nil {
				s.Log.Print(err)
			}
		}
		return nil
	case "textDocument/didClose":
		if sourceDocument(uri) {
			s.invalidatePending(uri)
			delete(s.Open, uri)
			delete(s.Documents, Path(uri))
			delete(s.DiagSource, uri)
			delete(s.DiagFormat, uri)
			if err := s.refresh(); err != nil {
				s.Log.Print(err)
			}
		}
		return nil
	case "textDocument/didSave":
		// Nothing to do: the document text is already tracked, and
		// the analysis refreshes on didChange.
		return nil
	case "textDocument/formatting":
		if strings.HasSuffix(uri, ".goo") {
			src := s.Documents[Path(uri)]
			if src == "" {
				b, _ := os.ReadFile(Path(uri))
				src = string(b)
			}
			formatted, err := compiler.Format(src)
			if err != nil {
				// Unparseable code (still being typed, or a pasted
				// JSON blob) formats to nothing, quietly: an error
				// reply pops a notification on every save.
				return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": []any{}})
			}
			edits := []any{}
			if formatted != src {
				edits = append(edits, map[string]any{"range": sourcemap.Range{Start: sourcemap.Position{}, End: sourcemap.At(src, len(src))}, "newText": formatted})
			}
			return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": edits})
		}
	}
	if strings.HasSuffix(uri, ".goo") && !s.readySource(uri) && m["id"] != nil && method != "textDocument/onTypeFormatting" {
		return s.emptySourceReply(m, method, uri, params)
	}
	// Every request is answered by a native handler. A handler that
	// fails reports an error directly; a handler that declines (nothing
	// at the cursor, no action to offer) gets the method-appropriate
	// empty result below. There is no backend left to fall back to.
	if m["id"] != nil {
		handled, err := s.tryNative(m, method, uri)
		if handled {
			return nil
		}
		if err != nil {
			return s.replyError(m, -32602, err.Error())
		}
		return s.unhandledReply(m, method)
	}
	return nil
}

// unhandledReply answers a request no native handler claimed with the
// method-appropriate empty result, so the editor treats it as "nothing
// here" instead of hanging. Rename has no empty result: it fails.
func (s *Server) unhandledReply(m Message, method string) error {
	var result any
	switch method {
	case "textDocument/rename":
		return s.replyError(m, -32602, "cannot rename here")
	case "textDocument/diagnostic":
		result = map[string]any{"kind": "full", "items": []any{}}
	case "textDocument/references", "textDocument/documentHighlight",
		"textDocument/documentSymbol", "textDocument/foldingRange",
		"textDocument/selectionRange", "textDocument/semanticTokens/full",
		"textDocument/inlayHint", "textDocument/codeAction",
		"textDocument/codeLens", "textDocument/documentLink",
		"textDocument/formatting", "textDocument/rangeFormatting",
		"textDocument/onTypeFormatting",
		"callHierarchy/incomingCalls", "callHierarchy/outgoingCalls",
		"workspace/symbol":
		result = []any{}
	case "textDocument/completion":
		result = map[string]any{"isIncomplete": false, "items": []any{}}
	case "completionItem/resolve", "codeAction/resolve":
		result = m["params"]
	case "textDocument/hover", "textDocument/definition",
		"textDocument/typeDefinition", "textDocument/implementation",
		"textDocument/prepareCallHierarchy",
		"textDocument/signatureHelp":
		result = nil
	default:
		return s.replyError(m, -32601, "method not found: "+method)
	}
	return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": result})
}
func (s *Server) replyError(m Message, code int, message string) error {
	if m["id"] == nil {
		s.Log.Print(message)
		return nil
	}
	return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "error": map[string]any{"code": code, "message": message}})
}
func decodePosition(v any) sourcemap.Position {
	if p, ok := v.(sourcemap.Position); ok {
		return p
	}
	m := obj(v)
	return sourcemap.Position{Line: integer(m["line"]), Character: integer(m["character"])}
}
func decodeRange(v any) sourcemap.Range {
	if r, ok := v.(sourcemap.Range); ok {
		return r
	}
	m := obj(v)
	return sourcemap.Range{Start: decodePosition(m["start"]), End: decodePosition(m["end"])}
}
