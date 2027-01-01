// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package analyzer_test

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/txtar"

	"mvdan.cc/gofumpt/analyzer"
	"mvdan.cc/gofumpt/format"
	gofmt "mvdan.cc/gofumpt/internal/govendor/go/format"
)

// TestAnalyzer runs the analyzer on the module in each archive in testdata,
// whose files hold the diagnostics they want, and whose golden files hold
// the result of applying every suggested fix.
func TestAnalyzer(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "*.txtar"))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Not(qt.HasLen(paths, 0)))
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".txtar")
		t.Run(name, func(t *testing.T) {
			if name == "cgo" {
				// Enabled by default only if a C compiler is found.
				out, err := exec.Command("go", "env", "CGO_ENABLED").Output()
				qt.Assert(t, qt.IsNil(err))
				if strings.TrimSpace(string(out)) != "1" {
					t.Skip("cgo is not enabled")
				}
			}
			archive, err := txtar.ParseFile(path)
			qt.Assert(t, qt.IsNil(err))
			fsys, err := txtar.FS(archive)
			qt.Assert(t, qt.IsNil(err))
			dir := t.TempDir()
			qt.Assert(t, qt.IsNil(os.CopyFS(dir, fsys)))
			analysistest.RunWithSuggestedFixes(t, dir, analyzer.Analyzer, "./...")
		})
	}
}

// TestFixes checks the suggested fixes for each Go file in our test scripts
// and in testdata: applying them all must give gofumpt's output, and applying
// any one of them alone must give valid gofmt formatting which gofumpt still
// formats the same.
func TestFixes(t *testing.T) {
	tests := []struct {
		name string
		opts format.Options
	}{
		{"default", format.Options{LangVersion: "go1.18"}},
		{"extra", format.Options{
			LangVersion: "go1.18",
			ModulePath:  "this.org/mod", // the module of the group_imports script
			Extra:       allExtra,
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			messages := make(map[string][]string) // by script
			for _, file := range goFiles(t) {
				src, ok := gofmtSource(file.data)
				if !ok {
					continue
				}
				name := file.script + "/" + file.name
				t.Run(name, func(t *testing.T) {
					for _, message := range testFixes(t, src, test.opts) {
						if strings.HasPrefix(message, "formatting differs") && !unnamedFixes[name] {
							t.Errorf("a fix has no rule to name")
						}
						messages[file.script] = append(messages[file.script], message)
					}
				})
			}
			if test.name != "extra" {
				return // some scripts are for extra rules
			}
			for script, want := range scriptRules {
				if !slices.ContainsFunc(messages[script], func(s string) bool { return strings.Contains(s, want) }) {
					t.Errorf("no message for the %s script contains %q: %q", script, want, messages[script])
				}
			}
		})
	}
}

// TestManyChanges checks that a file with too many changes to tell which
// tokens it shares with its formatted form gets a single fix for all of them.
func TestManyChanges(t *testing.T) {
	var buf strings.Builder
	buf.WriteString("package p\n\ntype T struct{}\n\nfunc f() {\n\n\tprintln()\n}\n\nvar _ = []T{\n")
	for range 2100 {
		buf.WriteString("\tT{},\n")
	}
	buf.WriteString("}\n\nfunc g() {\n\n\tprintln()\n}\n")
	messages := testFixes(t, []byte(buf.String()), format.Options{})
	qt.Assert(t, qt.DeepEquals(messages, []string{"formatting differs from gofumpt's"}))
}

