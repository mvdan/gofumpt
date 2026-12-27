// Copyright (c) 2019, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

// Package format exposes gofumpt's formatting in an API similar to go/format.
// In general, the APIs are only guaranteed to work well when the input source
// is in canonical gofmt format.
package format

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	goversion "go/version"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/ast/astutil"

	"mvdan.cc/gofumpt/internal/filesrc"
	"mvdan.cc/gofumpt/internal/govendor/go/format"
	"mvdan.cc/gofumpt/internal/govendor/go/printer"
	"mvdan.cc/gofumpt/internal/version"
)

// Options is the set of formatting options which affect gofumpt.
type Options struct {
	// LangVersion is the Go version a piece of code is written in.
	// The version is used to decide whether to apply formatting
	// rules which require new language features.
	// When empty, a default of go1 is assumed.
	// Otherwise, the version must satisfy [go/version.IsValid].
	//
	// When formatting a Go module, LangVersion should typically be
	//
	//     go list -m -f {{.GoVersion}}
	//
	// with a "go" prefix, or the equivalent from `go mod edit -json`.
	LangVersion string

	// ModulePath corresponds to the Go module path which contains the source
	// code being formatted. When formatting a Go module, ModulePath should be
	//
	//     go list -m -f {{.Path}}
	//
	// or the equivalent from `go mod edit -json`.
	//
	// ModulePath is used for formatting decisions like what import paths are
	// considered to be not part of the standard library. When empty, the source
	// is formatted as if it weren't inside a module.
	ModulePath string

	// LocalPrefix is the import path prefix which [Extra.GroupImports] treats
	// as local. It may cover a number of modules, such as those in a
	// repository. When empty, ModulePath is used.
	LocalPrefix string

	// ExtraRules enables the extra formatting rules, such as grouping function
	// parameters with repeated types together, except those being tried out.
	//
	// Deprecated: use [Options.Extra] instead.
	ExtraRules bool

	// Extra allows enabling extra formatting rules which are disabled by default.
	Extra Extra
}

// Extra is the set of extra formatting rules which are available.
//
// As the formatter evolves, we might add or remove boolean fields here.
// Go API users who wish to avoid build errors in such cases
// can use the string API in [Extra.Set].
type Extra struct {
	// TODO: should we have "All" to turn them all on,
	// akin to how the CLI has -extra=true for historical reasons?
	// I lean against it, as it should be a conscious choice to turn on
	// each of these extra rules, and we should be able to add more rules
	// without fear of causing unexpected changes for users.

	// GroupParams groups function parameters with repeated types.
	GroupParams bool

	// ClotheReturns clothes naked returns in functions with named results.
	ClotheReturns bool

	// BalanceCalls places a multi-line call's closing parenthesis on its
	// own line when the opening parenthesis ends a line.
	BalanceCalls bool

	// GroupImports groups imports as the standard library, third party
	// modules, and local imports as per [Options.LocalPrefix], if any.
	// It is being tried out, so it is only enabled by name.
	GroupImports bool
}

func (e *Extra) String() string {
	var active []string
	if e.GroupParams {
		active = append(active, "group_params")
	}
	if e.ClotheReturns {
		active = append(active, "clothe_returns")
	}
	if e.BalanceCalls {
		active = append(active, "balance_calls")
	}
	if e.GroupImports {
		active = append(active, "group_imports")
	}
	return strings.Join(active, ",")
}

func (e *Extra) Set(v string) error {
	if v == "true" {
		// Not GroupImports; see its docs.
		e.GroupParams = true
		e.ClotheReturns = true
		e.BalanceCalls = true
		return nil
	}
	*e = Extra{}
	if v == "false" {
		return nil
	}
	for s := range strings.SplitSeq(v, ",") {
		switch s {
		case "group_params":
			e.GroupParams = true
		case "clothe_returns":
			e.ClotheReturns = true
		case "balance_calls":
			e.BalanceCalls = true
		case "group_imports":
			e.GroupImports = true
		default:
			return fmt.Errorf("unknown rule: %q", s)
		}
	}
	return nil
}

func (e *Extra) IsBoolFlag() bool { return true }

// Source formats src in gofumpt's format, assuming that src holds a valid Go
// source file.
func Source(src []byte, opts Options) ([]byte, error) {
	fset := token.NewFileSet()

	// Ensure our parsed files never start with base 1,
	// to ensure that using token.NoPos+1 will panic.
	fset.AddFile("gofumpt_base.go", 1, 10)

	file, err := parser.ParseFile(fset, "", src, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return nil, err
	}

	fileWithSource(fset, file, src, opts)

	// Not format.Node, which would print and parse again to sort grouped imports.
	var buf bytes.Buffer
	if err := format.Config.Fprint(&buf, fset, file); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// File modifies a file and fset in place to follow gofumpt's format. The
// changes might include manipulating adding or removing newlines in fset,
// modifying the position of nodes, or modifying literal values.
// Unlike [Source], File lacks the source, so it does not split lists with a
// trailing comma.
func File(fset *token.FileSet, file *ast.File, opts Options) {
	fileWithSource(fset, file, nil, opts)
}

func init() {
	filesrc.File = func(fset *token.FileSet, file *ast.File, src []byte, opts any) {
		fileWithSource(fset, file, src, opts.(Options))
	}
}

// fileWithSource is [File] with the file's source, if known.
func fileWithSource(fset *token.FileSet, file *ast.File, src []byte, opts Options) {
	// Sort imports first, as gofmt does; the rules expect them sorted.
	ast.SortImports(fset, file)

	if opts.ExtraRules {
		opts.Extra.Set("true")
	}

	if opts.LangVersion == "" {
		opts.LangVersion = "go1"
	} else {
		lang := goversion.Lang(opts.LangVersion)
		if lang == "" {
			panic(fmt.Sprintf("invalid Go version: %q", opts.LangVersion))
		}
		opts.LangVersion = lang
	}
	f := &fumpter{
		file:    fset.File(file.Pos()),
		fset:    fset,
		astFile: file,
		src:     src,
		Options: opts,

		minSplitFactor: 0.4,
		commentTexts:   make(map[*ast.Comment]string),
		splitLongLines: os.Getenv("GOFUMPT_SPLIT_LONG_LINES") == "on",
	}
	if src != nil {
		// Before any rule moves lines or rewrites nodes.
		f.splitTrailingCommas()
	}
	f.dropEmptyComments()
	f.splitBuildConstraints()
	// After dropping comments, as a declaration group may be left empty.
	simplify(file)

	var topFuncType *ast.FuncType
	pre := func(c *astutil.Cursor) bool {
		f.applyPre(c)
		switch node := c.Node().(type) {
		case *ast.FuncDecl:
			topFuncType = node.Type
			f.parentFuncTypes = append(f.parentFuncTypes, node.Type)
		case *ast.FuncLit:
			f.parentFuncTypes = append(f.parentFuncTypes, node.Type)
		case *ast.FieldList:
			ft, _ := c.Parent().(*ast.FuncType)
			if ft == nil || ft != topFuncType {
				break
			}

			// For top-level function declaration parameters,
			// require the line split to be longer.
			// This avoids func lines which are a bit too short,
			// and allows func lines which are a bit longer.
			//
			// We don't just increase longLineLimit,
			// as we still want splits at around the same place.
			if ft.Params == node {
				f.minSplitFactor = 0.6
			}

			// Don't split result parameters into multiple lines,
			// as that can be easily confused for input parameters.
			// TODO: consider the same for single-line func calls in
			// if statements.
			// TODO: perhaps just use a higher factor, like 0.8.
			if ft.Results == node {
				f.minSplitFactor = 1000
			}
		case *ast.BlockStmt:
			f.blockLevel++
		}
		return true
	}
	post := func(c *astutil.Cursor) bool {
		f.applyPost(c)

		// Reset minSplitFactor and blockLevel.
		switch node := c.Node().(type) {
		case *ast.FuncDecl, *ast.FuncLit:
			f.parentFuncTypes = f.parentFuncTypes[:len(f.parentFuncTypes)-1]
		case *ast.FuncType:
			if node == topFuncType {
				f.minSplitFactor = 0.4
			}
		case *ast.BlockStmt:
			f.blockLevel--
		}
		return true
	}
	astutil.Apply(file, pre, post)

	// go/printer formats an unindented group ending right before most tokens
	// as a doc comment, adding the spaces itself, so the end of its last
	// comment must stay put. Other groups must not reach a token as their last
	// comment gets longer, so pad it with spaces, which go/printer drops.
	var tokens map[token.Pos]bool
	for _, group := range f.astFile.Comments {
		last := group.List[len(group.List)-1]
		text, ok := f.commentTexts[last]
		if !ok || f.Position(group.Pos()).Column != 1 {
			continue
		}
		if tokens == nil {
			tokens = f.docTokens(nil)
		}
		if tokens[last.End()+1] && text == "// "+last.Text[2:] {
			delete(f.commentTexts, last)
			continue
		}
		for tokens[last.Pos()+token.Pos(len(text))+1] {
			text += " "
		}
		f.commentTexts[last] = text
	}
	for comment, text := range f.commentTexts {
		comment.Text = text
	}

	f.formatDocComment(file.Doc, file.Package)
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.GenDecl:
			// go/printer never formats an import's doc comment,
			// which may be a cgo preamble.
			if decl.Tok != token.IMPORT {
				f.formatDocComment(decl.Doc, decl.Pos())
			}
		case *ast.FuncDecl:
			f.formatDocComment(decl.Doc, decl.Pos())
		}
	}
}

