// Copyright (c) 2021, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package format_test

import (
	"os"
	"testing"

	"github.com/go-quicktest/qt"

	"mvdan.cc/gofumpt/format"
)

func BenchmarkSource(b *testing.B) {
	for _, path := range []string{"../doc.go", "format_test.go", "format.go", "../gofmt.go"} {
		b.Run(path, func(b *testing.B) {
			src, err := os.ReadFile(path)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(src)))
			for b.Loop() {
				if _, err := format.Source(src, format.Options{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestSourceIncludesSimplify(t *testing.T) {
	t.Parallel()

	in := []byte(`
package p

var ()

func f() {
	for _ = range v {
	}
}
`[1:])
	want := []byte(`
package p

func f() {
	for range v {
	}
}
`[1:])
	got, err := format.Source(in, format.Options{})
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(string(got), string(want)))
}

func TestSourceSortsImportsFirst(t *testing.T) {
	t.Parallel()

	// The rules never move a commented import, so the std import is only at
	// the top if the imports are sorted before the rules, as the CLI does.
	in := []byte(`
package p

import (
	"zz.dev/q"
	"go/ast" // c
)
`[1:])
	want := []byte(`
package p

import (
	"go/ast" // c

	"zz.dev/q"
)
`[1:])
	got, err := format.Source(in, format.Options{})
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(string(got), string(want)))
}

func TestSourcePrinterMode(t *testing.T) {
	t.Parallel()

	in := []byte("package p\nimport (\"os\"; \"fmt\")\nfunc f(){fmt.Fprint(os.Stdout, 0XFF)}\n")
	want := `package p

import (
	"fmt"
	"os"
)

func f() { fmt.Fprint(os.Stdout, 0xFF) }
`
	got, err := format.Source(in, format.Options{})
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(string(got), want))
}

func TestSourceSplitsTrailingCommas(t *testing.T) {
	t.Parallel()

	// Unlike format.File, format.Source sees the trailing comma.
	in := []byte(`
package p

var _ = f(a, b,)
`[1:])
	want := []byte(`
package p

var _ = f(
	a,
	b,
)
`[1:])
	got, err := format.Source(in, format.Options{})
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(string(got), string(want)))
}
