package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"goo/internal/compiler"
	jsonrt "goo/internal/jsonrt"
	"goo/internal/project"
	"goo/internal/sourcemap"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

type request struct {
	Method, URI string
	Params      map[string]any
	Completion  *completionContext
	Outputs     map[string]*compiler.Output
}
type Server struct {
	mu              sync.Mutex
	AnalysisCancel  context.CancelFunc
	AnalysisVersion int
	AnalysisPending bool
	Pending         []Message
	Closing         bool
	Root            string
	Pruned          bool
	AnalysisDirty   bool
	AnalyzedVersions map[string]int
	DiagSource      map[string]string
	DiagFormat      map[string][]any
	Virtual         map[string]string
	Documents       map[string]string
	Outputs         map[string]*compiler.Output
	// LastErrors is the latest analysis's Result.Errors, kept so pull
	// diagnostics can answer from it without re-running the check.
	LastErrors      []error
	Requests        map[string]request
	BackendRequests map[string]bool
	Open            map[string]bool
	Versions        map[string]int
	ResolveURIs     map[string]string
	RenameNames     map[string]string
	// Native selects the native LSP backend (default; GOO_LSP_BACKEND=gopls
	// opts back into the gopls proxy).
	// Tests set it directly; start() also reads the environment.
	Native        bool
	NativeMethods map[string]bool
	Client, Backend *Writer
	Process         *exec.Cmd
	Log             *log.Logger
}