// docTokens returns the positions of the tokens before which go/printer
// formats an unindented comment as a doc comment, which is any token but an
// identifier or "import". Only the tokens starting a node or closing one are
// covered here, as other tokens rarely start a line.
// If docs is not nil, it is filled with the doc fields holding comment groups.
func (f *fumpter) docTokens(docs map[*ast.CommentGroup]**ast.CommentGroup) map[token.Pos]bool {
	tokens := make(map[token.Pos]bool)
	addDoc := func(doc **ast.CommentGroup) {
		if docs != nil {
			docs[*doc] = doc
		}
	}
	var keywords []*ast.GenDecl
	ast.Inspect(f.astFile, func(node ast.Node) bool {
		if node != nil {
			// An identifier is the last node visited at its position.
			_, ident := node.(*ast.Ident)
			tokens[node.Pos()] = !ident
		}
		switch node := node.(type) {
		case *ast.File:
			addDoc(&node.Doc)
		case *ast.FuncDecl:
			addDoc(&node.Doc)
		case *ast.ImportSpec:
			addDoc(&node.Doc)
		case *ast.Field:
			addDoc(&node.Doc)
		case *ast.FieldList:
			tokens[node.Closing] = true
		case *ast.BlockStmt:
			tokens[node.Rbrace] = true
		case *ast.CompositeLit:
			tokens[node.Rbrace] = true
		case *ast.GenDecl:
			addDoc(&node.Doc)
			keywords = append(keywords, node)
			tokens[node.Rparen] = true
		case *ast.CallExpr:
			tokens[node.Rparen] = true
		case *ast.ParenExpr:
			tokens[node.Rparen] = true
		case *ast.TypeAssertExpr:
			tokens[node.Rparen] = true
		case *ast.IndexExpr:
			tokens[node.Rbrack] = true
		case *ast.IndexListExpr:
			tokens[node.Rbrack] = true
		case *ast.SliceExpr:
			tokens[node.Rbrack] = true
		}
		return true
	})
	// Set last, as removeParens and joinStdImports may put a keyword
	// and a spec at the same position.
	for _, decl := range keywords {
		tokens[decl.TokPos] = decl.Tok != token.IMPORT
	}
	return tokens
}

// dropEmptyComments removes the comment groups without any text which
// go/printer drops as empty doc comments, so that the rules don't account
// for them.
func (f *fumpter) dropEmptyComments() {
	isEmpty := func(group *ast.CommentGroup) bool {
		for _, c := range group.List {
			text, ok := strings.CutPrefix(c.Text, "//")
			if !ok || strings.TrimSpace(text) != "" {
				return false
			}
		}
		return f.Position(group.Pos()).Column == 1
	}
	if !slices.ContainsFunc(f.astFile.Comments, isEmpty) {
		return
	}
	docs := make(map[*ast.CommentGroup]**ast.CommentGroup)
	tokens := f.docTokens(docs)
	f.astFile.Comments = slices.DeleteFunc(f.astFile.Comments, func(group *ast.CommentGroup) bool {
		if !isEmpty(group) || !tokens[group.End()+1] {
			return false
		}
		// Like go/printer, only keep the whitespace before the comment.
		f.removeLines(max(f.Line(group.Pos())-1, 1), f.Line(group.End()))
		if doc := docs[group]; doc != nil {
			*doc = nil
		}
		return true
	})
}

// splitBuildConstraints splits a comment group mixing //go:build lines,
// // +build lines, and other lines into runs of each kind. go/printer moves
// build constraint lines to the top of the file, but when formatting a doc
// comment, it first separates its directives such as //go:build from the
// other lines, // +build included, with an empty "//" line, which is then
// left behind. The runs of other lines are joined at the last one, as they
// are printed together once the build lines are moved, and the original group
// keeps them, or its first run if there are none, so that it stays the doc
// comment of the same node.
func (f *fumpter) splitBuildConstraints() {
	kind := func(c *ast.Comment) [2]bool {
		return [2]bool{constraint.IsGoBuild(c.Text), constraint.IsPlusBuild(c.Text)}
	}
	general := func(c *ast.Comment) bool { return strings.HasPrefix(c.Text, "/*") }
	var comments []*ast.CommentGroup
	for _, group := range f.astFile.Comments {
		list, keep := group.List, -1
		for len(list) > 0 {
			n := 1
			for n < len(list) && kind(list[n]) == kind(list[0]) {
				n++
			}
			run := list[:n]
			other := kind(run[0]) == [2]bool{}
			// A general comment would share its line with the next one.
			if other && keep >= 0 && kind(comments[keep].List[0]) == [2]bool{} &&
				!slices.ContainsFunc(comments[keep].List, general) {
				for _, c := range comments[keep].List {
					c.Slash = run[0].Slash
				}
				run = slices.Concat(comments[keep].List, run)
				comments = slices.Delete(comments, keep, keep+1)
			}
			if keep < 0 || other {
				keep = len(comments)
			}
			comments = append(comments, &ast.CommentGroup{List: run})
			list = list[n:]
		}
		group.List = comments[keep].List
		comments[keep] = group
	}
	f.astFile.Comments = comments
}

// formatDocComment formats a doc comment which go/printer skips, as it only
// formats a group in the first column ending right before the next token,
// and the rules may have moved or lengthened the comment.
func (f *fumpter) formatDocComment(group *ast.CommentGroup, next token.Pos) {
	if group == nil {
		return
	}
	first, last := group.List[0], group.List[len(group.List)-1]
	if f.Position(first.Pos()).Column == 1 && last.End()+1 == next {
		return // go/printer formats it
	}
	if strings.HasPrefix(first.Text, "/*") {
		return // its formatted text may need more lines
	}
	formatted := printer.FormatDocComment(group.List)
	if len(formatted) == 0 {
		// Like go/printer, drop a doc comment without any text.
		f.astFile.Comments = slices.DeleteFunc(f.astFile.Comments, func(g *ast.CommentGroup) bool {
			return g == group
		})
		return
	}
	// Like go/printer, place all formatted comments at the first one,
	// joining their lines so that no empty lines are printed after them.
	f.removeLines(f.Line(first.Pos()), f.Line(last.Pos()))
	group.List = formatted
}

// Multiline nodes which could easily fit on a single line under this many bytes
// may be collapsed onto a single line.
const shortLineLimit = 60

// Single-line nodes which take over this many bytes, and could easily be split
// into two lines of at least its minSplitFactor factor, may be split.
const longLineLimit = 100

var rxOctalInteger = regexp.MustCompile(`\A0[0-7_]+\z`)

type fumpter struct {
	Options

	file *token.File
	fset *token.FileSet

	astFile *ast.File

	// src is astFile's source, if known.
	src []byte

	// blockLevel is the number of indentation blocks we're currently under.
	// It is used to approximate the levels of indentation a line will end
	// up with.
	blockLevel int

	minSplitFactor float64

	// splitLongLines turns on the experimental splitLongLine via
	// GOFUMPT_SPLIT_LONG_LINES=on. Read once, as it is checked for every node.
	splitLongLines bool

	// parentFuncTypes is a stack of parent function types,
	// used to determine return type information when clothing naked returns.
	parentFuncTypes []*ast.FuncType

	// commentTexts holds the rewritten text of comments, applied once the walk
	// is done, as a longer text would move a comment's end onto the next line
	// while the rules still consult positions.
	commentTexts map[*ast.Comment]string
}

// commentText returns the text a comment will have once formatted.
func (f *fumpter) commentText(comment *ast.Comment) string {
	text, ok := f.commentTexts[comment]
	if !ok {
		text = comment.Text
	}
	// go/printer drops the trailing whitespace of a line comment,
	// and a general comment has none, as it ends with "*/".
	return strings.TrimRightFunc(text, unicode.IsSpace)
}

func (f *fumpter) commentsBetween(p1, p2 token.Pos) []*ast.CommentGroup {
	comments := f.astFile.Comments
	i1 := sort.Search(len(comments), func(i int) bool {
		return comments[i].Pos() >= p1
	})
	comments = comments[i1:]
	i2 := sort.Search(len(comments), func(i int) bool {
		return comments[i].Pos() >= p2
	})
	comments = comments[:i2]
	return comments
}

// inlineComment returns the first comment after pos on its line,
// as long as it comes before limit, if valid.
func (f *fumpter) inlineComment(pos, limit token.Pos) *ast.Comment {
	comments := f.astFile.Comments
	i := sort.Search(len(comments), func(i int) bool {
		return comments[i].Pos() >= pos
	})
	if i >= len(comments) {
		return nil
	}
	// Comments in a group are ordered, so only the first can qualify.
	comment := comments[i].List[0]
	if f.Line(comment.Pos()) == f.Line(pos) && (!limit.IsValid() || comment.Pos() < limit) {
		return comment
	}
	return nil
}

// splitTrailingCommas puts each element of a list on its own line when a comma
// ends it right before its closing token, as in "f(a, b,)". gofmt drops such commas.
// go/printer drops the parentheses of a lone unnamed result and prints a lone
// index on one line, so neither is split.
func (f *fumpter) splitTrailingCommas() {
	if !hasTrailingComma(f.src) {
		return // most files have none, so skip the walk
	}
	fields := func(list *ast.FieldList) {
		if list != nil {
			splitTrailingComma(f, list.Opening, list.Closing, list.List)
		}
	}
	ast.Inspect(f.astFile, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CallExpr:
			splitTrailingComma(f, node.Lparen, node.Rparen, node.Args)
		case *ast.CompositeLit:
			splitTrailingComma(f, node.Lbrace, node.Rbrace, node.Elts)
		case *ast.FuncType:
			fields(node.TypeParams)
			fields(node.Params)
			if res := node.Results; res != nil && (len(res.List) != 1 || res.List[0].Names != nil) {
				fields(res)
			}
		case *ast.TypeSpec:
			fields(node.TypeParams)
		case *ast.FuncDecl:
			fields(node.Recv)
		case *ast.IndexListExpr:
			splitTrailingComma(f, node.Lbrack, node.Rbrack, node.Indices)
		}
		return true
	})
}

