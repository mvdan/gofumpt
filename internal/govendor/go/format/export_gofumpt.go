package format

import (
	"go/ast"
	"go/token"
)

// Format is format with the config of this package, exported for gofumpt.
func Format(fset *token.FileSet, file *ast.File, sourceAdj func(src []byte, indent int) []byte, indentAdj int, src []byte) ([]byte, error) {
	return format(fset, file, sourceAdj, indentAdj, src, config)
}