func New(w io.Writer) *Server {
	return &Server{Documents: map[string]string{}, Outputs: map[string]*compiler.Output{}, Requests: map[string]request{}, BackendRequests: map[string]bool{}, Open: map[string]bool{}, Versions: map[string]int{}, AnalyzedVersions: map[string]int{}, ResolveURIs: map[string]string{}, RenameNames: map[string]string{}, Client: &Writer{w: w}, Log: log.New(os.Stderr, "goo lsp: ", log.LstdFlags)}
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
		if s.Process != nil && s.Process.Process != nil {
			s.Process.Process.Kill()
			s.Process.Wait()
		}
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
	options := obj(params["initializationOptions"])
	if _, set := options["semanticTokens"]; !set {
		options["semanticTokens"] = true
	}
	params["initializationOptions"] = options
	s.Root = root
	// Default backend is native; GOO_LSP_BACKEND=gopls opts back into
	// the gopls proxy. Native handlers fall back to gopls on failure.
	if os.Getenv("GOO_LSP_BACKEND") != "gopls" {
		s.Native = true
	}
	if err := s.refresh(); err != nil {
		s.Log.Print(err)
	}
	binary := "gopls"
	if path := os.Getenv("GOO_GOPLS"); path != "" {
		binary = path
	}
	s.Process = exec.Command(binary)
	s.Process.Dir = root
	stdout, err := s.Process.StdoutPipe()
	if err != nil {
		if s.Native {
			s.Log.Printf("gopls unavailable, native-only mode: %v", err)
			return nil
		}
		return err
	}
	stdin, err := s.Process.StdinPipe()
	if err != nil {
		if s.Native {
			s.Log.Printf("gopls unavailable, native-only mode: %v", err)
			return nil
		}
		return err
	}
	s.Process.Stderr = os.Stderr
	if err = s.Process.Start(); err != nil {
		if s.Native {
			// Native mode can run without gopls (fallback and .go files
			// just become unavailable); gopls mode cannot.
			s.Log.Printf("gopls unavailable, native-only mode: %v", err)
			s.Process = nil
			return nil
		}
		return fmt.Errorf("start gopls: %w", err)
	}
	s.Backend = &Writer{w: stdin}
	go func() {
		r := bufio.NewReader(stdout)
		for {
			m, err := Read(r)
			if err != nil {
				if err != io.EOF {
					s.Log.Print(err)
				}
				return
			}
			s.mu.Lock()
			s.receive(m)
			s.mu.Unlock()
		}
	}()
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
	// Native backend: type-check with the direct go/types entry point
	// instead of packages.Load. The CLI never sets this flag.
	p.NativeCheck = s.Native
	p.SkipPrune = s.Pruned
	s.Pruned = true
	if s.Backend != nil {
		s.scheduleAnalysis(p)
		return nil
	}
	r, err := p.Compile()
	if err != nil {
		return err
	}
	if err := s.applyAnalysis(p, r); err != nil {
		return err
	}
	s.AnalyzedVersions = s.snapshotVersions(p)
	s.AnalysisDirty = false
	return nil
}
func (s *Server) applyAnalysis(p *project.Project, r *compiler.Result) error {
	s.LastErrors = r.Errors
	next := map[string]*compiler.Output{}
	for name, out := range r.Files {
		next[URI(name)] = out
	}
	s.Outputs = next
	virtual := map[string]string{}
	for name, out := range r.Files {
		if hasPackage(out.File.Source) {
			virtual[URI(name)] = out.Generated
		}
	}
	if len(p.Inputs) > 0 {
		virtual[URI(filepath.Join(p.Root, "internal", "gooruntime", "goo_runtime_gen.go"))] = compiler.Header + jsonrt.Source
	}
	if s.Backend != nil {
		s.syncVirtual(virtual)
	}
	s.Virtual = virtual
	s.publishSyntaxDiagnostics(r)
	return nil
}
func (s *Server) generatedURI(uri string) string {
	if strings.HasSuffix(uri, ".goo") {
		return URI(compiler.GeneratedName(Path(uri)))
	}
	return uri
}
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
		if s.Backend == nil {
			// Native-only mode (gopls unavailable): advertise exactly
			// what the registered native handlers implement.
			return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{"capabilities": s.nativeCapabilities(), "serverInfo": map[string]any{"name": "goo", "version": "native"}}})
		}
	}
	if s.Backend == nil && !s.Native {
		return s.replyError(m, -32002, "server not initialized")
	}
	if method == "" {
		delete(s.BackendRequests, idKey(m["id"]))
		if s.Backend == nil {
			return nil
		}
		return s.Backend.Write(m)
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
		return s.Backend.Write(m)
	}
	if method == "shutdown" || method == "exit" {
		if s.AnalysisCancel != nil {
			s.AnalysisCancel()
		}
		s.AnalysisPending = false
		s.Closing = true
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
	if m["id"] != nil && sourceDocument(uri) && s.AnalysisPending && method != "textDocument/formatting" && !fresh {
		s.Pending = append(s.Pending, m)
		return nil
	}
	switch method {
	case "initialized":
		if s.Backend == nil {
			return nil
		}
		if err := s.Backend.Write(m); err != nil {
			return err
		}
		s.syncVirtual(s.Virtual)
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
				change["uri"] = s.generatedURI(text(change["uri"]))
			}
		}
	case "textDocument/didOpen":
		if sourceDocument(uri) {
			s.Documents[Path(uri)] = text(doc["text"])
			s.Open[uri] = true
			s.Versions[uri] = integer(doc["version"])
			if err := s.refresh(); err != nil {
				s.Log.Print(err)
			}
			doc["uri"] = s.generatedURI(uri)
			doc["languageId"] = "go"
			if out := s.output(uri); out != nil {
				doc["text"] = out.Generated
			}
			if strings.HasSuffix(uri, ".goo") {
				return nil
			}
		}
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
			if strings.HasSuffix(uri, ".goo") {
				return nil
			}
		}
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
			doc["uri"] = s.generatedURI(uri)
			if strings.HasSuffix(uri, ".goo") {
				return nil
			}
		}
	case "textDocument/didSave":
		if strings.HasSuffix(uri, ".goo") {
			doc["uri"] = s.generatedURI(uri)
			delete(params, "text")
		}
	case "textDocument/formatting":
		if strings.HasSuffix(uri, ".goo") {
			src := s.Documents[Path(uri)]
			if src == "" {
				b, _ := os.ReadFile(Path(uri))
				src = string(b)
			}
			formatted, err := compiler.Format(src)
			if err != nil {
				return s.replyError(m, -32602, err.Error())
			}
			edits := []any{}
			if formatted != src {
				edits = append(edits, map[string]any{"range": sourcemap.Range{Start: sourcemap.Position{}, End: sourcemap.At(src, len(src))}, "newText": formatted})
			}
			return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "result": edits})
		}
	}
	if strings.HasSuffix(uri, ".goo") && !s.readySource(uri) && m["id"] != nil {
		return s.emptySourceReply(m, method, uri, params)
	}
	// Native backend: answer from the goo analysis directly. A handler
	// that declines (or fails) falls through to gopls below.
	if m["id"] != nil && s.tryNative(m, method, uri) {
		return nil
	}
	if method == "textDocument/rename" {
		if out := s.output(uri); out != nil {
			pos := out.File.Token.Pos(sourcemap.Offset(out.File.Source, decodePosition(params["position"])))
			for _, x := range out.File.Original {
				if x.Pos() <= pos && pos <= x.End() {
					if id, ok := x.(*ast.Ident); ok {
						if o := out.File.Engine.Objects[out.File.Name+":"+strconv.Itoa(out.File.Token.Offset(id.Pos()))]; o != nil {
							old := sourceName(out.File, o, o.Name())
							if old != o.Name() {
								original := text(params["newName"])
								generated := compiler.ExportName(original)
								params["newName"] = generated
								s.RenameNames[generated] = original
							}
						}
					}
				}
			}
		}
	}
	if m["id"] != nil {
		req := request{Method: method, URI: uri, Params: params, Outputs: s.Outputs}
		if method == "textDocument/completion" && sourceDocument(uri) {
			req.Completion = s.sourceCompletions(uri, decodePosition(params["position"]))
		}
		s.Requests[idKey(m["id"])] = req
	}
	if uri != "" && strings.HasSuffix(uri, ".goo") {
		if out := s.output(uri); out != nil {
			if p, ok := params["position"]; ok {
				params["position"] = out.Map.GeneratedPosition(decodePosition(p))
			}
			if r, ok := params["range"]; ok {
				params["range"] = out.Map.GeneratedRange(decodeRange(r))
			}
		}
		doc["uri"] = s.generatedURI(uri)
	}
	if s.Backend == nil {
		return s.replyError(m, -32002, "gopls backend unavailable")
	}
	return s.Backend.Write(m)
}
func (s *Server) replyError(m Message, code int, message string) error {
	if m["id"] == nil {
		s.Log.Print(message)
		return nil
	}
	return s.Client.Write(Message{"jsonrpc": "2.0", "id": m["id"], "error": map[string]any{"code": code, "message": message}})
}
func (s *Server) receive(m Message) {
	method := text(m["method"])
	if method != "" {
		if m["id"] != nil {
			s.BackendRequests[idKey(m["id"])] = true
		}
		if method == "textDocument/publishDiagnostics" {
			params := obj(m["params"])
			uri := text(params["uri"])
			if runtimeURI(uri) {
				return
			}
			if s.Native && s.generatedOutput(uri) != nil {
				// Native mode publishes its own diagnostics from the
				// direct check; gopls's mapped-back copy of the same
				// errors would duplicate them. (.go files are not
				// generated outputs, so their gopls diagnostics still
				// flow through.)
				return
			}
			s.mapValue(params, uri, false)
		} else if params, ok := m["params"]; ok {
			s.mapValue(params, "", false)
		}
		s.Client.Write(m)
		return
	}
	if err := obj(m["error"]); text(err["message"]) == "context canceled" || text(err["message"]) == "context cancelled" {
		err["code"] = -32800
	}
	req := s.Requests[idKey(m["id"])]
	delete(s.Requests, idKey(m["id"]))
	if req.Outputs != nil {
		current := s.Outputs
		s.Outputs = req.Outputs
		defer func() { s.Outputs = current }()
	}
	if req.Method == "initialize" {
		caps := obj(obj(m["result"])["capabilities"])
		caps["documentFormattingProvider"] = true
		if provider := obj(caps["semanticTokensProvider"]); len(provider) > 0 {
			if full, ok := provider["full"].(map[string]any); ok {
				full["delta"] = false
			}
		}
	}
	if result, ok := m["result"]; ok {
		s.recordResolveURIs(result, req.URI)
		s.prepareImportEdits(result, s.generatedURI(req.URI))
		if strings.HasPrefix(req.Method, "textDocument/semanticTokens") {
			s.mapSemanticTokens(obj(result), s.output(req.URI))
		} else {
			s.mapValue(result, s.generatedURI(req.URI), false)
		}
		if req.Method == "textDocument/documentSymbol" {
			s.mapDocumentSymbols(result, s.output(req.URI))
		}
		if req.Method == "textDocument/completion" {
			m["result"] = mergeCompletion(result, req.Completion)
			if req.Completion != nil && len(req.Completion.Items) > 0 {
				delete(m, "error")
			}
		}
	}
	if req.Method == "textDocument/completion" && m["result"] == nil && req.Completion != nil && len(req.Completion.Items) > 0 {
		m["result"] = mergeCompletion(nil, req.Completion)
		delete(m, "error")
	}
	if unsafeEdits(m["result"]) {
		delete(m, "result")
		m["error"] = map[string]any{"code": -32602, "message": "This edit crosses generated Goo control flow. Apply the change to the Goo source directly."}
	}
	s.Client.Write(m)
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
func (s *Server) mapValue(value any, uri string, editing bool) {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			s.mapValue(child, uri, editing)
		}
	case map[string]any:
		origin := s.output(uri)
		if v["gooSourceEdit"] == true {
			delete(v, "gooSourceEdit")
			return
		}
		for _, key := range []string{"uri", "targetUri"} {
			if u := text(v[key]); u != "" {
				uri = u
				if out := s.output(u); out != nil && s.generatedOutput(u) != nil {
					v[key] = URI(out.Name)
				} else if runtimeURI(u) {
					v[key] = builtinURI
				}
			}
		}
		if doc, ok := v["textDocument"]; ok {
			u := text(obj(doc)["uri"])
			if u != "" {
				uri = u
				if out := s.generatedOutput(u); out != nil {
					obj(doc)["uri"] = URI(out.Name)
					if version, ok := s.sourceVersion(out.Name); ok {
						obj(doc)["version"] = version
					}
				}
			}
		}
		out := s.output(uri)
		if _, edit := v["newText"]; edit && out != nil {
			if r, ok := v["range"]; ok && !editablePublicRange(out, decodeRange(r)) {
				v["gooUnsafeEdit"] = true
				return
			}
		}
		for key, child := range v {
			switch key {
			case "range", "selectionRange", "targetRange", "targetSelectionRange", "insert", "replace":
				if out != nil {
					v[key] = out.Map.OriginalRange(decodeRange(child))
				} else if runtimeURI(uri) {
					r := decodeRange(child)
					r.Start.Line = max(0, r.Start.Line-1)
					r.End.Line = max(0, r.End.Line-1)
					v[key] = r
				}
			case "originSelectionRange":
				if origin != nil {
					v[key] = origin.Map.OriginalRange(decodeRange(child))
				}
			case "changes":
				// Collect the rewrites first: renaming keys while ranging
				// over the map can visit the new key in the same pass and
				// map the edits a second time.
				type rename struct{ from, to string }
				var renames []rename
				for u, edits := range obj(child) {
					s.mapValue(edits, u, true)
					if o := s.generatedOutput(u); o != nil {
						renames = append(renames, rename{u, URI(o.Name)})
					}
				}
				for _, r := range renames {
					obj(child)[r.to] = obj(child)[r.from]
					delete(obj(child), r.from)
				}
			case "name", "label", "filterText", "insertText", "newText", "detail", "value", "placeholder", "message":
				if str, ok := child.(string); ok && out != nil {
					v[key] = s.originalNames(str)
				}
			case "uri", "targetUri":
			default:
				s.mapValue(child, uri, editing)
			}
		}
	}
}
