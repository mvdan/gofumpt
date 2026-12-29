// Copyright 2022 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package analyzer

import (
	"cmp"
	"go/scanner"
	"go/token"
	"sort"
	"strings"
	"unicode"
)

// A hunk is a run of lines which differ between two texts:
// old[oldStart:oldEnd] is replaced by new[newStart:newEnd].
type hunk struct {
	oldStart, oldEnd int
	newStart, newEnd int
}

// diffLines returns the hunks which turn the lines of x into those of y.
//
// It is the anchored diff of Go's internal/diff, giving hunks rather than text,
// and comparing the lines by their keys as per [lineKeys]. Their text is not
// enough: lines such as "}" or "var (" may go away in one place and appear in
// another, and matching those would give hunks which move code past them.
func diffLines(x, y []lineKey) []hunk {
	var hunks []hunk
	var done pair // handled up to x[:done.x] and y[:done.y]
	for _, m := range tgs(x, y) {
		if m.x < done.x {
			continue // already handled scanning forward from an earlier match
		}
		// Expand the match so that x[start.x:end.x] == y[start.y:end.y].
		start := m
		for start.x > done.x && start.y > done.y && x[start.x-1] == y[start.y-1] {
			start.x--
			start.y--
		}
		end := m
		for end.x < len(x) && end.y < len(y) && x[end.x] == y[end.y] {
			end.x++
			end.y++
		}
		if done != start {
			hunks = append(hunks, hunk{done.x, start.x, done.y, start.y})
		}
		done = end
	}
	return hunks
}

// A lineKey identifies a line by its text and by where it is among the tokens
// which the source and its formatted form share, so that two lines only match
// if they hold and follow the same code.
type lineKey struct {
	text       string
	start, end int // the shared tokens before the line, and up to its end
	within     int // how many lines into a multi-line token it starts
}

// lineKeys returns the key of each line, given all of their tokens.
func lineKeys(lines []string, toks []lineToken) []lineKey {
	keys := make([]lineKey, len(lines))
	shared := 0
	last, lastEnd := 0, 0 // the lines where the token ending last starts and ends
	for i, line := range lines {
		keys[i] = lineKey{text: line, start: shared}
		if i <= lastEnd {
			keys[i].within = i - last
		}
		for ; len(toks) > 0 && toks[0].line == i; toks = toks[1:] {
			if toks[0].shared {
				shared++
			}
			if toks[0].endLine > lastEnd {
				last, lastEnd = i, toks[0].endLine
			}
		}
		keys[i].end = shared
	}
	return keys
}

// A lineToken is a token spanning a number of lines, counting from zero.
type lineToken struct {
	text          string
	line, endLine int
	shared        bool // set by [shareTokens]
}

// scanTokens returns the tokens in src, leaving out those which the rules add
// and remove, and with any others which they rewrite in a canonical form.
func scanTokens(src []byte) []lineToken {
	file := token.NewFileSet().AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)
	var toks []lineToken
	for {
		pos, tok, lit := s.Scan()
		text := cmp.Or(lit, tok.String())
		switch tok {
		case token.EOF:
			return toks
		case token.LPAREN, token.RPAREN, token.COMMA, token.SEMICOLON,
			token.ASSIGN, token.DEFINE, token.VAR, token.CONST, token.IMPORT:
			continue
		case token.COMMENT:
			text = "//" + strings.Map(func(r rune) rune {
				if unicode.IsLetter(r) || unicode.IsNumber(r) {
					return r
				}
				return -1
			}, lit)
		case token.INT:
			if rest, ok := strings.CutPrefix(lit, "0o"); ok {
				text = "0" + rest
			}
		}
		line := file.PositionFor(pos, false).Line - 1
		toks = append(toks, lineToken{text: text, line: line, endLine: line + strings.Count(lit, "\n")})
	}
}

// maxTokenEdits is how many tokens [shareTokens] lets two files differ by.
// Its time grows with that number, and its memory with its square,
// which is about 16 megabytes at this limit.
const maxTokenEdits = 2000

