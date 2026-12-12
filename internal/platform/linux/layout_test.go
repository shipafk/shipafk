package linux_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
)

func TestF05_A1_allLinuxBlankImportsTheLinuxPackage(t *testing.T) {
	// internal/platform/all is the only importer of the OS packages (S25); on Linux it must
	// pull this package in so cmd/daemon and cmd/cli get the registered service manager.
	file := filepath.Join("..", "all", "all_linux.go")
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("internal/platform/all/all_linux.go: %v", err)
	}
	found := false
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		if strings.HasSuffix(path, "/internal/platform/linux") {
			found = imp.Name != nil && imp.Name.Name == "_"
		}
	}
	if !found {
		t.Error("all_linux.go does not blank-import internal/platform/linux")
	}
	if f.Name.Name != "all" {
		t.Errorf("all_linux.go is in package %q, want all", f.Name.Name)
	}
}

func TestF05_A1_noTrackedGoldenContainsTheSlug(t *testing.T) {
	// Goldens are built at run time from the brand constants (F-01 AC4): any data file
	// kept beside this package must be free of the product name and slug.
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, ".go") {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		low := strings.ToLower(string(b))
		for _, w := range []string{brand.Slug, brand.Name} {
			if strings.Contains(low, strings.ToLower(w)) {
				t.Errorf("%s contains the product name %q: build the expected text at run time", path, w)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
