package initcfg

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestLayeringImports pins the package boundary: initcfg and the guest entry
// point are shared with or built for paddock-init, whose production code must
// never link the host staging or the botfiles resolver. Test files are exempt;
// pinit's tests build init configs through runstage.
func TestLayeringImports(t *testing.T) {
	forbidden := []string{
		"github.com/sdougbrown/paddock/internal/runstage",
		"github.com/sdougbrown/botfiles",
	}
	for _, dir := range []string{".", filepath.Join("..", "guest", "pinit")} {
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == 0 {
			t.Fatalf("no Go files under %s", dir)
		}
		fset := token.NewFileSet()
		for _, path := range matches {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, spec := range f.Imports {
				imp, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					t.Fatal(err)
				}
				for _, bad := range forbidden {
					if imp == bad || strings.HasPrefix(imp, bad+"/") {
						t.Errorf("%s imports %s", path, imp)
					}
				}
			}
		}
	}
}
