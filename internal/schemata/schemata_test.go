package schemata

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/unclebob/mutate4go/internal/mutations"
)

const sample = `package main

import "fmt"

type Celsius float64
type Count int64

const limit = 1 + 1

var table = [2]int{0: 1, 1: 0}

func ops(a, b int, f float64, s string, c Count, d Celsius, p *int) []any {
	var out []any
	out = append(out, a+b, a-b, a*b, a > b, a >= b, a < b, a <= b, a == b, a != b)
	out = append(out, a > 0 && b > 1, a < 1 || b == 0, f*2 > 1, s == "x", s < "m")
	out = append(out, c+1, c == 0, d*1 > 0, p != nil && *p > 0, true, false)
	x := 0
	x += 1
	var y Count = 1
	var z int64 = 0
	z = z + 1
	n := 1 << uint(b&3)
	out = append(out, x, y, z, n, s+"y", limit, table)
	if c != 1 {
		out = append(out, "c")
	}
	switch {
	case a > 1:
		out = append(out, "big")
	}
	switch a {
	case 0:
		out = append(out, "zero")
	case 1:
		out = append(out, "one")
	}
	arr := [2]int{0: 1, 1: 0}
	out = append(out, arr, len(s) > 0, f > 0.5, 1.5*f, 1/2.0, float64(a)*1)
	buf := make([]int, 1, 1)
	fixed := [1]int{7}
	out = append(out, a*0, f*0, a/1, a%1, s[1:], fixed[0], buf, len(s[0:]))
	q := a
	q /= 1
	out = append(out, q)
	m := map[string]func() int{"k": func() int { return a + 1 }}
	out = append(out, m["k"](), d == 0, Celsius(1) < d)
	return out
}

func main() {
	vals := []int{-2, -1, 0, 1, 2}
	v := 3
	for _, a := range vals {
		for _, b := range vals {
			if b == 0 {
				continue
			}
			fmt.Println(ops(a, b, float64(a)/2, fmt.Sprint(a), Count(b), Celsius(a), &v)...)
		}
	}
	fmt.Println(ops(1, 1, 0, "x", 0, 0, nil)...)
}
`

func TestSchemaMatchesTextualMutants(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go tool not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.21\n")
	path := filepath.Join(dir, "main.go")
	write(t, path, sample)
	sites, _, err := mutations.DiscoverSource(path, []byte(sample))
	if err != nil {
		t.Fatal(err)
	}

	enabled := append([]mutations.Site(nil), sites...)
	var schema *Schema
	schemaBin := filepath.Join(dir, "schema.bin")
	for attempt := 0; ; attempt++ {
		schema, err = Generate(path, sample, enabled, true)
		if err != nil {
			t.Fatal(err)
		}
		out, ok := buildWith(t, dir, schema.Text, schemaBin)
		if ok {
			break
		}
		failing, unmapped := schema.FailingSites(out, path)
		if unmapped || len(failing) == 0 || attempt > 5 {
			t.Fatalf("schema does not compile and errors are not attributable:\n%s\n%s", out, schema.Text)
		}
		for i := range enabled {
			if failing[enabled[i].Index] {
				enabled[i].Schema = nil
			}
		}
	}
	write(t, path, sample)

	switched := 0
	for _, site := range enabled {
		if site.Schema == nil {
			continue
		}
		mutantBin := filepath.Join(dir, "mutant.bin")
		out, ok := buildWith(t, dir, mutations.Apply(sample, site), mutantBin)
		if !ok {
			t.Errorf("site %d (%s line %d) was switched although its textual mutant does not compile:\n%s", site.Index, site.Description, site.Line, out)
			continue
		}
		want, wantErr := run(mutantBin, "")
		got, gotErr := run(schemaBin, ID(site))
		if want != got || wantErr != gotErr {
			t.Errorf("site %d (%s line %d) differs from its textual mutant\nwant err=%t:\n%s\ngot err=%t:\n%s", site.Index, site.Description, site.Line, wantErr, want, gotErr, got)
		}
		switched++
	}
	write(t, path, sample)
	originalBin := filepath.Join(dir, "original.bin")
	if out, ok := buildWith(t, dir, sample, originalBin); !ok {
		t.Fatal(out)
	}
	want, _ := run(originalBin, "")
	got, _ := run(schemaBin, "")
	if want != got {
		t.Fatalf("schema with no active mutant differs from the original")
	}
	if switched < len(sites)*6/10 {
		t.Fatalf("only %d of %d sites switched", switched, len(sites))
	}
	t.Logf("%d of %d sites switched at run time", switched, len(sites))
}

func TestGenerateKeepsLineNumbers(t *testing.T) {
	src := "package p\n\nfunc F(a, b int) bool {\n\treturn a > b &&\n\t\tb == 0\n}\n\nfunc G() {}\n"
	sites, _, err := mutations.DiscoverSource("p.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := Generate("p.go", src, sites, true)
	if err != nil {
		t.Fatal(err)
	}
	gotLines := bytes.Count([]byte(schema.Text[:bytes.Index([]byte(schema.Text), []byte("func G"))]), []byte("\n"))
	if gotLines != 7 {
		t.Fatalf("func G moved to line %d:\n%s", gotLines+1, schema.Text)
	}
}

func buildWith(t *testing.T, dir, content, out string) (string, bool) {
	t.Helper()
	write(t, filepath.Join(dir, "main.go"), content)
	cmd := exec.Command("go", "build", "-gcflags=-e", "-o", out, ".")
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	return string(output), err == nil
}

func run(bin, id string) (string, bool) {
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), EnvVar+"="+id)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	return stdout.String(), err != nil
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
