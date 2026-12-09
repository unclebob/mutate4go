package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/unclebob/mutate4go/internal/cli"
	"github.com/unclebob/mutate4go/internal/gocache"
)

// The runner points GOCACHEPROG at os.Executable(), which under go test is
// this test binary: it must serve the cache instead of rerunning the tests.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == gocache.Arg {
		if err := gocache.Serve(os.Stdin, os.Stdout, os.Args[2], os.Args[3]); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const calcSource = `package calc

func Clamp(x, lo, hi int) int {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

func IsAdult(age int) bool {
	return age >= 18
}

func Sum(xs []int) int {
	total := 0
	for _, x := range xs {
		total = total + x
	}
	return total
}

func Both(a, b bool) bool {
	return a && b || false
}

// The switched + needs a number, so this site cannot stay in the schema;
// its textual mutant (n - "!") does not compile either.
func Greet(n string) string {
	return n + "!"
}

func Spin(n int) int {
	for i := 0; i != n; i = i + 1 {
	}
	return n
}
`

const calcTest = `package calc

import "testing"

func TestCalc(t *testing.T) {
	if Clamp(5, 0, 10) != 5 || Clamp(-1, 0, 10) != 0 || Clamp(11, 0, 10) != 10 {
		t.Fatal("clamp")
	}
	if !IsAdult(20) || IsAdult(10) {
		t.Fatal("adult")
	}
	if Sum([]int{1, 2, 3}) != 6 {
		t.Fatal("sum")
	}
	if !Both(true, true) || Both(true, false) {
		t.Fatal("both")
	}
	if Greet("a") != "a!" {
		t.Fatal("greet")
	}
	if Spin(3) != 3 {
		t.Fatal("spin")
	}
}
`

func calcModule(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go tool not available")
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/calc\n\ngo 1.21\n")
	writeFile(t, filepath.Join(root, "calc", "calc.go"), calcSource)
	writeFile(t, filepath.Join(root, "calc", "calc_test.go"), calcTest)
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Dir(CoverageProfile())
	t.Cleanup(func() { _ = os.RemoveAll(cache) })
	t.Cleanup(func() { _ = os.Chdir(previous) })
	return root
}