// hasTrailingComma reports whether src may have a comma followed by a closing
// token, with only spaces in between.
func hasTrailingComma(src []byte) bool {
	for {
		i := bytes.IndexByte(src, ',')
		if i < 0 {
			return false
		}
		src = bytes.TrimLeft(src[i+1:], " \t")
		if len(src) > 0 && strings.IndexByte(")]}", src[0]) >= 0 {
			return true
		}
	}
}

func splitTrailingComma[N ast.Node](f *fumpter, opening, closing token.Pos, elems []N) {
	if len(elems) == 0 {
		return
	}
	// Only a comma, spaces, and the "..." of a variadic call.
	// No rule has moved lines yet, so the bytes tell.
	gap := f.src[f.Offset(elems[len(elems)-1].End()):f.Offset(closing)]
	if string(bytes.Trim(gap, " \t.")) != "," {
		return
	}
	prevEnd := opening
	for _, elem := range elems {
		// Another line break here would leave an empty line.
		if f.Line(prevEnd) == f.Line(elem.Pos()) {
			f.addNewline(elem.Pos())
		}
		prevEnd = elem.End()
	}
	f.addNewline(closing)
}

// addNewline is a hack to let us force a newline at a certain position.
func (f *fumpter) addNewline(at token.Pos) {
	offset := f.Offset(at)

	lines := f.file.Lines()
	i, exists := slices.BinarySearch(lines, offset)
	if exists {
		// This newline already exists; do nothing. Duplicate
		// newlines can't exist.
		return
	}
	lines = slices.Insert(lines, i, offset)
	if !f.file.SetLines(lines) {
		panic(fmt.Sprintf("could not set lines to %v", lines))
	}
}

// removeLines removes all newlines between two positions, so that they end
// up on the same line.
func (f *fumpter) removeLines(fromLine, toLine int) {
	for fromLine < toLine {
		f.file.MergeLine(fromLine)
		toLine--
	}
}

// removeLinesBetween removes the empty lines between two positions,
// including those around any comments in between. It merges each empty line
// into the line above, keeping the columns which go/printer uses to indent
// block comments.
func (f *fumpter) removeLinesBetween(from, to token.Pos) {
	for _, group := range f.commentsBetween(from, to) {
		f.removeLines(f.Line(from), f.Line(group.Pos())-1)
		from = group.End()
	}
	f.removeLines(f.Line(from), f.Line(to)-1)
}

// removeParens unwraps a single-spec var group like "var (\n\tx = 1\n)" into a
// lone "var x = 1". It only acts on such groups without a doc comment.
// prevEnd is where any code before the declaration ends.
func (f *fumpter) removeParens(node *ast.GenDecl, prevEnd token.Pos) {
	if node.Tok != token.VAR || len(node.Specs) != 1 ||
		!node.Lparen.IsValid() || node.Doc != nil {
		return
	}
	specPos := node.Specs[0].Pos()
	specEnd := node.Specs[0].End()

	if comments := f.commentsBetween(node.TokPos, specPos); len(comments) > 0 {
		// The comments now go before the declaration, so group them as the
		// parser would. Those right above the spec become its doc.
		var groups []*ast.CommentGroup
		for _, group := range comments {
			if n := len(groups); n > 0 && f.Line(group.Pos()) <= f.Line(groups[n-1].End())+1 {
				groups[n-1] = &ast.CommentGroup{List: slices.Concat(groups[n-1].List, group.List)}
			} else {
				groups = append(groups, group)
			}
		}
		if doc := groups[len(groups)-1]; f.Line(doc.End())+1 == f.Line(specPos) {
			// go/printer reformats a lone multi-line general comment as a
			// doc, which may need more lines than formatDocComment can add.
			if len(doc.List) == 1 && strings.Contains(doc.List[0].Text, "\n") {
				return
			}
			node.Doc = doc
			// Like the parser does for a lone spec.
			node.Specs[0].(*ast.ValueSpec).Doc = nil
		}
		// The keyword and paren go away, so join their line with the first
		// comment's, starting a line at the keyword if code precedes it.
		if f.Line(prevEnd) == f.Line(node.TokPos) {
			f.addNewline(node.TokPos)
		}
		f.removeLines(f.Line(node.TokPos), f.Line(comments[0].Pos()))
		node.TokPos = specPos
		i := slices.Index(f.astFile.Comments, comments[0])
		f.astFile.Comments = slices.Replace(f.astFile.Comments, i, i+len(comments), groups...)
	} else {
		f.removeLines(f.Line(node.TokPos), f.Line(specPos))
	}
	// An inline comment on the spec's line stays there either way.
	if comments := f.commentsBetween(specEnd, node.Rparen); len(comments) > 0 &&
		f.Line(comments[len(comments)-1].End()) > f.Line(specEnd) {
		// Leave one newline to not force a comment on the next line to
		// become an inline comment, and keep the closing paren on a line
		// of its own, so that the comments do not become the next
		// declaration's doc.
		// Only join empty lines, as go/printer counts a block comment's
		// lines from its text.
		f.addNewline(node.Rparen)
		f.removeLinesBetween(specEnd, node.Rparen)
	} else {
		f.removeLines(f.Line(specEnd), f.Line(node.Rparen))
	}

	// Remove the parentheses. go/printer will automatically
	// get rid of the newlines.
	node.Lparen = token.NoPos
	node.Rparen = token.NoPos
}

// matchBraceLines sets the lines of any pair of braces or parentheses within
// node to the ones go/printer will print, so that the rules which measure a
// node by the lines it spans agree with the output.
//
// An empty pair, such as "struct {\n}" or "f(\n)", is joined onto one line:
// empty field lists are not meant to hold a newline, and go/printer prints an
// empty literal or argument list on one line anyway.
// A one-line struct or interface type which go/printer does not keep on one
// line, such as "struct { /* c */ }" or "struct{ x, y int; z int }",
// is split instead.
func (f *fumpter) matchBraceLines(node ast.Node) {
	type typeFields struct {
		typ    ast.Expr
		fields *ast.FieldList
	}
	var types []typeFields
	ast.Inspect(node, func(node ast.Node) bool {
		var opening, closing token.Pos
		switch node := node.(type) {
		case *ast.StructType:
			types = append(types, typeFields{node, node.Fields})
		case *ast.InterfaceType:
			types = append(types, typeFields{node, node.Methods})
		case *ast.FieldList:
			if len(node.List) == 0 {
				opening, closing = node.Pos(), node.End()
			}
		case *ast.CompositeLit:
			if len(node.Elts) == 0 {
				opening, closing = node.Lbrace, node.Rbrace
			}
		case *ast.CallExpr:
			if len(node.Args) == 0 {
				opening, closing = node.Lparen, node.Rparen
			}
		}
		if !opening.IsValid() {
			return true // not an empty pair of braces
		}
		openLine, closeLine := f.Line(opening), f.Line(closing)
		// A comment in between keeps the lines apart.
		if openLine != closeLine && len(f.commentsBetween(opening, closing)) == 0 {
			f.removeLines(openLine, closeLine)
		}
		return true
	})
	// Done once empty pairs are joined, which can put a type on one line.
	for _, t := range types {
		if f.Line(t.fields.Opening) == f.Line(t.fields.Closing) && !f.printsOnOneLine(t.typ) {
			f.addNewline(t.fields.Closing)
		}
	}
}

// printsOnOneLine reports whether go/printer prints node on a single line,
// including the comments within it, which can make the printer split it.
// Without any, the printer prints the node's own doc and line comments.
func (f *fumpter) printsOnOneLine(node ast.Node) bool {
	if f.keepsLineBreak(node) {
		return false // skip printing, which is costly for large nodes
	}
	var buf bytes.Buffer
	commented := &printer.CommentedNode{
		Node:     node,
		Comments: f.commentsBetween(node.Pos(), node.End()),
	}
	if err := format.Node(&buf, f.fset, commented); err != nil {
		panic(fmt.Sprintf("unexpected print error: %v", err))
	}
	// A trailing line comment, such as a spec's, ends with a newline.
	return !bytes.Contains(bytes.TrimSuffix(buf.Bytes(), []byte("\n")), []byte("\n"))
}

// keepsLineBreak reports whether node contains a composite literal, struct,
// or interface whose first element starts on a later line than its opening
// brace, with no comment in between. go/printer always keeps that line break.
func (f *fumpter) keepsLineBreak(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CompositeLit:
			if len(node.Elts) > 0 {
				found = f.breaksAfter(node.Lbrace, node.Elts[0].Pos())
			}
		case *ast.StructType:
			if list := node.Fields.List; len(list) > 0 {
				found = f.breaksAfter(node.Fields.Opening, list[0].Pos())
			}
		case *ast.InterfaceType:
			if list := node.Methods.List; len(list) > 0 {
				found = f.breaksAfter(node.Methods.Opening, list[0].Pos())
			}
		}
		return !found
	})
	return found
}

func (f *fumpter) breaksAfter(open, first token.Pos) bool {
	return open.IsValid() && f.Line(open) < f.Line(first) &&
		len(f.commentsBetween(open, first)) == 0
}

func (f *fumpter) Position(p token.Pos) token.Position {
	return f.file.PositionFor(p, false)
}

func (f *fumpter) Line(p token.Pos) int {
	return f.Position(p).Line
}

func (f *fumpter) Offset(p token.Pos) int {
	return f.file.Offset(p)
}

type byteCounter int

func (b *byteCounter) Write(p []byte) (n int, err error) {
	*b += byteCounter(len(p))
	return len(p), nil
}

// printLength estimates the bytes go/printer takes to print node on one line.
// If next is valid, it is where the next node starts, and an inline comment
// after it is not node's.
func (f *fumpter) printLength(node ast.Node, next token.Pos) int {
	var count byteCounter
	if err := format.Node(&count, f.fset, node); err != nil {
		panic(fmt.Sprintf("unexpected print error: %v", err))
	}

	// Add the space taken by an inline comment.
	if c := f.inlineComment(node.End(), next); c != nil {
		fmt.Fprintf(&count, " %s", f.commentText(c))
	}

	// Add an approximation of the indentation level. We can't know the
	// number of tabs go/printer will add ahead of time. Trying to print the
	// entire top-level declaration would tell us that, but then it's near
	// impossible to reliably find our node again.
	return int(count) + (f.blockLevel * 8)
}

