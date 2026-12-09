package compiler

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"golang.org/x/tools/go/packages"
	"goo/internal/sourcemap"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

type Output struct {
	Name, Generated string
	Map             *sourcemap.Map
	File            *File
}
type Result struct {
	Files  map[string]*Output
	Errors []error
}

func GeneratedName(name string) string {
	base := strings.TrimSuffix(name, ".goo")
	if strings.HasSuffix(base, "_test") {
		return strings.TrimSuffix(base, "_test") + "_goo_gen_test.go"
	}
	return base + "_goo_gen.go"
}
func (e *Engine) Analyze(dir string) (*Result, error) {
	return e.AnalyzeOverlay(dir, nil)
}

func (e *Engine) AnalyzeOverlay(dir string, base map[string][]byte) (*Result, error) {
	return e.AnalyzeContext(context.Background(), dir, base)
}

func (e *Engine) AnalyzeContext(ctx context.Context, dir string, base map[string][]byte) (*Result, error) {
	var final *Result
	previous := ""
	for round := 0; round < 6; round++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e.Round = round
		out := &Result{Files: map[string]*Output{}}
		overlay := map[string][]byte{}
		for name, source := range base {
			overlay[name] = source
		}
		for _, in := range e.Inputs {
			f, err := e.Parse(token.NewFileSet(), in)
			if err != nil {
				out.Errors = append(out.Errors, err)
			}
			if f == nil {
				continue
			}
			f.Lower()
			gen, err := f.Print()
			if err != nil {
				return nil, err
			}
			name := GeneratedName(in.Name)
			overlay[name] = []byte(gen)
			out.Files[name] = &Output{in.Name, gen, f.Map(gen), f}
			out.Errors = append(out.Errors, f.Errors...)
		}
		var mu sync.Mutex
		byAST := map[*ast.File]*File{}
		config := &packages.Config{Context: ctx, Dir: dir, Mode: packages.LoadSyntax, Overlay: overlay, Tests: true}
		config.ParseFile = func(fset *token.FileSet, name string, src []byte) (*ast.File, error) {
			var in Input
			found := false
			for _, candidate := range e.Inputs {
				if strings.EqualFold(filepath.Clean(GeneratedName(candidate.Name)), filepath.Clean(name)) {
					in = candidate
					found = true
					break
				}
			}
			if !found {
				rel, er := filepath.Rel(dir, name)
				if er != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
				}
				in = Input{Name: name, Source: string(src)}
				f, err := e.Parse(fset, in)
				if f == nil {
					return nil, err
				}
				mu.Lock()
				byAST[f.AST] = f
				mu.Unlock()
				return f.AST, err
			}
			f, err := e.Parse(fset, in)
			if f == nil {
				return nil, err
			}
			f.Lower()
			mu.Lock()
			byAST[f.AST] = f
			mu.Unlock()
			return f.AST, err
		}
		pkgs, err := packages.Load(config, "./...")
		if err != nil {
			return nil, err
		}
		nextTypes := map[string]types.Type{}
		nextObjects := map[string]types.Object{}
		nextSigs := map[string]*Signature{}
		for _, pkg := range pkgs {
			if pkg.Types != nil {
				e.Imported[pkg.PkgPath] = pkg.Types
			}
			for path, p := range pkg.Imports {
				if p.Types != nil {
					e.Imported[path] = p.Types
				}
			}
			for _, a := range pkg.Syntax {
				f := byAST[a]
				if f == nil {
					continue
				}
				info := pkg.TypesInfo
				f.Info = info
				f.Package = pkg.Types
				if strings.HasSuffix(f.Name, ".go") {
					f.PackagePath = pkg.PkgPath
				}
				if strings.HasSuffix(f.Name, ".go") {
					e.CheckedFiles[filepath.Clean(f.Name)] = f
				}
				if printed := out.Files[GeneratedName(f.Name)]; printed != nil {
					f.Info = info
					f.Package = pkg.Types
					printed.File = f
				}
				if info == nil {
					continue
				}
				for field, value := range f.Ext.Named {
					if value == nil {
						continue
					}
					var b bytes.Buffer
					printer.Fprint(&b, f.Fset, value)
					tv, err := types.Eval(f.Fset, pkg.Types, field.Pos(), b.String())
					if err == nil && tv.Value != nil {
						e.Defaults[f.exprKey(value)] = constantSource(tv.Value)
					}
				}
				for _, x := range f.Original {
					if t := info.TypeOf(x); t != nil {
						nextTypes[f.exprKey(x)] = t
					}
					if id, ok := x.(*ast.Ident); ok {
						obj := info.ObjectOf(id)
						if obj != nil {
							nextObjects[f.key(id.Pos())] = obj
						}
					}
					if c, ok := x.(*ast.CallExpr); ok {
						var sig *types.Signature
						if t := instantiatedType(info, c.Fun); t != nil {
							sig, _ = t.(*types.Signature)
						}
						if sig != nil {
							model := &Signature{Results: sig.Results(), Variadic: sig.Variadic(), TypeParams: sig.TypeParams()}
							for v := range sig.Params().Variables() {
								model.Params = append(model.Params, Param{Name: v.Name(), Type: v.Type()})
							}
							nextSigs[f.exprKey(c)] = model
							nextTypes[f.exprKey(c.Fun)] = sig
						}
					}
				}
				for key, x := range f.Captures {
					if t := info.TypeOf(x); t != nil {
						nextTypes[key] = t
					}
				}
			}
		}
		e.Types = nextTypes
		e.Objects = nextObjects
		e.Signatures = nextSigs
		// Final Go type errors are collected only after inference reaches a fixed point.
		fingerprint := ""
		names := make([]string, 0, len(out.Files))
		for name := range out.Files {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fingerprint += name + out.Files[name].Generated
		}
		stable := round >= 1 && fingerprint == previous
		previous = fingerprint
		if round == 5 || stable {
			for _, pkg := range pkgs {
				for _, er := range pkg.Errors {
					out.Errors = append(out.Errors, fmt.Errorf("%s", er))
				}
			}
		}
		final = out
		if stable {
			break
		}
	}
	// Validate default expressions in declaration scope, never at the caller.
	for _, function := range e.Functions {
		for _, field := range function.Decl.Type.Params.List {
			value, named := function.File.Ext.Named[field]
			if !named || value == nil {
				continue
			}
			if id, ok := value.(*ast.Ident); ok && id.Name == "nil" {
				continue
			}
			if e.Defaults[function.File.exprKey(value)] == "" {
				final.Errors = append(final.Errors, fmt.Errorf("%s: default value must be a constant expression or nil", function.File.Fset.Position(value.Pos())))
			}
		}
	}
	return final, nil
}
func constantExpr(x ast.Expr, f *File, e *Engine) bool {
	switch x := x.(type) {
	case *ast.BasicLit:
		return constant.MakeFromLiteral(x.Value, x.Kind, 0).Kind() != constant.Unknown
	case *ast.Ident:
		if x.Name == "true" || x.Name == "false" {
			return true
		}
		for _, in := range e.Inputs {
			if in.PackagePath == f.PackagePath {
				a, _ := parser.ParseFile(token.NewFileSet(), in.Name, in.Source, parser.SkipObjectResolution)
				if a != nil {
					for _, d := range a.Decls {
						if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.CONST {
							for _, s := range g.Specs {
								for _, n := range s.(*ast.ValueSpec).Names {
									if n.Name == x.Name {
										return true
									}
								}
							}
						}
					}
				}
			}
		}
	case *ast.UnaryExpr:
		return constantExpr(x.X, f, e)
	case *ast.BinaryExpr:
		return constantExpr(x.X, f, e) && constantExpr(x.Y, f, e)
	case *ast.ParenExpr:
		return constantExpr(x.X, f, e)
	}
	return false
}

func instantiatedType(info *types.Info, x ast.Expr) types.Type {
	if id, ok := x.(*ast.Ident); ok {
		if instance, yes := info.Instances[id]; yes {
			return instance.Type
		}
	}
	if sel, ok := x.(*ast.SelectorExpr); ok {
		if instance, yes := info.Instances[sel.Sel]; yes {
			return instance.Type
		}
	}
	return info.TypeOf(x)
}
func constantSource(v constant.Value) string {
	switch v.Kind() {
	case constant.Float:
		s := v.ExactString()
		if parts := strings.Split(s, "/"); len(parts) == 2 {
			return "(" + parts[0] + ".0/" + parts[1] + ".0)"
		}
		return s + ".0"
	case constant.Complex:
		return "(" + constantSource(constant.Real(v)) + "+(" + constantSource(constant.Imag(v)) + " * 1i))"
	}
	return v.ExactString()
}
