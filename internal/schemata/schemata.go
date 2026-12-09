// Package schemata builds one "mutant schema" of a source file: every selected
// mutation compiled in at once, each behind a run-time switch read from the
// MUTATE4GO_MUTANT environment variable. The package is then compiled once and
// each mutant costs only a test run, instead of a full compile and link.
package schemata

import (
	"fmt"
	"go/parser"
	"go/token"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/unclebob/mutate4go/internal/mutations"
)

const EnvVar = "MUTATE4GO_MUTANT"

// ID is the value of EnvVar that activates the site.
func ID(site mutations.Site) string {
	return strconv.Itoa(site.Index + 1)
}

type span struct {
	start, end int
	site       int
}

type Schema struct {
	Text  string
	spans []span
}

// Generate rewrites content so that each site in sites can be switched on at
// run time. Sites without a Schema, or generic ones when generics is false, are
// left untouched. Line structure is preserved so panics and compiler errors
// keep pointing at the original lines.
func Generate(path, content string, sites []mutations.Site, generics bool) (*Schema, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, content, parser.PackageClauseOnly)
	if err != nil {
		return nil, err
	}
	var enabled []mutations.Site
	for _, site := range sites {
		if site.Schema != nil && (generics || !site.Schema.Generic) {
			enabled = append(enabled, site)
		}
	}
	sort.SliceStable(enabled, func(i, j int) bool {
		a, b := enabled[i].Schema, enabled[j].Schema
		if a.ExprStart != b.ExprStart {
			return a.ExprStart < b.ExprStart
		}
		return a.ExprEnd > b.ExprEnd
	})
	g := &generator{content: content, sites: enabled}
	// The import shares the package clause's line so no line numbers move.
	nameEnd := fset.Position(file.Name.End()).Offset
	g.b.WriteString(content[:nameEnd])
	g.b.WriteString("; import mutate4go_os \"os\"")
	g.render(nameEnd, len(content))
	g.b.WriteString(helpers(generics))
	return &Schema{Text: g.b.String(), spans: g.spans}, nil
}

type generator struct {
	content string
	sites   []mutations.Site
	b       strings.Builder
	spans   []span
}

func (g *generator) render(lo, hi int) {
	pos := lo
	for _, site := range g.sites {
		s := site.Schema
		if s.ExprStart < pos || s.ExprEnd > hi {
			continue
		}
		g.b.WriteString(g.content[pos:s.ExprStart])
		start := g.b.Len()
		g.emit(site)
		g.spans = append(g.spans, span{start: start, end: g.b.Len(), site: site.Index})
		pos = s.ExprEnd
	}
	g.b.WriteString(g.content[pos:hi])
}

func (g *generator) left(s *mutations.Schema) {
	g.b.WriteString("(")
	g.render(s.LeftStart, s.LeftEnd)
	g.b.WriteString(")")
}

// gap keeps the line breaks that sat around the operator, so every later
// line stays where it was. Breaks are only ever emitted right after a comma
// or an operator, where Go never inserts a semicolon.
func (g *generator) gap(s *mutations.Schema) {
	g.b.WriteString(strings.Repeat("\n", strings.Count(g.content[s.LeftEnd:s.RightStart], "\n")))
}

func (g *generator) right(s *mutations.Schema) {
	g.b.WriteString("(")
	g.render(s.RightStart, s.RightEnd)
	g.b.WriteString(")")
}

var helperFor = map[string]string{
	"+": "mutate4goAdd", "-": "mutate4goSub", "*": "mutate4goMul",
	">": "mutate4goGtr", ">=": "mutate4goGeq", "<": "mutate4goLss", "<=": "mutate4goLeq",
	"&&": "mutate4goAnd", "||": "mutate4goOr",
}

func (g *generator) emit(site mutations.Site) {
	s := site.Schema
	id := strconv.Quote(ID(site))
	switch s.Form {
	case mutations.FormBool:
		fmt.Fprintf(&g.b, "(%s != mutate4goOn(%s))", site.Original, id)
	case mutations.FormEqual:
		g.b.WriteString("((")
		g.left(s)
		g.b.WriteString(" " + site.Original + " ")
		g.gap(s)
		g.right(s)
		fmt.Fprintf(&g.b, ") != mutate4goOn(%s))", id)
	case mutations.FormLogic:
		fmt.Fprintf(&g.b, "%s(%s, ", helperFor[site.Original], id)
		g.left(s)
		g.b.WriteString(",")
		g.gap(s)
		g.b.WriteString(" func() bool { return ")
		g.right(s)
		g.b.WriteString(" })")
	case mutations.FormOrdered, mutations.FormArith:
		fmt.Fprintf(&g.b, "%s(%s, ", helperFor[site.Original], id)
		g.left(s)
		g.b.WriteString(",")
		g.gap(s)
		g.b.WriteString(" ")
		g.right(s)
		g.b.WriteString(")")
	case mutations.FormLit:
		fmt.Fprintf(&g.b, "mutate4goLit(%s, %s, %s)", id, site.Original, site.Mutant)
	case mutations.FormLitLike:
		fmt.Fprintf(&g.b, "mutate4goLitLike(%s, %s, %s, %s)", id, g.content[s.PeerStart:s.PeerEnd], site.Original, site.Mutant)
	case mutations.FormLitType:
		fmt.Fprintf(&g.b, "mutate4goLit[%s](%s, %s, %s)", s.TypeText, id, site.Original, site.Mutant)
	default:
		g.b.WriteString(g.content[s.ExprStart:s.ExprEnd])
	}
}