func (f *fumpter) lineEnd(line int) token.Pos {
	if line == f.file.LineCount() {
		return token.Pos(f.file.Base() + f.file.Size())
	}
	return f.file.LineStart(line+1) - 1
}

// rxCommentDirective covers all common Go comment directives, such as:
//
//	//go:          | standard Go directives, like go:noinline
//	//some-words:  | similar to the syntax above, like lint:ignore or go-sumtype:decl
//	//export       | to mark cgo funcs for exporting
//	//extern       | C function declarations for gccgo
//	//line         | inserted line information for cmd/compile
//	//noinspection | noinspection directive for GoLand and friends
//	//nolint       | nolint directive for golangci
//	//#nosec       | #nosec directive for gosec
//	//NOSONAR      | NOSONAR directive for SonarQube
//	//sys(nb)?     | syscall function wrapper prototypes
var rxCommentDirective = regexp.MustCompile(
	`^(?:` +
		// Patterns directly from https://go.dev/doc/comment#syntax.
		// Note that we adjust the first pattern to allow for //go-sumtype:decl,
		// which is a tool that existed before the Go convention was documented.
		`[a-z0-9-]+:[a-z0-9]` +
		`|export ` +
		`|extern ` +
		`|line ` +
		// Third-party patterns; we generally assume they end with a word boundary.
		`|no(?:inspection|lint)\b` +
		`|#nosec\b` +
		`|NOSONAR\b` +
		`|sys(?:nb)?\b` +
		`)`)

// rxShebangComment matches a shebang like `//usr/bin/env go run`.
var rxShebangComment = regexp.MustCompile(`^//[^ /].*\bbin/`)

// commentGroupLooksLikeCode reports whether the lines of a //-style comment
// group parse as Go statements with at least one non-trivial statement.
// A bare identifier path or label is treated as trivial, since prose like
// "// foo" or "// TODO: bar" parses but is not commented-out code.
func commentGroupLooksLikeCode(group *ast.CommentGroup) bool {
	src := "package p\nfunc _() {\n" + group.Text() + "}\n"
	// AllErrors avoids the parser's panic/recover bailout on too many errors,
	// which crashes under tinygo's Wasm target as it lacks recover support.
	file, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution|parser.AllErrors)
	if err != nil {
		return false
	}
	fn := file.Decls[0].(*ast.FuncDecl)
	for _, stmt := range fn.Body.List {
		if !isTrivialStmt(stmt) {
			return true
		}
	}
	return false
}

func isTrivialStmt(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.ExprStmt:
		return isIdentPath(s.X)
	case *ast.LabeledStmt:
		return isTrivialStmt(s.Stmt)
	case *ast.EmptyStmt:
		return true
	}
	return false
}

func isIdentPath(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return true
	case *ast.SelectorExpr:
		return isIdentPath(e.X)
	}
	return false
}

