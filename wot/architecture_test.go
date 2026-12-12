package wot

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestAdapterImportBoundary(t *testing.T) {
	const module = "github.com/lsongdev/mihome-go/"
	for _, dir := range []string{".", "../api", "../mihome", "../camera", "../store", "../web"} {
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, imp := range file.Imports {
				name, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					return err
				}
				if dir == "." && strings.HasPrefix(name, module) && name != module+"api" && name != module+"mihome" {
					t.Errorf("%s imports package %s outside the adapter's source boundaries", path, name)
				}
				if dir != "." && (name == module+"wot" || strings.HasPrefix(name, module+"wot/") || name == "github.com/lsongdev/wot-go" || strings.HasPrefix(name, "github.com/lsongdev/wot-go/")) {
					t.Errorf("%s imports WoT package %s from below the adapter", path, name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
