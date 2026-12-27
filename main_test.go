// Copyright (c) 2019, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package main

import (
	"flag"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/rogpeppe/go-internal/gotooltest"
	"github.com/rogpeppe/go-internal/testscript"
)

func TestMain(m *testing.M) {
	testscript.Main(m, map[string]func(){
		"gofumpt": main,
	})
}

var update = flag.Bool("u", false, "update testscript output files")

func TestScript(t *testing.T) {
	t.Parallel()

	modCache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	qt.Assert(t, qt.IsNil(err))
	modDir, err := os.Getwd()
	qt.Assert(t, qt.IsNil(err))

	p := testscript.Params{
		Dir:                 filepath.Join("testdata", "script"),
		UpdateScripts:       *update,
		RequireExplicitExec: true,
		Setup: func(env *testscript.Env) error {
			env.Setenv("GOMODCACHE", strings.TrimSpace(string(modCache)))
			env.Setenv("GOMOD_DIR", modDir)
			return nil
		},
	}
	err = gotooltest.Setup(&p)
	qt.Assert(t, qt.IsNil(err))
	testscript.Run(t, p)
}

func TestReadFileOpenError(t *testing.T) {
	// Not parallel, as fdSem is global.
	_, err := readFile(filepath.Join(t.TempDir(), "missing.go"), nil, nil)
	qt.Assert(t, qt.ErrorIs(err, fs.ErrNotExist))
	qt.Assert(t, qt.Equals(len(fdSem), 0))
}

func TestExitCodeErrorThenDiff(t *testing.T) {
	t.Parallel()

	s := newSequencer(1, io.Discard, io.Discard)
	s.AddReport(fs.ErrNotExist)
	s.AddReport(errFormattingDiffers)
	qt.Assert(t, qt.Equals(s.GetExitCode(), 2))
}