// TestEdits checks the edits of each fix, which are as small as they can be.
func TestEdits(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string // per fix, each edit's line, old text, and new text
	}{
		{
			"insert",
			"package p\n\nvar _ = \"é\" //comment é\n",
			[]string{`3: "" -> " "`},
		},
		{
			"remove line",
			"package p\n\nfunc f() {\n\n\tprintln()\n}\n",
			[]string{`4: "\n" -> ""`},
		},
		{
			"add line",
			"package p\n\nfunc f() {\n\tprintln()\n}\nfunc g() {\n\tprintln()\n}\n",
			[]string{`6: "" -> "\n"`},
		},
		{
			"replace",
			"package p\n\nvar _ = 0755\n",
			[]string{`3: "" -> "o"`},
		},
		{
			"two fixes",
			"package p\n\nvar _ = 0755\n\nvar _ = 0644\n",
			[]string{`3: "" -> "o"`, `5: "" -> "o"`},
		},
		{
			"two edits",
			"package p\n\nvar _ = (func() {\n\tprintln()\n})\n",
			[]string{`3: "(" -> ""; 5: ")" -> ""`},
		},
		{
			// The empty line which is removed is not the one which is added,
			// or each fix would move the blocks past it.
			"empty line moves",
			"package p\n\nfunc f() {\n\n\t{\n\t}\n\t{\n\t}\n}\nfunc g() {\n\tprintln()\n}\n",
			[]string{`4: "\n" -> ""`, `10: "" -> "\n"`},
		},
		{
			// Every line of the function is indented again but the empty one.
			"moved node",
			"package p\n\nfunc f() {\n\tx :=\n\t\tfunc() {\n\t\t\tprintln()\n\n\t\t\tprintln()\n\t\t}\n\t_ = x\n}\n",
			[]string{`4: "\n\t\tfunc() {\n\t" -> " func() {\n"; 8: "\tprintln()\n\t" -> "println()\n"`},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			src := []byte(test.src)
			opts := format.Options{LangVersion: "go1.21"}
			tokFile, diags := diagnose(t, src, opts)
			var got []string
			for _, diag := range diags {
				var edits []string
				for _, edit := range diag.SuggestedFixes[0].TextEdits {
					old := src[tokFile.Offset(edit.Pos):tokFile.Offset(edit.End)]
					edits = append(edits, fmt.Sprintf("%d: %q -> %q", tokFile.Line(edit.Pos), old, edit.NewText))
				}
				got = append(got, strings.Join(edits, "; "))
			}
			qt.Assert(t, qt.DeepEquals(got, test.want))
			testFixes(t, src, opts)
		})
	}
}

var allExtra = format.Extra{GroupParams: true, ClotheReturns: true, BalanceCalls: true, GroupImports: true}

type goFile struct {
	script, name string
	data         []byte
}

// goFiles returns the Go files in our test scripts and in testdata.
func goFiles(tb testing.TB) []goFile {
	var files []goFile
	for _, glob := range []string{
		filepath.Join("..", "testdata", "script", "*.txtar"),
		// The cases which only matter to the analyzer.
		filepath.Join("testdata", "*.txtar"),
		// The cases where it is hard to keep the fixes independent of each other.
		filepath.Join("testdata", "fixes", "*.txtar"),
	} {
		paths, err := filepath.Glob(glob)
		qt.Assert(tb, qt.IsNil(err))
		qt.Assert(tb, qt.Not(qt.HasLen(paths, 0)))
		for _, path := range paths {
			archive, err := txtar.ParseFile(path)
			qt.Assert(tb, qt.IsNil(err))
			script := strings.TrimSuffix(filepath.Base(path), ".txtar")
			for _, file := range archive.Files {
				if strings.HasSuffix(file.Name, ".go") || strings.Contains(file.Name, ".go.") {
					files = append(files, goFile{script, file.Name, file.Data})
				}
			}
		}
	}
	return files
}

// gofmtSource formats src with gofmt, as the analyzer skips any file which is
// not, and reports whether the result is a file which the analyzer checks.
func gofmtSource(src []byte) ([]byte, bool) {
	src, err := gofmt.Source(src)
	if err != nil {
		return nil, false
	}
	if again, err := gofmt.Source(src); err != nil || !bytes.Equal(again, src) {
		return nil, false // go/printer is not idempotent on some input
	}
	// Unlike gofmt, gofumpt does not format fragments.
	file, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution|parser.ParseComments)
	return src, err == nil && !ast.IsGenerated(file)
}

// diagnose runs the analyzer on a file with the given source.
// It sets the analyzer's global flags, so it cannot run in parallel.
func diagnose(t *testing.T, src []byte, opts format.Options) (*token.File, []analysis.Diagnostic) {
	qt.Assert(t, qt.IsNil(analyzer.Analyzer.Flags.Set("extra", cmp.Or(opts.Extra.String(), "false"))))
	defer analyzer.Analyzer.Flags.Set("extra", "false")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "src.go", src, parser.SkipObjectResolution|parser.ParseComments)
	qt.Assert(t, qt.IsNil(err))
	var diags []analysis.Diagnostic
	_, err = analyzer.Analyzer.Run(&analysis.Pass{
		Analyzer: analyzer.Analyzer,
		Fset:     fset,
		Files:    []*ast.File{file},
		Module:   &analysis.Module{Path: opts.ModulePath, GoVersion: opts.LangVersion},
		ReadFile: func(string) ([]byte, error) { return src, nil },
		Report:   func(diag analysis.Diagnostic) { diags = append(diags, diag) },
	})
	qt.Assert(t, qt.IsNil(err))
	return fset.File(file.FileStart), diags
}

