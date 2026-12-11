package main

import (
	"fmt"
	"goo/internal/compiler"
	"goo/internal/lsp"
	"goo/internal/project"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() { os.Exit(run(os.Args[1:])) }
func run(args []string) int {
	if len(args) == 0 {
		fmt.Println("goo: Go with named arguments, Json, trailing blocks, pub, catch/yield and ?\nUsage: goo <run|build|test|check|gen> [Go arguments]")
		return 0
	}
	command := args[0]
	if command == "lsp" {
		if err := lsp.New(os.Stdout).Serve(os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if command == "fmt" {
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: goo fmt file.goo ...")
			return 2
		}
		for _, name := range args[1:] {
			data, err := os.ReadFile(name)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			out, err := compiler.Format(string(data))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			if err = os.WriteFile(name, []byte(out), 0644); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		return 0
	}
	if command == "version" {
		fmt.Println("goo 0.2.2 (Go 1.27)")
		return 0
	}
	switch command {
	case "run", "build", "test", "check", "gen":
	default:
		fmt.Fprintln(os.Stderr, "unknown goo command:", command)
		return 2
	}
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	p, err := project.Open(dir, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	result, err := p.Compile()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(result.Errors) > 0 {
		seen := map[string]bool{}
		for _, e := range result.Errors {
			if !seen[e.Error()] {
				fmt.Fprintln(os.Stderr, e)
				seen[e.Error()] = true
			}
		}
		return 1
	}
	overlay, err := p.Overlay(result)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if command == "check" || command == "gen" {
		fmt.Printf("goo: %d source file(s) checked\n", len(result.Files))
		return 0
	}
	rest := commandArgs(command, args[1:])
	if len(rest) == 0 {
		rest = []string{"."}
	}
	if command == "test" {
		// go test runs vet, and vet chdirs into each package's
		// directory. The JSON runtime package only exists in the
		// overlay, so its directory must exist on disk for the
		// duration of the test; remove it afterwards when we created
		// it and it is still empty (os.Remove only succeeds then).
		runtimeDir := filepath.Join(p.Root, "internal", "gooruntime")
		if _, err := os.Stat(runtimeDir); os.IsNotExist(err) {
			if err := os.MkdirAll(runtimeDir, 0755); err == nil {
				defer os.Remove(filepath.Join(p.Root, "internal"))
				defer os.Remove(runtimeDir)
			}
		}
	}
	cmd := exec.Command("go", append([]string{command, "-overlay", overlay}, rest...)...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err = cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// Preserve program arguments and values of Go tool flags verbatim.
func commandArgs(command string, args []string) []string {
	out := append([]string(nil), args...)
	values := map[string]bool{}
	for _, name := range strings.Fields("C o p covermode coverpkg asmflags buildmode buildvcs compiler gccgoflags gcflags instalsuffix installsuffix ldflags mod modfile overlay pgo pkgdir tags toolexec exec vet timeout run skip bench benchtime count cpu parallel shuffle fuzz fuzztime fuzzminimizetime coverprofile cpuprofile memprofile memprofilerate blockprofile blockprofilerate mutexprofile mutexprofilefraction trace outputdir list") {
		values["-"+name] = true
	}
	fileList := false
	for i := 0; i < len(out); i++ {
		arg := out[i]
		if arg == "-args" || arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "-") {
			if values[arg] {
				i++
			}
			continue
		}
		source := strings.HasSuffix(arg, ".goo") || strings.HasSuffix(arg, ".go")
		if command == "run" {
			if !source {
				break
			}
			fileList = true
		}
		if strings.HasSuffix(arg, ".goo") {
			out[i] = compiler.GeneratedName(arg)
		}
		if fileList && (i+1 == len(out) || !strings.HasSuffix(out[i+1], ".goo") && !strings.HasSuffix(out[i+1], ".go")) {
			break
		}
	}
	return out
}
