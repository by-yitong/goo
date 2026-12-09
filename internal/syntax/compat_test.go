package parser

import (
	goparser "go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGoCompatibility(t *testing.T) {
	count := 0
	err := filepath.WalkDir(filepath.Join(runtime.GOROOT(), "src"), func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") {
			return nil
		}
		src, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if _, err = goparser.ParseFile(token.NewFileSet(), name, src, goparser.SkipObjectResolution); err != nil {
			return nil
		}
		if _, _, err = Parse(token.NewFileSet(), name, src); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		count++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("parsed %d valid Go standard-library source files", count)
}