// testFixes checks each fix which the analyzer suggests for src,
// and returns the message of each diagnostic.
func testFixes(t *testing.T, src []byte, opts format.Options) (messages []string) {
	want, err := format.Source(src, opts)
	qt.Assert(t, qt.IsNil(err))

	tokFile, diags := diagnose(t, src, opts)
	// apply returns src with a fix's edits applied.
	apply := func(edits []analysis.TextEdit) []byte {
		var buf bytes.Buffer
		last := 0
		for _, edit := range edits {
			start, end := tokFile.Offset(edit.Pos), tokFile.Offset(edit.End)
			qt.Assert(t, qt.IsTrue(last <= start && start <= end), qt.Commentf("edits must be sorted and not overlap"))
			buf.Write(src[last:start])
			buf.Write(edit.NewText)
			last = end
		}
		buf.Write(src[last:])
		return buf.Bytes()
	}
	var all []analysis.TextEdit
	for _, diag := range diags {
		qt.Assert(t, qt.HasLen(diag.SuggestedFixes, 1))
		edits := diag.SuggestedFixes[0].TextEdits
		all = append(all, edits...)
		messages = append(messages, diag.Message)

		alone := apply(edits)
		line := tokFile.Line(diag.Pos)
		gofmted, err := gofmt.Source(alone)
		qt.Assert(t, qt.IsNil(err), qt.Commentf("the fix at line %d alone gives invalid syntax:\n%s", line, alone))
		qt.Assert(t, qt.Equals(string(alone), string(gofmted)),
			qt.Commentf("the fix at line %d alone is not formatted with gofmt", line))
		formatted, err := format.Source(alone, opts)
		qt.Assert(t, qt.IsNil(err))
		qt.Assert(t, qt.Equals(string(formatted), string(want)),
			qt.Commentf("the fix at line %d alone changes what gofumpt does", line))
	}
	qt.Assert(t, qt.Equals(string(apply(all)), string(want)))
	return messages
}

// scriptRules maps the test scripts which cover one rule to part of the message
// which its diagnostics must have. The rest of a script's messages are not
// checked, as its input may trigger other rules too.
var scriptRules = map[string]string{
	"assignment-newlines":              "assignment's operator",
	"block-empty":                      "start or end of a block",
	"block-lines":                      "start or end of a block",
	"call-multiline":                   "place the closing parenthesis",
	"call-nested":                      "close the outer call",
	"clothe-returns":                   "naked returns",
	"comment-code":                     "start with a whitespace",
	"comment-shebang":                  "start with a whitespace",
	"comment-spaced":                   "start with a whitespace",
	"composite-literals-leading-lines": "composite literals should not have leading",
	"composite-multiline":              "use newlines consistently",
	"decl-group-many":                  "should be grouped together",
	"decl-group-single":                "should not be grouped with parentheses",
	"decls-separated":                  "separated by empty lines",
	"diagnose":                         "gofumpt:diagnose",
	"func-merge-parameters":            "adjacent parameters",
	"func-newlines":                    "should separate `) {`",
	"group-imports":                    "third party, and local",
	"interface":                        "field lists should not have leading",
	"newline-errcheck":                 "simple error check",
	"octal-literals":                   "octal integer literals",
	"paren-remove":                     "useless parentheses",
	"short-case":                       "short case clauses",
	"short-decl":                       "short assignments",
	"simplify":                         "simplified",
	"std-imports":                      "std imports must be",
}

// unnamedFixes are the files with fixes which no rule accounts for.
var unnamedFixes = map[string]bool{
	// Joining a lone declaration's lines also joins "var /* comment */" with
	// a spec on the next line, unlike go/printer, which is not a rule.
	"decl-group-many/keyword-comment.go": true,
}

// TestHermetic checks that the analyzer does not read environment variables
// while running, which go test -debug-vethermetic reports as non-hermetic.
// GOFUMPT_SPLIT_LONG_LINES is read once at package initialization instead.
func TestHermetic(t *testing.T) {
	t.Setenv("GOFUMPT_SPLIT_LONG_LINES", "on")
	src := []byte("package p\n\nfunc _() {\n\tif err := f(argument1, argument2, argument3, argument4, argument5, argument6, argument7, argument8, argument9, argument10); err != nil {\n\t\tpanic(err)\n\t}\n}\n")
	_, diags := diagnose(t, src, format.Options{LangVersion: "go1.18"})
	qt.Assert(t, qt.HasLen(diags, 0))
}
