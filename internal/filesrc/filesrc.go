// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

// Package filesrc lets the gofumpt command pass the source to the format
// package without adding to its API.
package filesrc

import (
	"go/ast"
	"go/token"
)

// File is [mvdan.cc/gofumpt/format.File] with the file's source.
// opts must be a format.Options.
var File func(fset *token.FileSet, file *ast.File, src []byte, opts any)
