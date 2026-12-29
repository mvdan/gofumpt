// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package analyzer_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"

	"mvdan.cc/gofumpt/format"
	gofmt "mvdan.cc/gofumpt/internal/govendor/go/format"
)

// FuzzFixes checks what TestFixes does, that each suggested fix can be applied
// alone, on arbitrary source. FuzzFormat covers the formatting itself,
// so any source which is not formatted in a stable way is skipped here.
func FuzzFixes(f *testing.F) {
	for _, file := range goFiles(f) {
		f.Logf("adding %s from %s", file.name, file.script)
		f.Add(string(file.data), false)
		f.Add(string(file.data), true) // -extra
	}

	f.Fuzz(func(t *testing.T, src string, extraRules bool) {
		opts := format.Options{LangVersion: "go1.18", ModulePath: "this.org/mod"}
		if extraRules {
			opts.Extra = allExtra
		}
		// See FuzzFormat.
		src = strings.ReplaceAll(src, "\f", " ")

		orig, ok := gofmtSource([]byte(src))
		if !ok {
			t.Skip("the analyzer does not check this source")
		}
		want, err := format.Source(orig, opts)
		qt.Assert(t, qt.IsNil(err))
		if again, err := format.Source(want, opts); err != nil || !bytes.Equal(again, want) {
			t.Skip("gofumpt output is invalid or unstable")
		}
		if again, err := gofmt.Source(want); err != nil || !bytes.Equal(again, want) {
			t.Skip("gofmt changes gofumpt's output")
		}
		testFixes(t, orig, opts)
	})
}
