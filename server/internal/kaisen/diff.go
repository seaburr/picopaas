package kaisen

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// What changed between two sets of files, as a unified diff. Ports of Python's difflib, whose choices people see on the build
// page, and of diff in app/kaisen/snapshots.py.

const (
	diffFile   = 20 << 10  // of one file's diff
	diffAll    = 200 << 10 // of all of them
	diffLines  = 5000      // of either side: comparing takes the square of the lines at worst
	diffBudget = 5 * time.Second
	diffAround = 3
)

type block struct{ a, b, n int }

type matcher struct {
	a, b    []string
	where   map[string][]int // the lines of b, without those that are everywhere
	popular map[string]bool
}

func newMatcher(a, b []string) *matcher {
	m := &matcher{a: a, b: b, where: map[string][]int{}, popular: map[string]bool{}}
	for i, s := range b {
		m.where[s] = append(m.where[s], i)
	}
	if n := len(b); n >= 200 {
		for s, at := range m.where {
			if len(at) > n/100+1 {
				m.popular[s] = true
				delete(m.where, s)
			}
		}
	}
	return m
}

// longest finds the longest stretch that a[alo:ahi] and b[blo:bhi] share, the first of them if there are more.
func (m *matcher) longest(alo, ahi, blo, bhi int) block {
	best := block{alo, blo, 0}
	before := map[int]int{}
	for i := alo; i < ahi; i++ {
		now := map[int]int{}
		for _, j := range m.where[m.a[i]] {
			if j < blo {
				continue
			}
			if j >= bhi {
				break
			}
			k := before[j-1] + 1
			if now[j] = k; k > best.n {
				best = block{i - k + 1, j - k + 1, k}
			}
		}
		before = now
	}
	// lines that are everywhere may only make it longer
	for best.a > alo && best.b > blo && m.a[best.a-1] == m.b[best.b-1] {
		best = block{best.a - 1, best.b - 1, best.n + 1}
	}
	for best.a+best.n < ahi && best.b+best.n < bhi && m.a[best.a+best.n] == m.b[best.b+best.n] {
		best.n++
	}
	return best
}

func (m *matcher) blocks() []block {
	type span struct{ alo, ahi, blo, bhi int }
	queue := []span{{0, len(m.a), 0, len(m.b)}}
	var found []block
	for len(queue) > 0 {
		q := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		x := m.longest(q.alo, q.ahi, q.blo, q.bhi)
		if x.n == 0 {
			continue
		}
		found = append(found, x)
		if q.alo < x.a && q.blo < x.b {
			queue = append(queue, span{q.alo, x.a, q.blo, x.b})
		}
		if x.a+x.n < q.ahi && x.b+x.n < q.bhi {
			queue = append(queue, span{x.a + x.n, q.ahi, x.b + x.n, q.bhi})
		}
	}
	slices.SortFunc(found, func(x, y block) int { return x.a - y.a })
	var out []block
	for _, x := range found {
		if n := len(out); n > 0 && out[n-1].a+out[n-1].n == x.a && out[n-1].b+out[n-1].n == x.b {
			out[n-1].n += x.n
		} else {
			out = append(out, x)
		}
	}
	return append(out, block{len(m.a), len(m.b), 0})
}

// hunkPart keeps, replaces, deletes or adds the lines a[a1:a2] and b[b1:b2].
type hunkPart struct {
	same           bool
	a1, a2, b1, b2 int
}

func (m *matcher) hunks() (out [][]hunkPart) {
	var all []hunkPart
	i, j := 0, 0
	for _, x := range m.blocks() {
		if i < x.a || j < x.b {
			all = append(all, hunkPart{false, i, x.a, j, x.b})
		}
		if i, j = x.a+x.n, x.b+x.n; x.n > 0 {
			all = append(all, hunkPart{true, x.a, i, x.b, j})
		}
	}
	if len(all) == 0 {
		return nil
	}
	if s := &all[0]; s.same {
		s.a1, s.b1 = max(s.a1, s.a2-diffAround), max(s.b1, s.b2-diffAround)
	}
	if s := &all[len(all)-1]; s.same {
		s.a2, s.b2 = min(s.a2, s.a1+diffAround), min(s.b2, s.b1+diffAround)
	}
	var group []hunkPart
	for _, s := range all {
		if s.same && s.a2-s.a1 > 2*diffAround {
			group = append(group, hunkPart{true, s.a1, min(s.a2, s.a1+diffAround), s.b1, min(s.b2, s.b1+diffAround)})
			out, group = append(out, group), nil
			s.a1, s.b1 = max(s.a1, s.a2-diffAround), max(s.b1, s.b2-diffAround)
		}
		group = append(group, s)
	}
	if len(group) > 0 && !(len(group) == 1 && group[0].same) {
		out = append(out, group)
	}
	return out
}

func unified(a, b []string, from, to string) string {
	var out strings.Builder
	line := func(mark, s string) {
		if out.WriteString(mark + s); !strings.HasSuffix(s, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
	span := func(from, to int) string {
		switch n := to - from; n {
		case 0:
			return fmt.Sprintf("%d,0", from)
		case 1:
			return fmt.Sprint(from + 1)
		default:
			return fmt.Sprintf("%d,%d", from+1, n)
		}
	}
	for i, h := range newMatcher(a, b).hunks() {
		if i == 0 {
			line("--- ", from+"\n")
			line("+++ ", to+"\n")
		}
		last := h[len(h)-1]
		line("@@ ", "-"+span(h[0].a1, last.a2)+" +"+span(h[0].b1, last.b2)+" @@\n")
		for _, s := range h {
			for _, x := range a[s.a1:s.a2] {
				if s.same {
					line(" ", x)
				} else {
					line("-", x)
				}
			}
			for _, x := range b[s.b1:s.b2] {
				if !s.same {
					line("+", x)
				}
			}
		}
	}
	return out.String()
}

// Changed is one file's diff.
type Changed struct{ Path, Diff string }

// Diff is what two sets of files don't share.
type Diff struct {
	Added, Removed []string
	Changed        []Changed
	Truncated      bool
}

// Compare compares two sets of files. Secrets are hidden before anything is compared, so a diff never shows one.
func Compare(old, now map[string]string, hide *Mask) Diff {
	d := Diff{Added: []string{}, Removed: []string{}, Changed: []Changed{}}
	var both []string
	for _, p := range slices.Sorted(maps.Keys(now)) {
		if was, ok := old[p]; !ok {
			d.Added = append(d.Added, p)
		} else if was != now[p] {
			both = append(both, p)
		}
	}
	for _, p := range slices.Sorted(maps.Keys(old)) {
		if _, ok := now[p]; !ok {
			d.Removed = append(d.Removed, p)
		}
	}
	total, start := 0, time.Now()
	for _, p := range both {
		text := ""
		if total >= diffAll || time.Since(start) > diffBudget {
			d.Truncated = true
		} else if a, b := lines(hide.Hide(old[p])), lines(hide.Hide(now[p])); max(len(a), len(b)) > diffLines {
			d.Truncated = true
			text = "... file has too many lines to diff here\n"
		} else {
			if text = unified(a, b, "a/"+p, "b/"+p); len(text) > diffFile {
				text = cutBytes(text, diffFile) + "\n... diff truncated\n"
			}
			total += len(text)
		}
		d.Changed = append(d.Changed, Changed{p, text})
	}
	return d
}

// cutBytes keeps the first n bytes, without half a character at the end.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