// shareTokens marks the tokens in the longest common subsequence of x and y,
// as per Myers' greedy algorithm, which is quick for few changes.
// It gives up if they differ by more than [maxTokenEdits].
func shareTokens(x, y []lineToken) bool {
	for len(x) > 0 && len(y) > 0 && x[0].text == y[0].text {
		x[0].shared, y[0].shared = true, true
		x, y = x[1:], y[1:]
	}
	for len(x) > 0 && len(y) > 0 && x[len(x)-1].text == y[len(y)-1].text {
		x[len(x)-1].shared, y[len(y)-1].shared = true, true
		x, y = x[:len(x)-1], y[:len(y)-1]
	}
	if max(len(x)-len(y), len(y)-len(x)) > maxTokenEdits {
		return false
	}

	// trace[d][c] is the furthest index in x which can be reached by skipping
	// d tokens, c of them in x and d-c in y, where all others are shared.
	// The index in y is then d-2*c more.
	var trace [][]int
	// skip returns the index in x right after the last of those d tokens,
	// and how many of the others are in x.
	skip := func(d, c int) (i, prevC int) {
		if d == 0 {
			return 0, 0
		}
		prev := trace[d-1]
		if c == 0 || (c < d && prev[c-1] < prev[c]) {
			return prev[c], c
		}
		return prev[c-1] + 1, c - 1
	}
search:
	for d := 0; ; d++ {
		if d > maxTokenEdits {
			return false
		}
		furthest := make([]int, d+1)
		for c := range furthest {
			i, _ := skip(d, c)
			j := i + d - 2*c
			for i < len(x) && j < len(y) && x[i].text == y[j].text {
				i++
				j++
			}
			if i == len(x) && j == len(y) {
				break search
			}
			furthest[c] = i
		}
		trace = append(trace, furthest)
	}

	// Walk back from the end, marking the shared tokens after each skipped one.
	i, j := len(x), len(y)
	c := (len(trace) + i - j) / 2
	for d := len(trace); d >= 0; d-- {
		start, prevC := skip(d, c)
		for i > start {
			i--
			j--
			x[i].shared, y[j].shared = true, true
		}
		if prevC < c {
			i--
		} else {
			j--
		}
		c = prevC
	}
	return true
}

// A pair is a pair of values tracked for both the x and y side of a diff.
// It is typically a pair of line indexes.
type pair struct{ x, y int }

// tgs returns the pairs of indexes of the longest common subsequence
// of unique lines in x and y, where a unique line is one that appears
// once in x and once in y.
//
// The longest common subsequence algorithm is as described in
// Thomas G. Szymanski, “A Special Case of the Maximal Common
// Subsequence Problem,” Princeton TR #170 (January 1975),
// available at https://research.swtch.com/tgs170.pdf.
func tgs(x, y []lineKey) []pair {
	// Count the number of times each string appears in a and b.
	// We only care about 0, 1, many, counted as 0, -1, -2
	// for the x side and 0, -4, -8 for the y side.
	// Using negative numbers now lets us distinguish positive line numbers later.
	m := make(map[lineKey]int)
	for _, s := range x {
		if c := m[s]; c > -2 {
			m[s] = c - 1
		}
	}
	for _, s := range y {
		if c := m[s]; c > -8 {
			m[s] = c - 4
		}
	}

	// Now unique strings can be identified by m[s] = -1+-4.
	//
	// Gather the indexes of those strings in x and y, building:
	//	xi[i] = increasing indexes of unique strings in x.
	//	yi[i] = increasing indexes of unique strings in y.
	//	inv[i] = index j such that x[xi[i]] = y[yi[j]].
	var xi, yi, inv []int
	for i, s := range y {
		if m[s] == -1+-4 {
			m[s] = len(yi)
			yi = append(yi, i)
		}
	}
	for i, s := range x {
		if j, ok := m[s]; ok && j >= 0 {
			xi = append(xi, i)
			inv = append(inv, j)
		}
	}

	// Apply Algorithm A from Szymanski's paper.
	// In those terms, A = J = inv and B = [0, n).
	// We add sentinel pairs {0,0}, and {len(x),len(y)}
	// to the returned sequence, to help the processing loop.
	J := inv
	n := len(xi)
	T := make([]int, n)
	L := make([]int, n)
	for i := range T {
		T[i] = n + 1
	}
	for i := range n {
		k := sort.Search(n, func(k int) bool {
			return T[k] >= J[i]
		})
		T[k] = J[i]
		L[i] = k + 1
	}
	k := 0
	for _, v := range L {
		if k < v {
			k = v
		}
	}
	seq := make([]pair, 2+k)
	seq[1+k] = pair{len(x), len(y)} // sentinel at end
	lastj := n
	for i := n - 1; i >= 0; i-- {
		if L[i] == k && J[i] < lastj {
			seq[k] = pair{xi[i], yi[J[i]]}
			k--
		}
	}
	seq[0] = pair{0, 0} // sentinel at start
	return seq
}