func (f *fumpter) applyPre(c *astutil.Cursor) {
	f.splitLongLine(c)

	switch node := c.Node().(type) {
	case *ast.File:
		// Do this before the joining below, which compares line spans.
		f.matchBraceLines(node)

		// Prepare for the joining below, which compares line spans.
		prevEnd := node.Name.End()
		for _, decl := range node.Decls {
			// Unwrapping moves the declaration's end.
			declEnd := decl.End()
			if decl, ok := decl.(*ast.GenDecl); ok {
				// Unwrap single-spec var groups, so an adjacent var line
				// and var group merge in one pass.
				f.removeParens(decl, prevEnd)
				// go/printer prints some lone declarations spanning multiple
				// source lines on one line, such as "var\nx =\n\t1".
				// Print the spec alone, as the decl's doc would add lines.
				// A comment after the keyword may keep the spec on another line.
				if !decl.Lparen.IsValid() && f.Line(decl.Pos()) != f.Line(decl.End()) &&
					!slices.ContainsFunc(f.commentsBetween(decl.Pos(), decl.Specs[0].Pos()), breaksLine) &&
					f.printsOnOneLine(decl.Specs[0]) {
					f.removeLines(f.Line(decl.Pos()), f.Line(decl.End()))
				}
			}
			prevEnd = declEnd
		}

		// Join contiguous lone var/const/import lines.
		// Abort if there are empty lines in between,
		// including a leading comment if it's a directive.
		newDecls := make([]ast.Decl, 0, len(node.Decls))
		for i := 0; i < len(node.Decls); {
			newDecls = append(newDecls, node.Decls[i])
			start, ok := node.Decls[i].(*ast.GenDecl)
			if !ok || len(start.Specs) == 0 || isCgoImport(start) || containsAnyDirective(start.Doc) {
				i++
				continue
			}
			// Where the last joined spec ends, as it may span many lines.
			// A group's closing parenthesis on a line of its own counts
			// as an empty line.
			lastEnd := start.Specs[len(start.Specs)-1].End()
			merged := false
			endsInComment := false
		contLoop:
			for i++; i < len(node.Decls); {
				cont, ok := node.Decls[i].(*ast.GenDecl)
				if !ok || cont.Tok != start.Tok || cont.Lparen != token.NoPos || isCgoImport(cont) {
					break
				}
				// Where cont ends, including an inline comment of its own,
				// which comes before any declaration after it on the same line.
				end := cont.End()
				var next token.Pos
				if i+1 < len(node.Decls) {
					next = node.Decls[i+1].Pos()
				}
				if c := f.inlineComment(end, next); c != nil {
					end = c.End()
				}
				// Appending a const spec to a group changes the value of any
				// iota it mentions, as iota counts the specs before it.
				if start.Tok == token.CONST && containsIota(cont) {
					break
				}
				// Joining imports sorts them, and go/printer places comments
				// by position, so an import which moves leaves its comments
				// behind, ending up outside of the group.
				if start.Tok == token.IMPORT && !f.joinKeepsImportComments(start, cont, end) {
					break
				}
				// Are there things between these two declarations? e.g. empty lines, comments, directives
				// If so, break the chain on empty lines and directives, continue below for comments.
				if f.Line(lastEnd) < f.Line(cont.Pos())-1 {
					// break on empty line
					if cont.Doc == nil {
						break
					}
					// break on directive
					for i, comment := range cont.Doc.List {
						if f.Line(comment.Slash) != f.Line(lastEnd)+1+i || isDirective(comment.Text) {
							break contLoop
						}
					}
					// continue below for comments
				}
				// go/printer would continue the group on the last line
				// of an inline comment spanning lines.
				if c := f.inlineComment(lastEnd, cont.Pos()); c != nil && strings.Contains(c.Text, "\n") {
					break
				}

				start.Specs = append(start.Specs, cont.Specs...)
				merged = true
				// Point Rparen at the last content character, like a real
				// ')', so start.End() stays on the content's final line and
				// the empty-line separator below is idempotent in one pass.
				// The inline comment counts as content, so that it is not
				// left outside the group.
				start.Rparen = end - 1
				endsInComment = end != cont.End()
				lastEnd = cont.End()
				i++
			}
			// go/printer separates a comment from a token on its line with
			// a space rather than a tab, breaking the alignment of comments.
			// Start a line at Rparen, splitting the comment only in the line
			// table, as go/printer prints its text verbatim.
			// Not done in the loop above, as it compares lines.
			if endsInComment {
				f.addNewline(start.Rparen)
			}
			// Re-sort imports in the new group so the output is idempotent.
			// Set Lparen so ast.SortImports doesn't skip the merged decl.
			if merged && start.Tok == token.IMPORT {
				start.Lparen = start.TokPos + token.Pos(len("import"))
				ast.SortImports(f.fset, f.astFile)
			}
		}
		node.Decls = newDecls

		// Comments aren't nodes, so they're not walked by default.
	groupLoop:
		for _, group := range node.Comments {
			needsSpace := false
			for _, comment := range group.List {
				// Leave shebang lines like `//usr/bin/env go run` alone.
				if f.Line(comment.Slash) == 1 && rxShebangComment.MatchString(comment.Text) {
					continue groupLoop
				}
				text := comment.Text
				if d, ok := ast.ParseDirective(comment.Slash, f.commentText(comment)); ok && d.Tool == "gofumpt" && d.Name == "diagnose" {
					slc := []string{
						"//gofumpt:diagnose",
						"version:",
						version.String(""),
						"flags:",
						"-lang=" + f.LangVersion,
						"-modpath=" + f.ModulePath,
					}
					if f.LocalPrefix != "" {
						slc = append(slc, "-local="+f.LocalPrefix)
					}
					if s := f.Extra.String(); s != "" {
						slc = append(slc, "-extra="+s)
					}
					text = strings.Join(slc, " ")
					f.commentTexts[comment] = text
				}
				body := strings.TrimPrefix(text, "//")
				if body == text {
					// /*-style comment
					continue groupLoop
				}
				if isDirective(text) {
					// this line is a directive
					continue groupLoop
				}
				r, _ := utf8.DecodeRuneInString(body)
				if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsSpace(r) {
					// this line could be code like "//{"
					continue groupLoop
				}
				if !unicode.IsSpace(r) {
					needsSpace = true
				}
			}
			// Skip the costly parse if there is nothing to change.
			if !needsSpace || commentGroupLooksLikeCode(group) {
				continue groupLoop
			}
			// If none of the comment group's lines look like a
			// directive or code, add spaces, if needed.
			for _, comment := range group.List {
				body := strings.TrimPrefix(comment.Text, "//")
				r, _ := utf8.DecodeRuneInString(body)
				if !unicode.IsSpace(r) {
					f.commentTexts[comment] = "// " + body
				}
			}
		}

	case *ast.DeclStmt:
		decl := node.Decl.(*ast.GenDecl)
		// Single var declarations shouldn't use parentheses, unless
		// there's a comment on the grouped declaration.
		// Top-level ones are unwrapped with the file.
		f.removeParens(decl, stmtPrevEnd(c))
		if decl.Tok != token.VAR || len(decl.Specs) != 1 {
			break // e.g. const name = "value"
		}
		spec := decl.Specs[0].(*ast.ValueSpec)
		if spec.Type != nil {
			break // e.g. var name Type
		}
		tok := token.ASSIGN
		names := make([]ast.Expr, len(spec.Names))
		for i, name := range spec.Names {
			names[i] = name
			if name.Name != "_" {
				tok = token.DEFINE
			}
		}
		// go/printer only indents a value on a later line than the token
		// if the token has a position; the "=" shares the last name's line.
		// Join a value which no comment separates from it, as go/printer
		// did without a position.
		tokPos := spec.Names[len(spec.Names)-1].End()
		valuePos := spec.Values[0].Pos()
		if len(f.commentsBetween(tokPos, valuePos)) == 0 {
			f.removeLines(f.Line(tokPos), f.Line(valuePos))
		}
		c.Replace(&ast.AssignStmt{
			Lhs:    names,
			TokPos: tokPos,
			Tok:    tok,
			Rhs:    spec.Values,
		})

	case *ast.GenDecl:
		if node.Tok == token.IMPORT && node.Lparen.IsValid() {
			f.joinStdImports(node)
		}

	case *ast.BlockStmt:
		f.stmts(node.List)
		comments := f.commentsBetween(node.Lbrace, node.Rbrace)
		if len(node.List) == 0 && len(comments) == 0 {
			f.removeLinesBetween(node.Lbrace, node.Rbrace)
			break
		}

		var sign *ast.FuncType
		var cond ast.Expr
		var keepEnd bool
		switch parent := c.Parent().(type) {
		case *ast.FuncDecl:
			sign = parent.Type
		case *ast.FuncLit:
			sign = parent.Type
		case *ast.IfStmt:
			if parent.Body == node {
				cond = parent.Cond
				// An empty line before "} else" can separate the branches,
				// much like the cases in a switch.
				keepEnd = parent.Else != nil && len(node.List) > 1
			}
		case *ast.ForStmt:
			cond = parent.Cond
		}

		bodyPos, bodyEnd := bodySpan(node.List, comments)
		if !keepEnd {
			f.removeLinesBetween(bodyEnd, node.Rbrace)
		}

		// go/printer may join a condition's lines, such as in "!\nx".
		if cond != nil && f.Line(cond.Pos()) != f.Line(cond.End()) && !f.printsOnOneLine(cond) {
			// The body is preceded by a multi-line condition, so an
			// empty line can help readability.
			return
		}
		if sign != nil {
			endLine := f.Line(sign.End())

			if f.Line(sign.Pos()) != endLine {
				handleMultiLine := func(fl *ast.FieldList) {
					// Refuse to insert a newline before the closing token
					// if the list is empty or all in one line.
					if len(fl.List) == 0 {
						return
					}
					fieldOpeningLine := f.Line(fl.Opening)
					fieldClosingLine := f.Line(fl.Closing)
					if fieldOpeningLine == fieldClosingLine {
						return
					}

					lastFieldEnd := fl.List[len(fl.List)-1].End()
					lastFieldLine := f.Line(lastFieldEnd)
					isLastFieldOnFieldClosingLine := lastFieldLine == fieldClosingLine
					isLastFieldOnSigClosingLine := lastFieldLine == endLine

					var isLastCommentGrpOnFieldClosingLine, isLastCommentGrpOnSigClosingLine bool
					if comments := f.commentsBetween(lastFieldEnd, fl.Closing); len(comments) > 0 {
						lastCommentGrp := comments[len(comments)-1]
						if strings.Contains(lastCommentGrp.List[len(lastCommentGrp.List)-1].Text, "\n") {
							// go/printer reformats a multi-line block comment at column 1
							// as a doc comment if the closing token starts the next line.
							return
						}
						lastCommentGrpLine := f.Line(lastCommentGrp.End())

						isLastCommentGrpOnFieldClosingLine = lastCommentGrpLine == fieldClosingLine
						isLastCommentGrpOnSigClosingLine = lastCommentGrpLine == endLine
					}

					// is there a comment grp/last field, field closing and sig closing on the same line?
					if (isLastFieldOnFieldClosingLine && isLastFieldOnSigClosingLine) ||
						(isLastCommentGrpOnFieldClosingLine && isLastCommentGrpOnSigClosingLine) {
						fl.Closing += 1
						f.addNewline(fl.Closing)
					}
				}
				handleMultiLine(sign.Params)
				if sign.Results != nil && len(sign.Results.List) > 0 {
					lastResultLine := f.Line(sign.Results.List[len(sign.Results.List)-1].End())
					isLastResultOnParamClosingLine := lastResultLine == f.Line(sign.Params.Closing)
					if !isLastResultOnParamClosingLine {
						handleMultiLine(sign.Results)
					}
				}
			}
		}

		f.removeLinesBetween(node.Lbrace, bodyPos)

	case *ast.CaseClause:
		f.stmts(node.Body)

	case *ast.CommClause:
		f.stmts(node.Body)

	case *ast.FieldList:
		comments := f.commentsBetween(node.Pos(), node.End())

		// An empty field list holds no newline; matchBraceLines saw to that.
		if len(node.List) > 0 || len(comments) > 0 {
			// Remove lines before first comment/field and lines after last
			// comment/field
			bodyPos, bodyEnd := bodySpan(node.List, comments)
			f.removeLinesBetween(node.Pos(), bodyPos)
			f.removeLinesBetween(bodyEnd, node.End())
		}

	case *ast.ParenExpr:
		// Unwrap any chain of redundant inner parens first,
		// since astutil.Apply does not walk replacement nodes.
		node.X = ast.Unparen(node.X)
		if f.canRemoveParens(node) {
			// Keep the expression starting where the parens did,
			// which is what other rules like joining assignments saw.
			f.removeLines(f.Line(node.Lparen), f.Line(node.X.Pos()))
			c.Replace(node.X)
		}

	case *ast.BasicLit:
		// Octal number literals were introduced in Go 1.13.
		if node.Kind == token.INT && rxOctalInteger.MatchString(node.Value) &&
			goversion.Compare(f.LangVersion, "go1.13") >= 0 {
			node.Value = "0o" + node.Value[1:]
		}

	case *ast.AssignStmt:
		// Only remove lines between the assignment token and the right-hand side
		// for simple single-value assignments. Skip multi-value assignments and
		// binary expressions like long string concatenations, where a line break
		// after the assignment token can improve readability.
		// Skip comments in between as well, as joining their lines leaves the
		// right-hand side at an indentation that gofmt would not produce.
		if len(node.Rhs) == 1 && len(f.commentsBetween(node.TokPos, node.Rhs[0].Pos())) == 0 {
			if _, ok := node.Rhs[0].(*ast.BinaryExpr); !ok {
				f.removeLines(f.Line(node.TokPos), f.Line(node.Rhs[0].Pos()))
			}
		}

	case *ast.ReturnStmt:
		if len(node.Results) > 0 {
			break
		}
		if !f.Extra.ClotheReturns {
			break
		}
		results := f.parentFuncTypes[len(f.parentFuncTypes)-1].Results
		if results.NumFields() == 0 {
			break
		}

		// The function has return values; let's clothe the return.
		var names []ast.Expr
		for _, result := range results.List {
			for _, ident := range result.Names {
				name := ident.Name
				if name == "_" { // we can't handle blank names just yet
					return
				}
				names = append(names, &ast.Ident{
					// Use the Pos of the return statement, to not interfere with comment placement.
					NamePos: node.Pos(),
					Name:    name,
				})
			}
		}
		node.Results = names
	}
}

