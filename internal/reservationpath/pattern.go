// Package reservationpath compares repository-relative reservation patterns.
// It does not inspect the filesystem: a reservation protects future files too.
package reservationpath

import (
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	maxPatternBytes  = 4096
	maxProductStates = 65536
	maxRangeChecks   = 1 << 20
)

// FoldCase: on macOS and Windows patterns compare case-insensitively, as the
// Rust Agent Mail server compiles them there and as the Python server's
// guard does under git's core.ignorecase, which those filesystems default to.
const FoldCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

type span struct{ lo, hi rune }
type edge struct {
	to    int
	chars []span // nil is an epsilon transition; an empty non-nil set matches nothing.
}
type node struct {
	edges  []edge
	accept bool
}
type machine struct{ nodes []node }

var (
	anyRune     = []span{{1, 0xd7ff}, {0xe000, utf8.MaxRune}}
	segmentRune = []span{{1, '/' - 1}, {'/' + 1, 0xd7ff}, {0xe000, utf8.MaxRune}}
	slashRune   = []span{{'/', '/'}}
)

// MayOverlap reports whether two reservations may protect a common path.
// Patterns use path.Match's *, ?, escapes and [^a-z] classes, plus ** across
// directories, **/ for zero or more directory components, and {a,b}
// alternation (balanced braces, which may nest; an unbalanced brace is a
// filename character). On macOS and Windows letters match either case.
//
// A glob without '/' (such as "*.go") applies to basenames at any depth. A
// leading "./" anchors a pattern at the root instead ("./*.go" names root
// entries only) and is not part of the path. A literal reservation protects
// both its exact path and descendants (for example, "src"); Escape makes any
// path one.
//
// Invalid, oversized or excessively complex patterns conservatively overlap.
// A false result is therefore evidence of disjointness, not a failed parse or
// a search budget exhaustion. Empty strings do not describe reservations.
// This is read-only planning evidence, not an atomic reservation or a release
// authorization. In particular, callers must never use it to broaden releases.
func MayOverlap(a, b string) bool {
	return overlap(a, b, FoldCase)
}

