package ctxlog

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"go.viam.com/test"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

const wantMarker = "// want "

func TestAnalyzer(t *testing.T) {
	for _, dir := range []string{"testdata/example"} {
		t.Run(dir, func(t *testing.T) {
			pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax}, "./"+dir)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, packages.PrintErrors(pkgs), test.ShouldEqual, 0)

			graph, err := checker.Analyze([]*analysis.Analyzer{Analyzer}, pkgs, nil)
			test.That(t, err, test.ShouldBeNil)

			reported := []string{}
			for _, action := range graph.Roots {
				test.That(t, action.Err, test.ShouldBeNil)
				for _, diagnostic := range action.Diagnostics {
					position := action.Package.Fset.Position(diagnostic.Pos)
					replacement := strings.TrimSuffix(strings.Fields(diagnostic.Message)[1], ",")
					reported = append(reported, fmt.Sprintf("%s:%d: %s", filepath.Base(position.Filename), position.Line, replacement))
				}
			}
			sort.Strings(reported)

			wanted := []string{}
			sources, err := filepath.Glob(filepath.Join(dir, "*.go"))
			test.That(t, err, test.ShouldBeNil)
			for _, path := range sources {
				source, err := os.ReadFile(path)
				test.That(t, err, test.ShouldBeNil)
				for i, line := range strings.Split(string(source), "\n") {
					if _, want, ok := strings.Cut(line, wantMarker); ok {
						wanted = append(wanted, fmt.Sprintf("%s:%d: %s", filepath.Base(path), i+1, want))
					}
				}
			}
			sort.Strings(wanted)

			test.That(t, reported, test.ShouldResemble, wanted)
		})
	}
}