func (f *fumpter) applyPost(c *astutil.Cursor) {
	switch node := c.Node().(type) {
	// Measuring and comparing nodes happens as a "post" step, so that
	// rewrites of their children, such as removed parentheses, are counted.
	case *ast.CaseClause:
		openLine := f.Line(node.Case)
		closeLine := f.Line(node.Colon)
		if openLine == closeLine {
			// nothing to do
			break
		}
		if len(f.commentsBetween(node.Case, node.Colon)) > 0 {
			// don't move comments
			break
		}
		// check the length excluding the body
		nodeWithoutBody := &ast.CaseClause{
			Case:  node.Case,
			List:  node.List,
			Colon: node.Colon,
		}
		// go/printer moves a body on the colon's line onto the next,
		// along with any comment after it.
		var next token.Pos
		if len(node.Body) > 0 {
			next = node.Body[0].Pos()
		}
		if f.printLength(nodeWithoutBody, next) > shortLineLimit {
			// too long to collapse
			break
		}
		f.removeLines(openLine, closeLine)

	case *ast.FieldList:
		if !f.Extra.GroupParams {
			break
		}
		// Do not merge struct fields or interface methods.
		switch c.Parent().(type) {
		case *ast.FuncDecl, *ast.FuncType:
			node.List = f.mergeAdjacentFields(node.List)
		}

	// Adding newlines to composite literals happens as a "post" step, so
	// that we can take into account whether "pre" steps added any newlines
	// that would affect us here.
	case *ast.CompositeLit:
		if len(node.Elts) == 0 {
			// doesn't have elements
			break
		}
		openLine := f.Line(node.Lbrace)
		if openLine == f.Line(node.Rbrace) {
			// all in a single line
			break
		}

		newlineAroundElems := false
		newlineBetweenElems := false
		lastEnd := node.Lbrace
		lastLine := openLine
		for i, elem := range node.Elts {
			pos := elem.Pos()
			comments := f.commentsBetween(lastEnd, pos)
			if len(comments) > 0 {
				pos = comments[0].Pos()
			}
			if curLine := f.Line(pos); curLine > lastLine {
				if i == 0 {
					newlineAroundElems = true

					// remove leading lines if they exist
					f.removeLinesBetween(node.Lbrace, pos)
				} else {
					newlineBetweenElems = true
				}
			}
			lastEnd = elem.End()
			lastLine = f.Line(lastEnd)
		}
		if f.Line(node.Rbrace) > lastLine {
			newlineAroundElems = true
		}

		if newlineBetweenElems || newlineAroundElems {
			first := node.Elts[0]
			if openLine == f.Line(first.Pos()) {
				// We want the newline right after the brace.
				f.addNewline(node.Lbrace + 1)
			}
			last := node.Elts[len(node.Elts)-1]
			if f.Line(node.Rbrace) == f.Line(last.End()) {
				// We want the newline right before the brace.
				f.addNewline(node.Rbrace)
			}
		}

		// If there's a newline between any consecutive elements, there
		// must be a newline between all composite literal elements.
		if !newlineBetweenElems {
			break
		}
		for i1, elem1 := range node.Elts {
			i2 := i1 + 1
			if i2 >= len(node.Elts) {
				break
			}
			elem2 := node.Elts[i2]
			// TODO: do we care about &{}?
			_, ok1 := elem1.(*ast.CompositeLit)
			_, ok2 := elem2.(*ast.CompositeLit)
			if !ok1 && !ok2 {
				continue
			}
			if f.Line(elem1.End()) == f.Line(elem2.Pos()) {
				f.addNewline(elem1.End())
			}
		}

	case *ast.CallExpr:
		f.splitNestedArg(node)

		// In a multi-line call, if the opening parenthesis is at the end of a
		// line, the closing parenthesis should be at the start of a line.
		// See https://github.com/mvdan/gofumpt/issues/74.
		if !f.Extra.BalanceCalls {
			break
		}
		if len(node.Args) == 0 {
			break
		}
		openLine := f.Line(node.Lparen)
		closeLine := f.Line(node.Rparen)
		if openLine == closeLine {
			break
		}
		firstLine := f.Line(node.Args[0].Pos())
		lastEnd := node.Args[len(node.Args)-1].End()
		// An inline comment after the closing parenthesis is not an argument's.
		if comment := f.inlineComment(lastEnd, node.Rparen); comment != nil {
			lastEnd = comment.End()
		}
		lastLine := f.Line(lastEnd)
		openAtEOL := openLine != firstLine
		closeAtBOL := closeLine != lastLine
		if openAtEOL && !closeAtBOL {
			f.addNewline(node.Rparen)
		}

	case *ast.File:
		// Multiline top-level declarations should be separated by an
		// empty line.
		// Do this after the other rules, which can make declarations
		// multi-line and would otherwise see a declaration's end move
		// onto the next line.
		var lastMulti bool
		// Anchor the first iteration at the package clause, so that the
		// comments before it, such as a copyright header or package doc,
		// are not mistaken for the first declaration's own comments.
		lastEnd := node.Name.End()
		for _, decl := range node.Decls {
			pos := decl.Pos()
			// Trailing inline comments on lastEnd's line belong to the
			// previous decl and extend its effective end.
			effectiveEnd := lastEnd
			lastEndLine := f.Line(lastEnd)
			for _, cg := range f.commentsBetween(lastEnd, pos) {
				if f.Line(cg.Pos()) != lastEndLine {
					pos = cg.Pos()
					break
				}
				effectiveEnd = cg.End()
			}

			// Note that we want End-1, as End is the character after the node.
			//
			// go/printer may print a declaration on one source line over
			// multiple lines, such as a parenthesized declaration,
			// or a func whose body is too long or holds a switch.
			multi := f.Line(pos) < f.Line(decl.End()-1) || !f.printsOnOneLine(decl)
			if multi && lastMulti && f.Line(effectiveEnd)+1 >= f.Line(pos) {
				sameLine := f.Line(effectiveEnd) == f.Line(pos)
				// Inside a block comment's "*/" if it ends at pos, as
				// go/printer counts a comment's lines from its text.
				f.addNewline(min(effectiveEnd, pos-1))
				if sameLine {
					// go/printer moves the declaration to a new line,
					// so add another.
					f.addNewline(pos)
				}
			}

			lastMulti = multi
			lastEnd = decl.End()
		}
	}
}

// splitNestedArg starts a multi-line call or composite literal argument on its
// own line if it opens on the call's opening line and the next argument starts
// on a new line. go/printer indents once per line, so the argument's closing
// token would otherwise seem to close the call.
func (f *fumpter) splitNestedArg(call *ast.CallExpr) {
	args := call.Args
	if len(args) == 0 || f.Line(call.Lparen) == f.Line(args[len(args)-1].Pos()) {
		return // most calls start all arguments on the opening line
	}
	// Find the first argument which starts on a new line.
	// End is the character after the node, which may start a new line.
	next, prevEnd := 0, call.Lparen
	for next < len(args) && f.Line(prevEnd) == f.Line(args[next].Pos()) {
		prevEnd = args[next].End() - 1
		next++
	}
	if next == 0 || next == len(args) {
		return
	}
	arg, earlier := args[next-1], args[:next-1]
	if !f.closesOnOwnLine(arg) || len(f.commentsBetween(call.Lparen, arg.Pos())) > 0 {
		return
	}
	for _, arg := range earlier {
		// The source may split an argument which is printed on one line.
		if !f.printsOnOneLine(arg) {
			return
		}
	}
	f.addNewline(arg.Pos())
}

// closesOnOwnLine reports whether expr is a call or composite literal, or a
// pointer to the latter, whose closing token is printed at the start of a line.
func (f *fumpter) closesOnOwnLine(expr ast.Expr) bool {
	var opening, closing token.Pos
	var elems []ast.Expr
	if comp := isComposite(expr); comp != nil {
		opening, closing, elems = comp.Lbrace, comp.Rbrace, comp.Elts
	} else if call, _ := expr.(*ast.CallExpr); call != nil {
		opening, closing, elems = call.Lparen, call.Rparen, call.Args
	}
	if len(elems) == 0 {
		return false
	}
	// go/printer joins the closing token if all elements are on the opening line.
	lastLine := f.Line(elems[len(elems)-1].End() - 1)
	return f.Line(opening) < lastLine && lastLine < f.Line(closing)
}

func (f *fumpter) splitLongLine(c *astutil.Cursor) {
	if !f.splitLongLines {
		return
	}
	node := c.Node()
	if node == nil {
		return
	}

	newlinePos := node.Pos()
	start := f.Position(node.Pos())
	end := f.Position(node.End())

	// If the node is already split in multiple lines, there's nothing to do.
	if start.Line != end.Line {
		return
	}

	// Only split at the start of the current node if it's part of a list.
	if _, ok := c.Parent().(*ast.BinaryExpr); ok {
		// Chains of binary expressions are considered lists, too.
	} else if c.Index() >= 0 {
		// For the rest of the nodes, we're in a list if c.Index() >= 0.
	} else {
		return
	}

	// Like in printLength, add an approximation of the indentation level.
	// Since any existing tabs were already counted as one column, multiply
	// the level by 7.
	startCol := start.Column + f.blockLevel*7
	endCol := end.Column + f.blockLevel*7

	// If this is a composite literal,
	// and we were going to insert a newline before the entire literal,
	// insert the newline before the first element instead.
	// Since we'll add a newline after the last element too,
	// this format is generally going to be nicer.
	if comp := isComposite(node); comp != nil && len(comp.Elts) > 0 {
		newlinePos = comp.Elts[0].Pos()
	}

	// If this is a function call,
	// and we were to add a newline before the first argument,
	// prefer adding the newline before the entire call.
	// End-of-line parentheses aren't very nice, as we don't put their
	// counterparts at the start of a line too.
	// We do this by using the average of the two starting positions.
	if call, _ := node.(*ast.CallExpr); call != nil && len(call.Args) > 0 {
		first := f.Position(call.Args[0].Pos())
		startCol += (first.Column - start.Column) / 2
	}

	// If the start position is too short, we definitely won't split the line.
	if startCol <= shortLineLimit {
		return
	}

	lineEnd := f.Position(f.lineEnd(start.Line))

	// firstLength and secondLength are the split line lengths, excluding
	// indentation.
	firstLength := start.Column - f.blockLevel
	if firstLength < 0 {
		panic("negative length")
	}
	secondLength := lineEnd.Column - start.Column
	if secondLength < 0 {
		panic("negative length")
	}

	// If the line ends past the long line limit,
	// and both splits are estimated to take at least minSplitFactor of the limit,
	// then split the line.
	minSplitLength := int(f.minSplitFactor * longLineLimit)
	if endCol > longLineLimit &&
		firstLength >= minSplitLength && secondLength >= minSplitLength {
		f.addNewline(newlinePos)
	}
}

// canRemoveParens reports whether the parentheses around node are definitely
// useless and can be safely removed without changing intent.
func (f *fumpter) canRemoveParens(node *ast.ParenExpr) bool {
	// Don't drop parens which contain comments,
	// as the printer may not place them well without the parens.
	if len(f.commentsBetween(node.Lparen, node.Rparen)) > 0 {
		return false
	}
	return !keepParens(node.X, true)
}