// The switch is read on every call, not cached: go test only keys its result
// cache on environment variables the test binary reads while tests run.
const baseHelpers = `

func mutate4goOn(id string) bool { return mutate4go_os.Getenv("MUTATE4GO_MUTANT") == id }

func mutate4goAnd(id string, a bool, b func() bool) bool {
	if mutate4goOn(id) {
		return a || b()
	}
	return a && b()
}

func mutate4goOr(id string, a bool, b func() bool) bool {
	if mutate4goOn(id) {
		return a && b()
	}
	return a || b()
}
`

const genericHelpers = `
type mutate4goNumber interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64 | ~complex64 | ~complex128
}

type mutate4goOrdered interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64 | ~string
}

func mutate4goAdd[T mutate4goNumber](id string, x, y T) T {
	if mutate4goOn(id) {
		return x - y
	}
	return x + y
}

func mutate4goSub[T mutate4goNumber](id string, x, y T) T {
	if mutate4goOn(id) {
		return x + y
	}
	return x - y
}

func mutate4goMul[T mutate4goNumber](id string, x, y T) T {
	if mutate4goOn(id) {
		return x / y
	}
	return x * y
}

func mutate4goGtr[T mutate4goOrdered](id string, x, y T) bool {
	if mutate4goOn(id) {
		return x >= y
	}
	return x > y
}

func mutate4goGeq[T mutate4goOrdered](id string, x, y T) bool {
	if mutate4goOn(id) {
		return x > y
	}
	return x >= y
}

func mutate4goLss[T mutate4goOrdered](id string, x, y T) bool {
	if mutate4goOn(id) {
		return x <= y
	}
	return x < y
}

func mutate4goLeq[T mutate4goOrdered](id string, x, y T) bool {
	if mutate4goOn(id) {
		return x < y
	}
	return x <= y
}

func mutate4goLit[T mutate4goNumber](id string, original, mutant T) T {
	if mutate4goOn(id) {
		return mutant
	}
	return original
}

func mutate4goLitLike[T mutate4goNumber](id string, _ T, original, mutant T) T {
	if mutate4goOn(id) {
		return mutant
	}
	return original
}
`

func helpers(generics bool) string {
	if generics {
		return baseHelpers + genericHelpers
	}
	return baseHelpers
}

var errorPosition = regexp.MustCompile(`([^\s:]+\.go):(\d+)(?::(\d+))?: (.*)`)

var mentionedID = regexp.MustCompile(`mutate4go\w*\[?[^(]*\]?\("(\d+)"`)

// FailingSites maps compiler errors in output back to the schema sites that
// caused them. Errors name the file under any of paths: the source, or the
// overlay file holding the schema, which is what go build reports when the
// schema reaches it through -overlay. unmapped is true when an error points
// into the file but at no switched site, so the schema as a whole is unusable.
func (s *Schema) FailingSites(output string, paths ...string) (sites map[int]bool, unmapped bool) {
	sites = map[int]bool{}
	lineStarts := []int{0}
	for i, c := range s.Text {
		if c == '\n' {
			lineStarts = append(lineStarts, i+1)
		}
	}
	for _, outLine := range strings.Split(output, "\n") {
		m := errorPosition.FindStringSubmatch(outLine)
		if m == nil || !anySamePath(m[1], paths) {
			continue
		}
		line, _ := strconv.Atoi(m[2])
		if line < 1 || line > len(lineStarts) {
			unmapped = true
			continue
		}
		if m[3] == "" {
			// Some type errors carry no column. The message quotes the helper
			// calls involved; failing that, give up on every site of the line.
			found := false
			for _, id := range mentionedID.FindAllStringSubmatch(m[4], -1) {
				if n, err := strconv.Atoi(id[1]); err == nil {
					sites[n-1] = true
					found = true
				}
			}
			lineEnd := len(s.Text)
			if line < len(lineStarts) {
				lineEnd = lineStarts[line]
			}
			for _, sp := range s.spans {
				if !found && sp.start < lineEnd && sp.end > lineStarts[line-1] {
					sites[sp.site] = true
					found = true
				}
			}
			if !found {
				unmapped = true
			}
			continue
		}
		col, _ := strconv.Atoi(m[3])
		offset := lineStarts[line-1] + col - 1
		best := -1
		for i, sp := range s.spans {
			if offset >= sp.start && offset < sp.end && (best < 0 || sp.end-sp.start < s.spans[best].end-s.spans[best].start) {
				best = i
			}
		}
		if best < 0 {
			// The error is on an unswitched expression whose operands are
			// switched sites; the message quotes their helper calls.
			found := false
			for _, id := range mentionedID.FindAllStringSubmatch(m[4], -1) {
				if n, err := strconv.Atoi(id[1]); err == nil {
					sites[n-1] = true
					found = true
				}
			}
			if !found {
				unmapped = true
			}
			continue
		}
		sites[s.spans[best].site] = true
	}
	return sites, unmapped
}

func anySamePath(reported string, paths []string) bool {
	for _, p := range paths {
		if samePath(reported, p) {
			return true
		}
	}
	return false
}

func samePath(reported, source string) bool {
	clean := func(p string) string {
		p = strings.ReplaceAll(p, "\\", "/")
		for strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") {
			p = p[strings.Index(p, "/")+1:]
		}
		return p
	}
	r, src := clean(reported), clean(source)
	return r == src || strings.HasSuffix(src, "/"+r) || strings.HasSuffix(r, "/"+src)
}
