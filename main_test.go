// Copyright (c) 2019, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package main

import (
	"encoding/json"
	"flag"
	"io"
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

func TestOutputErrors(t *testing.T) {
	// Not parallel: processFile reads the command-line flags.
	oldList, oldDiff := *list, *doDiff
	defer func() { *list, *doDiff = oldList, oldDiff }()
	for _, flag := range []string{"-l", "-d"} {
		t.Run(flag, func(t *testing.T) {
			*list, *doDiff = flag == "-l", flag == "-d"
			reader, writer := io.Pipe()
			reader.Close()
			defer writer.Close()
			r := &reporter{state: &reporterState{out: writer}}
			err := processFile("input.go", nil, strings.NewReader("package p"), r, true)
			qt.Assert(t, qt.ErrorIs(err, io.ErrClosedPipe))
		})
	}
}

func TestDiffAfterError(t *testing.T) {
	s := newSequencer(1, io.Discard, io.Discard)
	s.AddReport(io.ErrClosedPipe)
	s.AddReport(errFormattingDiffers)
	qt.Assert(t, qt.Equals(s.GetExitCode(), 2))
}

var update = flag.Bool("u", false, "update testscript output files")

func TestScript(t *testing.T) {
	t.Parallel()

	var goEnv struct {
		GOCACHE    string
		GOMODCACHE string
		GOMOD      string
	}
	out, err := exec.Command("go", "env", "-json").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &goEnv); err != nil {
		t.Fatal(err)
	}

	p := testscript.Params{
		Dir:                 filepath.Join("testdata", "script"),
		UpdateScripts:       *update,
		RequireExplicitExec: true,
		Setup: func(env *testscript.Env) error {
			env.Setenv("GOCACHE", goEnv.GOCACHE)
			env.Setenv("GOMODCACHE", goEnv.GOMODCACHE)
			env.Setenv("GOMOD_DIR", filepath.Dir(goEnv.GOMOD))
			return nil
		},
	}
	err = gotooltest.Setup(&p)
	qt.Assert(t, qt.IsNil(err))
	testscript.Run(t, p)
}