// keepParens reports whether the parentheses directly around expr should be
// kept: around binary, unary, and type expressions for readability and for
// conversions like `(<-chan T)(v)`, but only when outermost; and around an
// expression whose leftmost operand is a composite literal, whose brace would
// otherwise open an if, for, or switch body.
func keepParens(expr ast.Expr, outermost bool) bool {
	switch expr := expr.(type) {
	case *ast.CompositeLit:
		return true
	case *ast.CallExpr:
		return keepParens(expr.Fun, false)
	case *ast.SelectorExpr:
		return keepParens(expr.X, false)
	case *ast.IndexExpr:
		return keepParens(expr.X, false)
	case *ast.IndexListExpr:
		return keepParens(expr.X, false)
	case *ast.SliceExpr:
		return keepParens(expr.X, false)
	case *ast.TypeAssertExpr:
		return keepParens(expr.X, false)
	case *ast.BinaryExpr, *ast.UnaryExpr, *ast.StarExpr,
		*ast.ChanType, *ast.ArrayType, *ast.MapType,
		*ast.FuncType, *ast.InterfaceType, *ast.StructType:
		return outermost
	}
	return false
}

func isComposite(node ast.Node) *ast.CompositeLit {
	switch node := node.(type) {
	case *ast.CompositeLit:
		return node
	case *ast.UnaryExpr:
		return isComposite(node.X) // e.g. &T{}
	default:
		return nil
	}
}

func (f *fumpter) stmts(list []ast.Stmt) {
	for i, stmt := range list {
		ifs, ok := stmt.(*ast.IfStmt)
		if !ok || i < 1 {
			continue // not an if following another statement
		}
		as, ok := list[i-1].(*ast.AssignStmt)
		if !ok || (as.Tok != token.DEFINE && as.Tok != token.ASSIGN) ||
			!identEqual(as.Lhs[len(as.Lhs)-1], "err") {
			continue // not ", err :=" nor ", err ="
		}
		be, ok := ifs.Cond.(*ast.BinaryExpr)
		if !ok || ifs.Init != nil || ifs.Else != nil {
			continue // complex if
		}
		if be.Op != token.NEQ || !identEqual(be.X, "err") ||
			!identEqual(be.Y, "nil") {
			continue // not "err != nil"
		}
		f.removeLinesBetween(as.End(), ifs.Pos())
	}
}

// stmtPrevEnd returns the end of the previous statement in the cursor's
// statement list, or of the token opening that list.
// bodySpan returns where a body made of nodes and comments starts and ends,
// or [token.NoPos] for both if it is empty.
func bodySpan[N ast.Node](nodes []N, comments []*ast.CommentGroup) (pos, end token.Pos) {
	if len(nodes) > 0 {
		pos, end = nodes[0].Pos(), nodes[len(nodes)-1].End()
	}
	if len(comments) > 0 {
		if p := comments[0].Pos(); !pos.IsValid() || p < pos {
			pos = p
		}
		end = max(end, comments[len(comments)-1].End())
	}
	return pos, end
}

func stmtPrevEnd(c *astutil.Cursor) token.Pos {
	var list []ast.Stmt
	var open token.Pos
	switch parent := c.Parent().(type) {
	case *ast.BlockStmt:
		list, open = parent.List, parent.Lbrace
	case *ast.CaseClause:
		list, open = parent.Body, parent.Colon
	case *ast.CommClause:
		list, open = parent.Body, parent.Colon
	case *ast.LabeledStmt:
		open = parent.Colon
	}
	if i := c.Index(); i > 0 {
		return list[i-1].End()
	}
	return open
}

func identEqual(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}

// isCgoImport returns true if the declaration is simply:
//
//	import "C"
//
// or the equivalent:
//
//	import `C`
//
// Note that parentheses do not affect the result.
func isCgoImport(decl *ast.GenDecl) bool {
	if decl.Tok != token.IMPORT || len(decl.Specs) != 1 {
		return false
	}
	spec := decl.Specs[0].(*ast.ImportSpec)
	v, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		panic(err) // should never error
	}
	return v == "C"
}

// joinStdImports ensures that all standard library imports are together and at
// the top of the imports list.
func (f *fumpter) joinStdImports(d *ast.GenDecl) {
	var std, other []ast.Spec
	// Where the last std import in the top group ends.
	stdEnd := d.Lparen
	firstGroup := true
	lastEnd := d.Pos()
	// The original positions of the std imports which we move up.
	var movedFrom []token.Pos

	prevEnd := d.Lparen
	for i, spec := range d.Specs {
		spec := spec.(*ast.ImportSpec)
		// ast.SortImports leaves doc comments in place, so spec.Doc may be
		// stale; find the comments right above the import like go/parser.
		hasDoc := false
		if groups := f.commentsBetween(prevEnd, spec.Pos()); len(groups) > 0 {
			doc := groups[len(groups)-1]
			hasDoc = f.Line(doc.End())+1 == f.Line(spec.Pos()) && f.Line(doc.Pos()) > f.Line(prevEnd)
		}
		prevEnd = spec.End()
		// An empty line before or after a comment in between ends the group.
		emptyLine := false
		for _, cg := range f.commentsBetween(lastEnd, spec.Pos()) {
			emptyLine = emptyLine || f.Line(cg.Pos()) > f.Line(lastEnd)+1
			lastEnd = cg.End()
		}
		emptyLine = emptyLine || f.Line(spec.Pos()) > f.Line(lastEnd)+1
		if i > 0 && firstGroup && emptyLine {
			firstGroup = false
		} else {
			// We're still in the first group, update lastEnd.
			lastEnd = spec.End()
		}

		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			panic(err) // should never error
		}
		switch {
		case f.nonStdPath(path),

			// To be conservative, if an import has a name
			// and isn't part of the top group, treat it as non-std.
			!firstGroup && spec.Name != nil,

			// Moving an import leaves its comments behind, as go/printer
			// places them by position, so never move a commented import.
			// ast.SortImports may move a comment onto the closing parenthesis,
			// which go/printer then prints after it, away from the import.
			(!firstGroup || len(other) > 0) && (hasDoc || spec.Comment != nil && spec.Comment.Pos() < d.Rparen):
			other = append(other, spec)
			continue
		}

		// If we're moving this std import further up, reset its
		// position, to avoid breaking comments.
		if !firstGroup || len(other) > 0 {
			movedFrom = append(movedFrom, spec.Pos())
			setPos(reflect.ValueOf(spec), d.Pos())
		} else {
			stdEnd = spec.End()
		}
		std = append(std, spec)
	}
	// Moving a std import up leaves its line behind with nothing on it,
	// which go/printer would then print as an empty line,
	// so drop those lines from the file's line table.
	// Never drop the line holding the closing parenthesis, as that would pull
	// whatever follows the declaration onto it; the parenthesis may share a
	// line with the last import when the group was joined from lone imports.
	for _, pos := range movedFrom {
		if line := f.Line(pos); line < f.Line(d.Rparen) {
			f.file.MergeLine(line)
		}
	}
	// Ensure there is an empty line between std imports and other imports.
	if len(std) > 0 && len(other) > 0 && f.Line(std[len(std)-1].End())+1 >= f.Line(other[0].Pos()) {
		// We add two newlines, as that's necessary in some edge cases.
		// For example, if the std and non-std imports were together and
		// without indentation, adding one newline isn't enough. Two
		// empty lines will be printed as one by go/printer, anyway.
		f.addNewline(other[0].Pos() - 1)
		f.addNewline(other[0].Pos())
		// go/printer resumes at EndPos after a spec, as set by ast.SortImports,
		// which the first newline above may move onto the empty line.
		std[len(std)-1].(*ast.ImportSpec).EndPos = token.NoPos
	}
	moved := len(movedFrom) > 0
	if f.Extra.GroupImports {
		moved = f.groupImports(other, stdEnd, d.Rparen) || moved
	}
	// Finally, join the imports, keeping std at the top.
	d.Specs = append(std, other...)

	// If we moved any imports to another group, we need to sort them again.
	if moved {
		ast.SortImports(f.fset, f.astFile)
	}
}

// nonStdPath reports whether an import path cannot be part of std.
func (f *fumpter) nonStdPath(path string) bool {
	// If ModulePath is "foo/bar", we assume "foo/..." is not part of std.
	// Users shouldn't declare modules that may collide with std this way,
	// but historically some private codebases have done so.
	// This is a relatively harmless way to make gofumpt compatible with them,
	// as it changes nothing for the common external module paths.
	modulePrefix, _, _ := strings.Cut(f.ModulePath, "/")

	periodIndex := strings.IndexByte(path, '.')
	slashIndex := strings.IndexByte(path, '/')
	// Imports with a period in the first path element are third party.
	// Note that this includes "foo.com" and excludes "foo/bar.com/baz".
	return (periodIndex > 0 && (slashIndex == -1 || periodIndex < slashIndex)) ||

		// "test" and "example" are reserved as per golang.org/issue/37641.
		strings.HasPrefix(path, "test/") ||
		strings.HasPrefix(path, "example/") ||

		hasPathPrefix(path, modulePrefix)
}

// hasPathPrefix reports whether an import path is prefix or lies within it,
// so that the prefix "foo" for "foo/..." does not match "foobar".
func hasPathPrefix(path, prefix string) bool {
	rest, ok := strings.CutPrefix(path, prefix)
	return ok && (rest == "" || rest[0] == '/')
}

// groupedImport is an import as seen by [fumpter.groupImports].
type groupedImport struct {
	spec  *ast.ImportSpec
	local bool // under the local prefix
	fixed bool // stays in place
	split bool // follows a comment on its own line
	// The comments within the import, or starting on the line where it ends.
	comments []*ast.CommentGroup
}

