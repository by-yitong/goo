// Package project compiles source projects using external build overlays.
package project

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/mod/modfile"
	"goo/internal/compiler"
	jsonrt "goo/internal/jsonrt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

type Project struct {
	Root, Module string
	Inputs       []compiler.Input
	RuntimePath  string
	Documents    map[string]string
	// NativeCheck selects the direct go/types entry point
	// (Engine.AnalyzeNative) instead of packages.Load. The LSP sets it
	// in native-backend mode; the CLI never sets it and keeps the
	// packages.Load entry point.
	NativeCheck bool
	// SkipPrune lets a long-lived LSP skip the whole-tree sweep for stale
	// generated files after the first pass; the LSP never writes them.
	SkipPrune bool
	// Loader is a reusable PackageLoader owned by a long-lived caller
	// (the LSP server). Its caches (checked external packages, `go
	// list` resolutions, directory scans) survive across CompileContext
	// calls, so external packages are type-checked once per server,
	// not once per analysis. Nil means CompileContext builds a fresh
	// loader per call (the CLI behaviour).
	Loader *compiler.PackageLoader
}

func Open(dir string, documents map[string]string) (*Project, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if st, e := os.Stat(abs); e == nil && !st.IsDir() {
		abs = filepath.Dir(abs)
	}
	for {
		if _, err = os.Stat(filepath.Join(abs, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return nil, errors.New("no go.mod found; initialize a Go module first with go mod init")
		}
		abs = parent
	}
	data, err := os.ReadFile(filepath.Join(abs, "go.mod"))
	if err != nil {
		return nil, err
	}
	normalized := map[string]string{}
	for name, source := range documents {
		normalized[pathKey(name)] = source
	}
	p := &Project{Root: abs, Module: modfile.ModulePath(data), Documents: documents}
	p.RuntimePath = p.Module + "/internal/gooruntime"
	err = filepath.WalkDir(abs, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name != abs && (d.Name() == ".git" || d.Name() == ".goo" || d.Name() == "node_modules" || d.Name() == "vendor") {
				return filepath.SkipDir
			}
			if name != abs {
				if _, err := os.Stat(filepath.Join(name, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(name, ".goo") {
			return nil
		}
		// Open documents already carry the content; do not re-read them.
		var source string
		if v, ok := normalized[pathKey(name)]; ok {
			source = v
		} else {
			b, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			source = string(b)
		}
		rel, _ := filepath.Rel(abs, filepath.Dir(name))
		pkg := p.Module
		if rel != "." {
			pkg += "/" + filepath.ToSlash(rel)
		}
		p.Inputs = append(p.Inputs, compiler.Input{Name: name, Source: source, PackagePath: pkg})
		return nil
	})
	seen := map[string]bool{}
	for _, in := range p.Inputs {
		seen[pathKey(in.Name)] = true
	}
	for name, source := range documents {
		name = filepath.Clean(name)
		if seen[pathKey(name)] || !strings.HasSuffix(name, ".goo") {
			continue
		}
		rel, er := filepath.Rel(abs, name)
		if er != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		pkg := p.Module
		if folder := filepath.Dir(rel); folder != "." {
			pkg += "/" + filepath.ToSlash(folder)
		}
		p.Inputs = append(p.Inputs, compiler.Input{Name: name, Source: source, PackagePath: pkg})
	}
	sort.Slice(p.Inputs, func(i, j int) bool { return p.Inputs[i].Name < p.Inputs[j].Name })
	return p, err
}
func (p *Project) Compile() (*compiler.Result, error) {
	return p.CompileContext(context.Background())
}

func (p *Project) CompileContext(ctx context.Context) (*compiler.Result, error) {
	if !p.SkipPrune {
		if err := p.prune(); err != nil {
			return nil, err
		}
	}
	overlay := map[string][]byte{}
	if len(p.Inputs) > 0 {
		overlay[filepath.Join(p.Root, "internal", "gooruntime", "goo_runtime_gen.go")] = []byte(compiler.Header + jsonrt.Source)
	}
	for name, source := range p.Documents {
		if strings.HasSuffix(name, ".go") {
			overlay[name] = []byte(source)
		}
	}
	for _, in := range p.Inputs {
		if err := rejectCollision(compiler.GeneratedName(in.Name)); err != nil {
			return nil, err
		}
	}
	if len(p.Inputs) > 0 {
		if err := rejectCollision(filepath.Join(p.Root, "internal", "gooruntime", "goo_runtime_gen.go")); err != nil {
			return nil, err
		}
	}
	engine := compiler.New(p.RuntimePath, p.Inputs)
	if p.NativeCheck {
		if p.Loader != nil {
			// Per-round overlay (open documents, generated runtime)
			// goes in; the loader's caches stay warm.
			p.Loader.SetOverlay(overlay)
			return engine.AnalyzeNativeWithLoader(ctx, p.Loader)
		}
		return engine.AnalyzeNative(ctx, p.Root, overlay)
	}
	return engine.AnalyzeContext(ctx, p.Root, overlay)
}

// Overlay writes backing files and a Go overlay manifest to the system cache.
// Keys are virtual paths only: no generated source is created inside the project.
func (p *Project) Overlay(result *compiler.Result) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	cache = filepath.Join(cache, "goo", "overlays")
	if err = os.MkdirAll(cache, 0755); err != nil {
		return "", err
	}
	replace := map[string]string{}
	put := func(name, source string) error {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
		backing := filepath.Join(cache, hash+".go")
		if err := cacheWrite(backing, []byte(source)); err != nil {
			return err
		}
		replace[name] = backing
		return nil
	}
	if len(p.Inputs) > 0 {
		if err = put(filepath.Join(p.Root, "internal", "gooruntime", "goo_runtime_gen.go"), compiler.Header+jsonrt.Source); err != nil {
			return "", err
		}
	}
	for name, out := range result.Files {
		if err = put(name, out.Generated); err != nil {
			return "", err
		}
	}
	for name, source := range p.Documents {
		if strings.HasSuffix(name, ".go") {
			if err = put(name, source); err != nil {
				return "", err
			}
		}
	}
	data, err := json.Marshal(struct{ Replace map[string]string }{replace})
	if err != nil {
		return "", err
	}
	manifest := filepath.Join(cache, fmt.Sprintf("%x.json", sha256.Sum256(data)))
	return manifest, cacheWrite(manifest, data)
}

func cacheWrite(name string, data []byte) error {
	if old, err := os.ReadFile(name); err == nil && string(old) == string(data) {
		return nil
	}
	// Atomic publication also permits concurrent CLI and editor processes.
	f, err := os.CreateTemp(filepath.Dir(name), ".goo-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, name); err != nil {
		if old, e := os.ReadFile(name); e == nil && string(old) == string(data) {
			return nil
		}
		return err
	}
	return nil
}
func ManagedWrite(name, source string) error {
	if old, err := os.ReadFile(name); err == nil {
		if !strings.HasPrefix(string(old), compiler.Header) {
			return fmt.Errorf("refusing to overwrite user file %s", name)
		}
		if string(old) == source {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		return err
	}
	return os.WriteFile(name, []byte(source), 0644)
}

// Write prepares external cached artifacts for callers that only need materialization.
func (p *Project) Write(result *compiler.Result) error { _, err := p.Overlay(result); return err }

// Remove only artifacts identified by Goo's generated header from old versions.
func (p *Project) prune() error {
	runtimeFile := filepath.Join(p.Root, "internal", "gooruntime", "goo_runtime_gen.go")
	removedRuntime := false
	err := filepath.WalkDir(p.Root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name != p.Root {
				switch d.Name() {
				case ".git", ".goo", "node_modules", "vendor":
					return filepath.SkipDir
				}
				if _, e := os.Stat(filepath.Join(name, "go.mod")); e == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(name, "_goo_gen.go") && !strings.HasSuffix(name, "_goo_gen_test.go") && name != filepath.Join(p.Root, "internal", "gooruntime", "goo_runtime_gen.go") {
			return nil
		}
		b, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if strings.HasPrefix(string(b), compiler.Header) {
			if name == runtimeFile {
				removedRuntime = true
			}
			return os.Remove(name)
		}
		return nil
	})
	if err == nil && removedRuntime {
		// Remove empty legacy directories only; os.Remove never removes contents.
		os.Remove(filepath.Dir(runtimeFile))
		os.Remove(filepath.Dir(filepath.Dir(runtimeFile)))
	}
	return err
}

func pathKey(name string) string {
	name = filepath.Clean(name)
	if runtime.GOOS == "windows" {
		return strings.ToLower(name)
	}
	return name
}
func rejectCollision(name string) error {
	if _, err := os.Stat(name); err == nil {
		return fmt.Errorf("internal build path conflicts with user file %s", name)
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}
