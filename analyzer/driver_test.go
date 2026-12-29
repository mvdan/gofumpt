// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package analyzer_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"
	"golang.org/x/tools/go/analysis/unitchecker"

	"mvdan.cc/gofumpt/analyzer"
)

func TestMain(m *testing.M) {
	if os.Getenv("GOFUMPT_TEST_VETTOOL") == "true" {
		unitchecker.Main(analyzer.Analyzer)
	}
	os.Exit(m.Run())
}

// TestGoVet runs the analyzer via "go vet -vettool", which analyzes one
// package per process and only allows booleans for boolean flags.
func TestGoVet(t *testing.T) {
	exe, err := os.Executable()
	qt.Assert(t, qt.IsNil(err))
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":  "module mycorp/mod\n\ngo 1.21\n",
		"a.go":    "package a\n\nvar _ = 0755\n\nfunc _(a int, b int) {}\n",
		"tool.go": "//go:build ignore\n\npackage main\n\nfunc main() {\n\n\tprintln()\n}\n",
		"_tmp.go": "package a\nfunc  _( {}\n", // ignored by the go tool
	} {
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, name), []byte(src), 0o666)))
	}
	cmd := exec.Command("go", "vet", "-vettool="+exe, "-gofumpt.extra=group_params", "./...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFUMPT_TEST_VETTOOL=true")
	out, err := cmd.CombinedOutput()
	qt.Check(t, qt.IsNotNil(err))
	qt.Assert(t, qt.Equals(string(out), `a.go:3:10: octal integer literals should use the 0o prefix
a.go:5:9: adjacent parameters with the same type should be grouped together
tool.go:6:1: no empty lines at the start or end of a block
`))
}
