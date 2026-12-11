package lsp

// Document links: import paths link to the package's source (the
// first .goo/.go file in its directory), and URLs in comments link
// to themselves, matching gopls.

import (
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"goo/internal/sourcemap"
)

func init() {
	registerNative("textDocument/documentLink", nativeDocumentLink)
}

var commentURL = regexp.MustCompile(`https?://[^\s<>"')\]]+`)

func nativeDocumentLink(s *Server, m Message) (bool, error) {
	params := obj(m["params"])
	uri := text(obj(params["textDocument"])["uri"])
	f := s.completionFile(uri)
	if f == nil || f.AST == nil || f.Token == nil {
		return false, nil
	}
	links := []any{}

	// Import path links.
	paths := []string{}
	type importSpec struct {
		path       string
		start, end int
	}
	specs := []importSpec{}
	for _, spec := range f.AST.Imports {
		if spec.Path == nil {
			continue
		}
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || path == "" {
			continue
		}
		off, ok := fileOffset(f.Token, spec.Path.Pos())
		if !ok {
			continue
		}
		// Link the path inside the quotes, not the quotes themselves.
		specs = append(specs, importSpec{path, off + 1, off + 1 + len(path)})
		paths = append(paths, path)
	}
	if s.loader != nil && len(paths) > 0 {
		dirs := s.loader.ResolveMany(paths, filepath.Dir(Path(uri)))
		for _, spec := range specs {
			dir := dirs[spec.path]
			if dir == "" {
				continue
			}
			target := packageSourceFile(dir)
			if target == "" {
				continue
			}
			links = append(links, map[string]any{
				"range":  sourcemap.Range{Start: sourcemap.At(f.Source, spec.start), End: sourcemap.At(f.Source, spec.end)},
				"target": URI(target),
			})
		}
	}

	// URLs in comments.
	src := f.Source
	fset := token.NewFileSet()
	tf := fset.AddFile(f.Name, -1, len(src))
	var sc scanner.Scanner
	sc.Init(tf, []byte(src), func(token.Position, string) {}, scanner.ScanComments)
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.COMMENT {
			continue
		}
		off, ok := fileOffset(tf, pos)
		if !ok {
			continue
		}
		for _, loc := range commentURL.FindAllStringIndex(lit, -1) {
			url := strings.TrimRight(lit[loc[0]:loc[1]], ".,;:!?")
			if url == "" {
				continue
			}
			start := off + loc[0]
			links = append(links, map[string]any{
				"range":  sourcemap.Range{Start: sourcemap.At(src, start), End: sourcemap.At(src, start+len(url))},
				"target": url,
			})
		}
	}

	return true, s.replyResult(m, links)
}

// packageSourceFile picks a representative source file in a package
// directory for a document link target: .goo before .go, test files
// last, name order for determinism. "" when the directory has none.
func packageSourceFile(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	names := []string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".goo") || strings.HasSuffix(name, ".go") {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Slice(names, func(i, j int) bool {
		ti, tj := strings.HasSuffix(names[i], "_test.go") || strings.HasSuffix(names[i], "_test.goo"),
			strings.HasSuffix(names[j], "_test.go") || strings.HasSuffix(names[j], "_test.goo")
		if ti != tj {
			return tj
		}
		gi, gj := strings.HasSuffix(names[i], ".goo"), strings.HasSuffix(names[j], ".goo")
		if gi != gj {
			return gi
		}
		return names[i] < names[j]
	})
	return filepath.Join(dir, names[0])
}