// Escape returns the literal reservation of the path name: a pattern whose
// glob characters, and any leading "./", are filename characters, so it
// protects exactly name and its descendants.
func Escape(name string) string {
	var b strings.Builder
	if strings.HasPrefix(name, "./") {
		b.WriteByte('\\')
	}
	for _, r := range name {
		switch r {
		case '\\', '*', '?', '[', '{':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func overlap(a, b string, fold bool) bool {
	if a == "" || b == "" {
		return false
	}
	left, ok := compile(a, fold)
	if !ok {
		return true
	}
	right, ok := compile(b, fold)
	if !ok {
		return true
	}
	return intersect(left, right)
}

// Matches checks one concrete path against a reservation. Unlike MayOverlap,
// glob metacharacters in name are always literal filename characters, and so
// is a leading "./". Invalid patterns and exhausted bounds fail closed just as
// they do in MayOverlap. Neither input is trimmed: whitespace is part of a
// filename, not syntax.
func Matches(pattern, name string) bool {
	return matches(pattern, name, FoldCase)
}

func matches(pattern, name string, fold bool) bool {
	if pattern == "" || name == "" {
		return false
	}
	left, ok := compile(pattern, fold)
	if !ok || len(name) > maxPatternBytes || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return true
	}
	right := machine{nodes: []node{{}}}
	at := 0
	for _, r := range name {
		at = right.character(at, []span{{r, r}})
	}
	right.nodes[at].accept = true
	return intersect(left, right)
}

func (m *machine) next() int {
	m.nodes = append(m.nodes, node{})
	return len(m.nodes) - 1
}

func (m *machine) character(from int, chars []span) int {
	next := m.next()
	m.nodes[from].edges = append(m.nodes[from].edges, edge{to: next, chars: chars})
	return next
}

func (m *machine) star(from int, chars []span) int {
	next := m.next()
	m.nodes[from].edges = append(m.nodes[from].edges, edge{to: from, chars: chars}, edge{to: next})
	return next
}

// directories accepts an optional prefix ending at a directory separator.
// The slash belongs to the optional group, so **/ cannot swallow an arbitrary
// filename prefix. Absolute and repeated separators remain representable too.
func (m *machine) directories(from int) int {
	next := m.next()
	inside := m.next()
	m.nodes[from].edges = append(m.nodes[from].edges, edge{to: next}, edge{to: inside})
	m.nodes[inside].edges = append(m.nodes[inside].edges,
		edge{to: inside, chars: anyRune}, edge{to: next, chars: slashRune})
	return next
}

// compiler builds one pattern's machine.
type compiler struct {
	m    *machine
	p    []rune
	fold bool
	glob bool // the pattern used glob syntax
}

func compile(pattern string, fold bool) (machine, bool) {
	m := machine{nodes: []node{{}}}
	if len(pattern) > maxPatternBytes || !utf8.ValidString(pattern) || strings.ContainsRune(pattern, 0) {
		return m, false
	}
	text := pattern
	rooted := false
	for strings.HasPrefix(text, "./") {
		text, rooted = text[2:], true
	}
	if text == "" {
		text = "**" // "./" alone reserves the root: everything under it.
	}
	// Reserve state zero as the start. For a basename glob it will acquire
	// a recursive-directory alternative after we know whether syntax is glob.
	start := m.next()
	m.nodes[0].edges = append(m.nodes[0].edges, edge{to: start})
	c := compiler{m: &m, p: []rune(text), fold: fold}
	at, i, _, ok := c.sequence(start, 0, true, false)
	if !ok || i != len(c.p) {
		return m, false
	}
	m.nodes[at].accept = true
	if c.glob && !rooted && !strings.ContainsRune(text, '/') {
		prefix := m.directories(0)
		m.nodes[prefix].edges = append(m.nodes[prefix].edges, edge{to: start})
	}
	if !c.glob {
		// The exact literal remains accepted as well as its subtree. Avoid a
		// duplicate slash for an explicitly directory-shaped reservation.
		if !strings.HasSuffix(text, "/") {
			at = m.character(at, slashRune)
		}
		at = m.star(at, anyRune)
		m.nodes[at].accept = true
	}
	return m, true
}

// literal consumes the filename character r (either case when folding).
func (c *compiler) literal(from int, r rune) int {
	chars := []span{{r, r}}
	if c.fold {
		chars = foldSpans(chars)
	}
	return c.m.character(from, chars)
}

// sequence compiles c.p from i to its end, or, inside an alternative, to the
// ',' or '}' that ends the alternative, whose index it returns. atSegment
// reports whether the text before i ends a directory component, where **/
// spans directories; the result reports the same at the end.
func (c *compiler) sequence(at, i int, atSegment, inAlternative bool) (int, int, bool, bool) {
	p := c.p
	for i < len(p) {
		switch p[i] {
		case ',', '}':
			if inAlternative {
				return at, i, atSegment, true
			}
			at, atSegment = c.literal(at, p[i]), false
			i++
		case '\\':
			i++
			if i == len(p) {
				return at, i, atSegment, false
			}
			at, atSegment = c.literal(at, p[i]), p[i] == '/'
			i++
		case '*':
			c.glob = true
			begin := i
			for i < len(p) && p[i] == '*' {
				i++
			}
			switch {
			case i-begin >= 2 && atSegment && i < len(p) && p[i] == '/':
				at = c.m.directories(at)
				i++
			case i-begin >= 2:
				at, atSegment = c.m.star(at, anyRune), false
			default:
				at, atSegment = c.m.star(at, segmentRune), false
			}
		case '?':
			c.glob = true
			at, atSegment = c.m.character(at, segmentRune), false
			i++
		case '[':
			c.glob = true
			chars, end, ok := characterClass(p, i+1, c.fold)
			if !ok {
				return at, i, atSegment, false
			}
			at, atSegment = c.m.character(at, chars), false
			i = end
		case '{':
			closing, ok := braceEnd(p, i)
			if !ok {
				// An unbalanced brace is a filename character.
				at, atSegment = c.literal(at, '{'), false
				i++
				continue
			}
			c.glob = true
			join := c.m.next()
			endSegment := false
			for j := i + 1; ; {
				end, stop, segment, ok := c.sequence(at, j, atSegment, true)
				if !ok {
					return at, stop, atSegment, false
				}
				c.m.nodes[end].edges = append(c.m.nodes[end].edges, edge{to: join})
				// Where any alternative ends a directory component, **/
				// may span directories: the wider reading fails closed.
				endSegment = endSegment || segment
				if stop >= closing {
					break
				}
				j = stop + 1
			}
			at, i, atSegment = join, closing+1, endSegment
		default:
			at, atSegment = c.literal(at, p[i]), p[i] == '/'
			i++
		}
	}
	return at, i, atSegment, !inAlternative
}

// braceEnd returns the index of the '}' that closes the '{' at p[i], skipping
// escapes, character classes and nested groups, and false when it is never
// closed.
func braceEnd(p []rune, i int) (int, bool) {
	depth := 0
	for j := i; j < len(p); j++ {
		switch p[j] {
		case '\\':
			j++
		case '[':
			if _, end, ok := characterClass(p, j+1, false); ok {
				j = end - 1
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return j, true
			}
		}
	}
	return 0, false
}

func characterClass(p []rune, i int, fold bool) ([]span, int, bool) {
	negated := i < len(p) && p[i] == '^'
	if negated {
		i++
	}
	chars := make([]span, 0)
	count := 0
	read := func() (rune, bool) {
		if i >= len(p) || p[i] == ']' || p[i] == '-' {
			return 0, false
		}
		if p[i] == '\\' {
			i++
			if i == len(p) {
				return 0, false
			}
		}
		r := p[i]
		i++
		return r, true
	}
	for i < len(p) {
		if p[i] == ']' && count > 0 {
			chars = mergeSpans(chars)
			if fold {
				// Fold before negating: [^a] excludes A as well.
				chars = foldSpans(chars)
			}
			if negated {
				inverse := make([]span, 0, len(chars)+1)
				low := rune(1)
				for _, s := range chars {
					if low < s.lo {
						inverse = append(inverse, span{low, s.lo - 1})
					}
					low = s.hi + 1
				}
				if low <= utf8.MaxRune {
					inverse = append(inverse, span{low, utf8.MaxRune})
				}
				chars = inverse
			}
			return chars, i + 1, true
		}
		lo, ok := read()
		if !ok {
			break
		}
		hi := lo
		if i < len(p) && p[i] == '-' {
			i++
			hi, ok = read()
			if !ok {
				break
			}
		}
		if lo <= hi {
			chars = append(chars, span{lo, hi})
		}
		count++
	}
	return nil, 0, false
}

func mergeSpans(chars []span) []span {
	sort.Slice(chars, func(i, j int) bool { return chars[i].lo < chars[j].lo })
	out := chars[:0]
	for _, s := range chars {
		if len(out) > 0 && s.lo <= out[len(out)-1].hi+1 {
			if s.hi > out[len(out)-1].hi {
				out[len(out)-1].hi = s.hi
			}
		} else {
			out = append(out, s)
		}
	}
	return out
}

// foldableRunes lists, in order, every rune with another case under Unicode
// simple case folding: the members of each unicode.CaseRanges orbit, which
// also reaches runes such as ß that only another case maps to.
var foldableRunes = sync.OnceValue(func() []rune {
	var runes []rune
	for _, cr := range unicode.CaseRanges {
		for r := rune(cr.Lo); r <= rune(cr.Hi); r++ {
			for o := unicode.SimpleFold(r); o != r; o = unicode.SimpleFold(o) {
				runes = append(runes, r, o)
			}
		}
	}
	slices.Sort(runes)
	return slices.Compact(runes)
})

// foldSpans closes chars under simple case folding. The result is never nil:
// an empty class must stay an edge that matches nothing, not an epsilon.
func foldSpans(chars []span) []span {
	runes := foldableRunes()
	out := append(make([]span, 0, len(chars)), chars...)
	for _, s := range chars {
		k := sort.Search(len(runes), func(i int) bool { return runes[i] >= s.lo })
		for ; k < len(runes) && runes[k] <= s.hi; k++ {
			for o := unicode.SimpleFold(runes[k]); o != runes[k]; o = unicode.SimpleFold(o) {
				out = append(out, span{o, o})
			}
		}
	}
	return mergeSpans(out)
}

// intersect explores pairs of NFA states, not concrete filenames or possible
// wildcard expansions. Epsilon transitions advance either side independently;
// consuming transitions advance both only if their character sets intersect.
func intersect(a, b machine) bool {
	type pair struct{ a, b int }
	queue := []pair{{}}
	seen := map[pair]bool{{}: true}
	budget := maxRangeChecks
	add := func(p pair) {
		if !seen[p] {
			seen[p] = true
			queue = append(queue, p)
		}
	}
	for head := 0; head < len(queue); head++ {
		if len(queue) > maxProductStates || budget <= 0 {
			return true // Unverified is never disjoint.
		}
		p := queue[head]
		left, right := a.nodes[p.a], b.nodes[p.b]
		if left.accept && right.accept {
			return true
		}
		for _, e := range left.edges {
			if e.chars == nil {
				add(pair{e.to, p.b})
			}
		}
		for _, e := range right.edges {
			if e.chars == nil {
				add(pair{p.a, e.to})
			}
		}
		for _, l := range left.edges {
			if l.chars == nil {
				continue
			}
			for _, r := range right.edges {
				if r.chars == nil {
					continue
				}
				for i, j := 0, 0; i < len(l.chars) && j < len(r.chars); {
					budget--
					if budget <= 0 {
						return true
					}
					if l.chars[i].hi < r.chars[j].lo {
						i++
					} else if r.chars[j].hi < l.chars[i].lo {
						j++
					} else {
						add(pair{l.to, r.to})
						break
					}
				}
			}
		}
	}
	return false
}