func mutateReport(t *testing.T, args ...string) report {
	t.Helper()
	reportPath := filepath.Join(t.TempDir(), "report.json")
	base := []string{"calc/calc.go", "--report-json", reportPath}
	if !strings.Contains(strings.Join(args, " "), "--lines") {
		base = append(base, "--mutate-all")
	}
	options := cli.ValidateArgs(append(base, args...))
	if options.Error != "" {
		t.Fatal(options.Error)
	}
	if err := Run(options); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var r report
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func statuses(r report) map[string]string {
	out := map[string]string{}
	for _, m := range r.Mutants {
		out[strconv.Itoa(m.Line)+":"+strconv.Itoa(m.Column)+" "+m.Description] = m.Status
	}
	return out
}

func TestSwitchedRunMatchesCompilingEveryMutant(t *testing.T) {
	root := calcModule(t)
	switched := mutateReport(t, "--max-workers", "4")
	compiled := mutateReport(t, "--no-schemata")

	want, got := statuses(compiled), statuses(switched)
	if len(want) == 0 || len(want) != len(got) {
		t.Fatalf("mutant sets differ: %v vs %v", want, got)
	}
	for key, status := range want {
		if got[key] != status {
			t.Errorf("%s: compiled=%s switched=%s", key, status, got[key])
		}
	}
	modes := map[string]int{}
	for _, m := range switched.Mutants {
		modes[m.Mode]++
	}
	if modes[ModeSwitched] == 0 {
		t.Fatalf("no mutant ran switched: %v", modes)
	}
	if modes[ModeCompiled] == 0 || modes[ModeSwitched] < modes[ModeCompiled] {
		t.Fatalf("one unswitchable site should not abandon the schema: %v", modes)
	}
	if switched.Summary[StatusInvalid] != 1 {
		t.Fatalf("expected the string + mutant to be invalid: %v", switched.Summary)
	}
	if switched.Summary[StatusSurvived] == 0 || switched.Summary[StatusKilled] == 0 || switched.Summary[StatusTimeout] == 0 {
		t.Fatalf("expected killed, survived and timed-out mutants: %v", switched.Summary)
	}
	content, err := os.ReadFile(filepath.Join(root, "calc", "calc.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(content), calcSource) || !strings.Contains(string(content), "mutate4go-manifest-begin") {
		t.Fatalf("source changed beyond the manifest footer:\n%s", content)
	}
	if _, err := os.Stat(filepath.Join(root, "target")); !os.IsNotExist(err) {
		t.Fatalf("run left a target directory in the project: %v", err)
	}
}

func TestManifestDirLeavesSourceUntouched(t *testing.T) {
	root := calcModule(t)
	dir := filepath.Join(t.TempDir(), "manifests")
	mutateReport(t, "--manifest-dir", dir, "--lines", "14")
	content, _ := os.ReadFile(filepath.Join(root, "calc", "calc.go"))
	if string(content) != calcSource {
		t.Fatalf("source was modified:\n%s", content)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("expected one external manifest, got %d", len(entries))
	}
}

// A check that reads the source from disk never sees an overlay; --in-place
// is the way to run such a command faithfully.
func TestInPlaceRunsMixedCommandsFaithfully(t *testing.T) {
	root := calcModule(t)
	r := mutateReport(t, "--lines", "14", "--in-place", "--test-command", "! grep -q '>  *18' calc/calc.go && go test ./...")
	assertInPlaceKill(t, root, r)
}

func TestCommandIgnoringOverlaysFallsBackToInPlace(t *testing.T) {
	root := calcModule(t)
	profile := CoverageProfile()
	writeFile(t, profile, "")
	cover := exec.Command("go", "test", "./...", "-coverprofile="+profile)
	if out, err := cover.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	r := mutateReport(t, "--lines", "14", "--reuse-coverage", "--test-command", "! grep -q '>  *18' calc/calc.go")
	assertInPlaceKill(t, root, r)
}

func assertInPlaceKill(t *testing.T, root string, r report) {
	t.Helper()
	for _, m := range r.Mutants {
		if m.Mode != "" && m.Mode != ModeInPlace {
			t.Fatalf("expected in-place mode, got %s", m.Mode)
		}
	}
	if r.Summary[StatusKilled] != 1 {
		t.Fatalf("grep should kill the >= -> > mutant: %v", r.Summary)
	}
	content, _ := os.ReadFile(filepath.Join(root, "calc", "calc.go"))
	if !strings.HasPrefix(string(content), calcSource) || !strings.Contains(string(content), "mutate4go-manifest-begin") {
		t.Fatalf("in-place run did not restore the source and write the manifest:\n%s", content)
	}
}

func TestGeneratedFilesAreRefused(t *testing.T) {
	calcModule(t)
	writeFile(t, "calc/gen.go", "// Code generated by hand. DO NOT EDIT.\n\npackage calc\n\nfunc G() int { return 1 }\n")
	options := cli.ValidateArgs([]string{"calc/gen.go"})
	err := Run(options)
	if err == nil || !strings.Contains(err.Error(), "--allow-generated") {
		t.Fatalf("expected refusal, got %v", err)
	}
}

func TestTimeoutKillsTheWholeProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	result := execute(command{Shell: "sleep 60 & echo $! > " + pidFile + "; wait", Timeout: 300 * time.Millisecond})
	if !result.TimedOut {
		t.Fatalf("expected timeout, got %+v", result)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived the timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCoverageCommandUsesConfiguredTestCommand(t *testing.T) {
	command := coverageCommand("go test ./internal/foo -run TestThing", "/tmp/c.out", "example.com/m/internal/foo")
	expected := "go test ./internal/foo -run TestThing -coverpkg=example.com/m/internal/foo -coverprofile=/tmp/c.out"
	if command != expected {
		t.Fatalf("expected %q, got %q", expected, command)
	}
}

// Without -coverpkg a file exercised only by tests in another package reads
// as uncovered and its mutants are skipped silently.
func TestCoverageCommandMeasuresTheTargetPackageFromEveryTest(t *testing.T) {
	if !strings.Contains(coverageCommand("go test ./...", "c.out", "example.com/m/pkg"), "-coverpkg=example.com/m/pkg") {
		t.Fatal("coverage command omits -coverpkg")
	}
	own := coverageCommand("go test -coverpkg=./a ./...", "c.out", "example.com/m/pkg")
	if strings.Count(own, "-coverpkg") != 1 {
		t.Fatalf("caller's -coverpkg was overridden: %q", own)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestServedFromCacheOnlyLooksAtTheMutatedPackage(t *testing.T) {
	output := "ok  \texample.com/m/other\t(cached)\nok  \texample.com/m/pkg\t0.2s\n"
	if servedFromCache(output, "example.com/m/pkg") {
		t.Fatal("another package's cached result triggered a rerun")
	}
	if !servedFromCache("ok  \texample.com/m/pkg\t(cached)\n", "example.com/m/pkg") {
		t.Fatal("cached result of the mutated package was accepted")
	}
}