// groupImports arranges specs, the imports below the std ones between prevEnd
// and end, as third party imports followed by local ones, and reports whether
// it changed anything. A group holding a std import or a comment on its own
// line stays in place, and no import moves across either.
func (f *fumpter) groupImports(specs []ast.Spec, prevEnd, end token.Pos) bool {
	// Allow a trailing slash, like the prefixes given to goimports -local.
	// TODO: consider GOPRIVATE too, as it tends to cover an entire organization.
	prefix := strings.TrimSuffix(cmp.Or(f.LocalPrefix, f.ModulePath), "/")
	if prefix == "" || len(specs) < 2 {
		return false
	}

	imps := make([]groupedImport, len(specs))
	groupStart, pinned := 0, false
	endGroup := func(end int) {
		for i := groupStart; pinned && i < end; i++ {
			imps[i].fixed = true
		}
		groupStart, pinned = end, false
	}
	for i, spec := range specs {
		imp := &imps[i]
		imp.spec = spec.(*ast.ImportSpec)
		path, err := strconv.Unquote(imp.spec.Path.Value)
		if err != nil {
			panic(err) // should never error
		}
		imp.local = hasPathPrefix(path, prefix)

		comment, below, above, empty := f.importGap(prevEnd, spec.Pos())
		prevEnd = spec.End()
		pinned = pinned || below
		if empty {
			endGroup(i)
		}
		pinned = pinned || above || !f.nonStdPath(path)
		imp.split = comment

		next := end
		if i+1 < len(specs) {
			next = specs[i+1].Pos()
		}
		line := f.Line(spec.End())
		for _, group := range f.commentsBetween(spec.Pos(), next) {
			if f.Line(group.Pos()) > line {
				break
			}
			// These comments move with the import, but the line table
			// would not follow one which spans multiple lines.
			if slices.ContainsFunc(group.List, func(c *ast.Comment) bool {
				return strings.Contains(c.Text, "\n")
			}) {
				return false
			}
			imp.comments = append(imp.comments, group)
		}
	}
	_, below, _, _ := f.importGap(prevEnd, end)
	pinned = pinned || below
	endGroup(len(specs))

	changed := false
	start := 0 // where the current run of imports begins
	for i, imp := range imps {
		if imp.fixed || imp.split {
			changed = f.groupImportRun(specs[start:i], imps[start:i]) || changed
			start = i
			if imp.fixed {
				start++
			}
		}
	}
	return f.groupImportRun(specs[start:], imps[start:]) || changed
}

// importGap reports what lies between an import ending at prevEnd and the code
// at next: comments on their own lines, whether those are right below the
// import or right above next, and empty lines.
func (f *fumpter) importGap(prevEnd, next token.Pos) (comment, below, above, empty bool) {
	prevLine := f.Line(prevEnd)
	lastLine := prevLine
	for _, group := range f.commentsBetween(prevEnd, next) {
		line := f.Line(group.Pos())
		// Skip a comment trailing the import by its start, as ast.SortImports
		// may move it to a shorter line, leaving its end on a later one.
		if line == prevLine {
			continue
		}
		below = below || line == prevLine+1
		empty = empty || line > lastLine+1
		comment = true
		lastLine = f.Line(group.End())
	}
	nextLine := f.Line(next)
	above = comment && nextLine <= lastLine+1
	empty = empty || nextLine > lastLine+1
	return comment, below, above, empty
}

// groupImportRun is [fumpter.groupImports] for a run of imports with nothing
// but empty lines and their own comments in between.
func (f *fumpter) groupImportRun(specs []ast.Spec, imps []groupedImport) bool {
	if len(specs) < 2 {
		return false
	}
	type slot struct{ start, end token.Pos }
	slots := make([]slot, len(specs))
	// Third party imports first, keeping the order within each group.
	sorted := make([]groupedImport, 0, len(imps))
	var local []groupedImport
	for i, imp := range imps {
		slots[i] = slot{imp.spec.Pos(), imp.spec.End()}
		if imp.local {
			local = append(local, imp)
		} else {
			sorted = append(sorted, imp)
		}
	}
	split := len(sorted) // where the local imports begin
	sorted = append(sorted, local...)
	// The comments which may move; found now, while they are still sorted.
	lastLine := f.Line(slots[len(slots)-1].end)
	comments := f.commentsBetween(slots[0].start, f.lineEnd(lastLine)+1)

	// Imports swap positions, so fix up the empty lines for the new order.
	changed := false
	for i := 1; i < len(slots); i++ {
		prevEnd, start := slots[i-1].end, slots[i].start
		prevLine, line := f.Line(prevEnd), f.Line(start)
		switch {
		case i != split && line > prevLine+1:
			f.removeLines(prevLine, line-1)
			changed = true
		case i == split && line < prevLine+2:
			// Two newlines, just like when separating std imports.
			f.addNewline(start - 1)
			f.addNewline(start)
			// Without indentation, the empty line is the newline right
			// where the previous import ends, so end it one byte sooner.
			if f.Line(start) < f.Line(prevEnd)+2 {
				slots[i-1].end--
			}
			changed = true
		}
	}

	// Like ast.SortImports, move each import and its comments.
	for i, imp := range sorted {
		if imp.spec == specs[i] && imp.spec.End() == slots[i].end {
			continue
		}
		changed = true
		specs[i] = imp.spec
		if imp.spec.Name != nil {
			imp.spec.Name.NamePos = slots[i].start
		}
		imp.spec.Path.ValuePos = slots[i].start
		imp.spec.EndPos = slots[i].end
		for _, group := range imp.comments {
			for _, c := range group.List {
				c.Slash = slots[i].end
			}
		}
	}
	if changed {
		slices.SortStableFunc(comments, func(a, b *ast.CommentGroup) int {
			return cmp.Compare(a.Pos(), b.Pos())
		})
	}
	return changed
}

// mergeAdjacentFields returns fields with adjacent fields merged if possible.
func (f *fumpter) mergeAdjacentFields(fields []*ast.Field) []*ast.Field {
	// If there are less than two fields then there is nothing to merge.
	if len(fields) < 2 {
		return fields
	}

	// Otherwise, iterate over adjacent pairs of fields, merging if possible,
	// and mutating fields. Elements of fields may be mutated (if merged with
	// following fields), discarded (if merged with a preceding field), or left
	// unchanged.
	i := 0
	for j := 1; j < len(fields); j++ {
		if f.shouldMergeAdjacentFields(fields[i], fields[j]) {
			fields[i].Names = append(fields[i].Names, fields[j].Names...)
		} else {
			i++
			fields[i] = fields[j]
		}
	}
	return fields[:i+1]
}

func (f *fumpter) shouldMergeAdjacentFields(f1, f2 *ast.Field) bool {
	if len(f1.Names) == 0 || len(f2.Names) == 0 {
		// Both must have names for the merge to work.
		return false
	}
	if f.Line(f1.Pos()) != f.Line(f2.Pos()) {
		// Trust the user if they used separate lines.
		return false
	}

	// Only merge if the types that the syntax nodes represent are equal,
	// e.g. two *ast.Ident nodes "int" are equal, but the two *ast.Ident nodes
	// "string" and "bool" are not. We use reflection to quickly discard most cases.
	//
	// We use an empty [token.FileSet] so that positions are ignored when printing,
	// and two syntax nodes with different uses of newlines end up the same.
	//
	// Note that we could in theory use go/types here, but in practice gofumpt
	// needs to be fast, hence it shouldn't rely on expensive typechecking.
	//
	// go/printer drops any parentheses around a parameter's type.
	t1, t2 := ast.Unparen(f1.Type), ast.Unparen(f2.Type)
	if reflect.TypeOf(t1) != reflect.TypeOf(t2) {
		return false
	}
	emptyFset := token.NewFileSet()
	var b1, b2 bytes.Buffer
	if err := format.Node(&b1, emptyFset, t1); err != nil {
		return false
	}
	if err := format.Node(&b2, emptyFset, t2); err != nil {
		return false
	}
	return bytes.Equal(b1.Bytes(), b2.Bytes())
}

var posType = reflect.TypeFor[token.Pos]()

// setPos recursively sets all position fields in the node v to pos.
func setPos(v reflect.Value, pos token.Pos) {
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if !v.IsValid() {
		return
	}
	if v.Type() == posType {
		v.Set(reflect.ValueOf(pos))
	}
	if v.Kind() == reflect.Struct {
		for i := range v.NumField() {
			setPos(v.Field(i), pos)
		}
	}
}

// joinKeepsImportComments reports whether joining the import declaration cont,
// ending at end, into start would keep every comment where it belongs.
// ast.SortImports may reorder the joined specs, and go/printer places comments
// by position, so an import which moves leaves its comments behind.
func (f *fumpter) joinKeepsImportComments(start, cont *ast.GenDecl, end token.Pos) bool {
	if len(f.commentsBetween(start.Pos(), end)) == 0 {
		return true
	}
	// ast.SortImports sorts by import path, so imports whose paths already
	// ascend are left where they are. Equal paths are ordered by details we do
	// not want to reimplement here, so they do not count as sorted.
	prev := ""
	for _, spec := range slices.Concat(start.Specs, cont.Specs) {
		path, err := strconv.Unquote(spec.(*ast.ImportSpec).Path.Value)
		if err != nil || path <= prev {
			return false
		}
		prev = path
	}
	return true
}

// containsIota reports whether the declaration mentions the predeclared iota.
func containsIota(decl *ast.GenDecl) bool {
	found := false
	ast.Inspect(decl, func(node ast.Node) bool {
		if ident, ok := node.(*ast.Ident); ok && ident.Name == "iota" {
			found = true
		}
		return !found
	})
	return found
}

// breaksLine reports whether group holds a line comment or a multi-line
// block comment, either of which go/printer cannot print on a single line.
func breaksLine(group *ast.CommentGroup) bool {
	return slices.ContainsFunc(group.List, func(c *ast.Comment) bool {
		return strings.HasPrefix(c.Text, "//") || strings.Contains(c.Text, "\n")
	})
}

func containsAnyDirective(group *ast.CommentGroup) bool {
	if group == nil {
		return false
	}
	for _, comment := range group.List {
		if isDirective(comment.Text) {
			return true
		}
	}
	return false
}

// isDirective reports whether a comment's text is a directive like "//go:embed".
// go/printer drops trailing whitespace, such as from "//line ",
// so it must not make a directive.
func isDirective(text string) bool {
	body := strings.TrimPrefix(text, "//")
	return rxCommentDirective.MatchString(strings.TrimRightFunc(body, unicode.IsSpace))
}
