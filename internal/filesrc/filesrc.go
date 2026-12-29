// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

// Package filesrc holds the parts of the format package which the rest of the
// module needs, such as formatting with the source, without adding to its API.
package filesrc

import (
	"go/ast"
	"go/token"
)

// File is [mvdan.cc/gofumpt/format.File] with the file's source.
// opts must be a format.Options.
var File func(fset *token.FileSet, file *ast.File, src []byte, opts any)

// Source is [mvdan.cc/gofumpt/format.Source], also returning the changes
// which the rules made to src. opts must be a format.Options.
var Source func(src []byte, opts any) ([]byte, []Change, error)

// A Change is one change which a rule made to the source.
type Change struct {
	// Rule describes the rule, like its title in the README.
	Rule string
	// Spans is where the source changed. Changing only part of it may give
	// invalid syntax, or formatting which the rule would not leave as it is.
	Spans []Span
}

// A Span is the source between two byte offsets.
type Span struct{ Start, End int }
