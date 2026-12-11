package lsp

// Dependency import completion: packages from the module's required
// dependencies, indexed by walking the module cache (the way gopls
// indexes it), so import completion offers third-party packages that
// are not imported yet. Only downloaded modules contribute; nothing
// here touches the network.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// depImportNames returns dependency package import paths mapped to
// package names for the server's module root, cached until go.mod
// changes. No go.mod, no requires, or no module cache means empty.
func (s *Server) depImportNames() map[string]string {
	if s.Root == "" {
		return nil
	}
	modPath := filepath.Join(s.Root, "go.mod")
	info, err := os.Stat(modPath)
	if err != nil {
		return nil
	}
	if s.depImports != nil && s.depRoot == s.Root && s.depModTime.Equal(info.ModTime()) {
		return s.depImports
	}
	names := map[string]string{}
	defer func() {
		s.depImports, s.depRoot, s.depModTime = names, s.Root, info.ModTime()
	}()
	data, err := os.ReadFile(modPath)
	if err != nil {
		return names
	}
	mf, err := modfile.Parse(modPath, data, nil)
	if err != nil || len(mf.Require) == 0 {
		return names
	}
	// Resolve replaces: local path replaces walk that directory under
	// the original module path; version replaces swap module+version.
	type modRef struct{ path, version, dir string }
	mods := map[string]*modRef{}
	for _, req := range mf.Require {
		mods[req.Mod.Path] = &modRef{path: req.Mod.Path, version: req.Mod.Version}
	}
	for _, rep := range mf.Replace {
		ref, ok := mods[rep.Old.Path]
		if !ok {
			continue
		}
		if rep.New.Version == "" {
			// Local path replace.
			dir := rep.New.Path
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(s.Root, dir)
			}
			ref.dir = dir
		} else {
			ref.path, ref.version = rep.New.Path, rep.New.Version
		}
	}
	cache := goModCache()
	for _, ref := range mods {
		dir := ref.dir
		if dir == "" {
			if cache == "" {
				continue
			}
			escaped, err := module.EscapePath(ref.path)
			if err != nil {
				continue
			}
			dir = filepath.Join(cache, filepath.FromSlash(escaped)+"@"+ref.version)
		}
		scanModulePackages(dir, ref.path, names)
	}
	return names
}

// scanModulePackages walks a module directory and records every
// importable package (a directory holding non-test .go files) under
// its import path. Internal packages of the dependency, testdata,
// vendor and dot/underscore directories are skipped: user code cannot
// import them.
func scanModulePackages(root, modulePath string, names map[string]string) {
	_ = filepath.WalkDir(root, func(dir string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			return filepath.SkipDir
		}
		if rel != "." {
			base := d.Name()
			if base == "testdata" || base == "vendor" || base == "internal" ||
				strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
				return filepath.SkipDir
			}
			// A nested module is a different module's packages.
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}
		if name := dirPackageName(dir); name != "" {
			importPath := modulePath
			if rel != "." {
				importPath += "/" + filepath.ToSlash(rel)
			}
			if names[importPath] == "" {
				names[importPath] = name
			}
		}
		return nil
	})
}

// dirPackageName returns the package name declared by the first
// non-test .go file in dir, or "" when the directory holds no Go
// package. Only the package clause is read.
func dirPackageName(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "package ") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					return fields[1]
				}
			}
		}
		return ""
	}
	return ""
}

var cachedGoModCache string
var goModCacheLoaded bool

// goModCache locates the module cache via `go env GOMODCACHE`,
// falling back to ~/go/pkg/mod.
func goModCache() string {
	if goModCacheLoaded {
		return cachedGoModCache
	}
	goModCacheLoaded = true
	if _, err := exec.LookPath("go"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "go", "env", "GOMODCACHE")
		cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err == nil {
			if dir := strings.TrimSpace(stdout.String()); dir != "" {
				cachedGoModCache = dir
				return cachedGoModCache
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		cachedGoModCache = filepath.Join(home, "go", "pkg", "mod")
	}
	return cachedGoModCache
}
