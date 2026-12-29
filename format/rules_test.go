// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package format_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"
)

// TestRuleTitles checks that the rules described by the format package,
// which the analyzer reports, are those listed in the README.
func TestRuleTitles(t *testing.T) {
	// Inline code is not rendered in diagnostics.
	normalize := func(s string) string {
		s = strings.Join(strings.Fields(strings.ReplaceAll(s, "`", "")), " ")
		return strings.ToLower(s[:1]) + s[1:]
	}

	readme, err := os.ReadFile("../README.md")
	qt.Assert(t, qt.IsNil(err))
	_, section, ok := strings.Cut(string(readme), "\n### Added rules\n")
	qt.Assert(t, qt.IsTrue(ok))
	section, _, ok = strings.Cut(section, "\n### Installation\n")
	qt.Assert(t, qt.IsTrue(ok))
	var titles []string
	for _, m := range regexp.MustCompile(`(?ms)^\*\*(.*?)\*\*$`).FindAllStringSubmatch(section, -1) {
		titles = append(titles, normalize(m[1]))
	}
	qt.Assert(t, qt.Not(qt.HasLen(titles, 0)))

	// The rules are not exported, so find them in the source.
	file, err := parser.ParseFile(token.NewFileSet(), "format.go", nil, parser.SkipObjectResolution)
	qt.Assert(t, qt.IsNil(err))
	for node := range ast.Preorder(file) {
		spec, ok := node.(*ast.ValueSpec)
		if !ok || len(spec.Values) != 1 {
			continue
		}
		if typ, ok := spec.Type.(*ast.Ident); !ok || typ.Name != "rule" {
			continue
		}
		rule, err := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
		qt.Assert(t, qt.IsNil(err))
		switch name := spec.Names[0].Name; name {
		case "noRule", "ruleDiagnose", "ruleLongLines":
			continue // not listed as rules
		case "ruleSimplify":
			rule = "The -s code simplification flag is enabled by default"
		}
		rule = normalize(rule)
		// A title may go on to say when the rule applies.
		i := slices.IndexFunc(titles, func(title string) bool { return strings.HasPrefix(title, rule) })
		if i < 0 {
			t.Errorf("%s is not in the README: %q", spec.Names[0].Name, rule)
			continue
		}
		titles = slices.Delete(titles, i, i+1)
	}
	qt.Assert(t, qt.HasLen(titles, 0), qt.Commentf("rules in the README which the format package does not describe"))
}
