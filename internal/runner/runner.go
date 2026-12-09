package runner

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unclebob/mutate4go/internal/cli"
	"github.com/unclebob/mutate4go/internal/coverage"
	"github.com/unclebob/mutate4go/internal/gocache"
	"github.com/unclebob/mutate4go/internal/manifest"
	"github.com/unclebob/mutate4go/internal/mutations"
	"github.com/unclebob/mutate4go/internal/schemata"
)

const (
	StatusKilled   = "killed"
	StatusTimeout  = "timeout"
	StatusSurvived = "survived"
	StatusInvalid  = "invalid"

	ModeSwitched = "switched"
	ModeCompiled = "compiled"
	ModeInPlace  = "in-place"

	minTimeout = 5 * time.Second
)

type Result struct {
	Site     mutations.Site
	Status   string
	Mode     string
	Duration time.Duration
}

func verbosef(options cli.Options, format string, args ...any) {
	if !options.Verbose {
		return
	}
	fmt.Fprintf(os.Stderr, "verbose: "+format+"\n", args...)
}

func resultString(err error) string {
	if err == nil {
		return "ok"
	}
	return fmt.Sprintf("error=%q", err.Error())
}

func optionsSummary(options cli.Options) string {
	return fmt.Sprintf(
		"source=%q scan=%t update_manifest=%t reuse_coverage=%t lines=%s since_last_run=%t mutate_all=%t mutation_warning=%d timeout_factor=%d test_command=%q max_workers=%d report_json=%q manifest_dir=%q allow_generated=%t no_schemata=%t in_place=%t verbose=%t help=%t error=%q",
		options.SourcePath,
		options.Scan,
		options.UpdateManifest,
		options.ReuseCoverage,
		linesSummary(options.Lines),
		options.SinceLastRun,
		options.MutateAll,
		options.MutationWarning,
		options.TimeoutFactor,
		options.TestCommand,
		options.MaxWorkers,
		options.ReportJSON,
		options.ManifestDir,
		options.AllowGenerated,
		options.NoSchemata,
		options.InPlace,
		options.Verbose,
		options.Help,
		options.Error,
	)
}

func linesSummary(lines map[int]bool) string {
	if lines == nil {
		return "all"
	}
	values := make([]int, 0, len(lines))
	for line := range lines {
		values = append(values, line)
	}
	sort.Ints(values)
	parts := make([]string, 0, len(values))
	for _, line := range values {
		parts = append(parts, fmt.Sprint(line))
	}
	return strings.Join(parts, ",")
}

func resultsSummary(results []Result) string {
	counts := map[string]int{}
	for _, result := range results {
		counts[result.Status]++
	}
	return fmt.Sprintf("total=%d killed=%d survived=%d timeout=%d invalid=%d", len(results), counts[StatusKilled], counts[StatusSurvived], counts[StatusTimeout], counts[StatusInvalid])
}

func Run(options cli.Options) (err error) {
	verbosef(options, "run start args=%q options=%s", options.Args, optionsSummary(options))
	defer func() {
		verbosef(options, "run finish result=%s", resultString(err))
	}()
	if options.Help {
		fmt.Print(cli.UsageSummary)
		return nil
	}
	if options.Error != "" {
		return fmt.Errorf("%s\n\n%s", options.Error, cli.UsageSummary)
	}
	// Versions before overlays rewrote the source in place and left a backup
	// when interrupted; recover from that once.
	restored, err := manifest.RestoreBackup(options.SourcePath)
	if err != nil {
		return err
	}
	if restored {
		_ = manifest.CleanupBackup(options.SourcePath)
		fmt.Println("Restored source from backup (previous run was interrupted).")
	}
	if options.Scan {
		return scan(options)
	}
	if options.UpdateManifest {
		return updateManifest(options)
	}
	return Mutate(options)
}

// Scan is kept for callers of the previous API.
func Scan(sourcePath string, warning int, verbose ...bool) error {
	return scan(cli.Options{SourcePath: sourcePath, MutationWarning: warning, Verbose: len(verbose) > 0 && verbose[0]})
}

func scan(options cli.Options) error {
	content, err := os.ReadFile(options.SourcePath)
	if err != nil {
		return err
	}
	clean := manifest.Strip(string(content))
	sites, functions, err := mutations.DiscoverSource(options.SourcePath, []byte(clean))
	if err != nil {
		return err
	}
	previous, hasManifest := loadManifest(options, string(content))
	current := manifest.Build(functions, clean, time.Now())
	changed := manifest.ChangedFunctionIDs(previous, current)
	switchable := 0
	for _, site := range sites {
		if site.Schema != nil {
			switchable++
		}
	}
	fmt.Printf("Mutation scan: %s\n", options.SourcePath)
	if mutations.IsGenerated(options.SourcePath, content) {
		fmt.Println("Generated file: true (mutation runs skip it unless --allow-generated)")
	}
	fmt.Printf("Total mutation sites: %d\n", len(sites))
	fmt.Printf("Changed mutation sites: %d\n", countChangedSites(sites, changed))
	fmt.Printf("Run-time switchable sites: %d\n", switchable)
	fmt.Printf("Manifest exists: %t\n", hasManifest)
	if len(sites) > options.MutationWarning {
		fmt.Printf("Warning: %d mutation sites exceeds threshold %d.\n", len(sites), options.MutationWarning)
	}
	return nil
}

// UpdateManifest is kept for callers of the previous API.
func UpdateManifest(sourcePath string, verbose ...bool) error {
	return updateManifest(cli.Options{SourcePath: sourcePath, Verbose: len(verbose) > 0 && verbose[0]})
}

func updateManifest(options cli.Options) error {
	content, err := os.ReadFile(options.SourcePath)
	if err != nil {
		return err
	}
	clean := manifest.Strip(string(content))
	_, functions, err := mutations.DiscoverSource(options.SourcePath, []byte(clean))
	if err != nil {
		return err
	}
	if err := saveManifest(options, clean, manifest.Build(functions, clean, time.Now())); err != nil {
		return err
	}
	fmt.Println("Updated manifest: " + options.SourcePath)
	return nil
}

func loadManifest(options cli.Options, content string) (*manifest.Manifest, bool) {
	if options.ManifestDir != "" {
		return manifest.LoadExternal(options.ManifestDir, options.SourcePath)
	}
	return manifest.Extract(content)
}

func saveManifest(options cli.Options, clean string, m manifest.Manifest) error {
	if options.ManifestDir != "" {
		return manifest.SaveExternal(options.ManifestDir, options.SourcePath, m)
	}
	embedded, err := manifest.Embed(clean, m)
	if err != nil {
		return err
	}
	return os.WriteFile(options.SourcePath, []byte(embedded), 0o644)
}

func Mutate(options cli.Options) error {
	started := time.Now()
	originalBytes, err := os.ReadFile(options.SourcePath)
	if err != nil {
		return err
	}
	if !options.AllowGenerated && mutations.IsGenerated(options.SourcePath, originalBytes) {
		return fmt.Errorf("%s is generated code (\"Code generated ... DO NOT EDIT\"): survivors there cannot be fixed by editing it; pass --allow-generated to mutate it anyway", options.SourcePath)
	}
	analysis := manifest.Strip(string(originalBytes))
	sites, functions, err := mutations.DiscoverSource(options.SourcePath, []byte(analysis))
	if err != nil {
		return err
	}
	previous, hasManifest := loadManifest(options, string(originalBytes))
	current := manifest.Build(functions, analysis, time.Now())
	changed := manifest.ChangedFunctionIDs(previous, current)
	verbosef(options, "discover sites=%d functions=%d has_manifest=%t changed_functions=%d", len(sites), len(functions), hasManifest, len(changed))

	importPath, err := packageImportPath(options.SourcePath)
	if err != nil {
		verbosef(options, "import path lookup failed: %v", err)
	}
	session, err := newSession(options, analysis)
	if err != nil {
		return err
	}
	session.importPath = importPath
	stop := onInterrupt(session.cleanup)
	defer func() {
		stop()
		session.cleanup()
	}()
	// The coverage build is instrumented and only reused if the same package
	// is mutated again within the cache's five-day trim window, so it goes
	// to the throwaway layer as well.
	profile, err := ensureCoverage(options, importPath, session.coverageEnv())
	if err != nil && session.cacheProg != "" {
		fmt.Println("Note: coverage failed with the build cache layer; retrying with the regular go build cache.")
		session.cacheProg = ""
		profile, err = ensureCoverage(options, importPath, nil)
	}
	if err != nil {
		return err
	}
	covered, uncovered := partitionByCoverage(profile, options.SourcePath, sites)
	effectiveSinceLastRun := options.SinceLastRun || (hasManifest && !options.MutateAll && options.Lines == nil)
	selected := selectSites(covered, options.Lines, effectiveSinceLastRun, changed)
	printHeader(options, sites, covered, uncovered, selected, hasManifest, changed)
	if len(uncovered) > 0 && options.Lines == nil && !effectiveSinceLastRun {
		printUncovered(uncovered)
	}

	var results []Result
	if len(selected) > 0 {
		results, err = session.run(selected)
		// In-place runs must put the source back before the manifest is
		// written into it.
		session.restore()
		if err != nil {
			return err
		}
	}
	if n := session.discardedCache(); n > 0 {
		fmt.Printf("Mutation builds kept out of the go build cache: %d MB\n", n>>20)
	}
	summarize(results, uncovered)
	if options.ReportJSON != "" {
		if err := writeReport(options, results, uncovered, time.Since(started)); err != nil {
			return err
		}
		fmt.Printf("JSON report: %s\n", options.ReportJSON)
	}
	return saveManifest(options, analysis, current)
}

// session holds what one mutation run shares across mutants: a scratch
// directory for overlays, the schema of switched sites, and the timeouts.
type session struct {
	options    cli.Options
	original   string
	dir        string
	importPath string
	legacy     bool
	cacheProg  string
	cacheLayer string

	schemaOverlay string
	switched      map[int]bool

	switchedTimeout time.Duration
	compiledTimeout time.Duration

	restoreOnce sync.Once
}

func newSession(options cli.Options, original string) (*session, error) {
	dir, err := os.MkdirTemp("", "mutate4go-")
	if err != nil {
		return nil, err
	}
	s := &session{options: options, original: original, dir: dir, switched: map[int]bool{}}
	// GOFLAGS is split on spaces, so an overlay path with one cannot be passed.
	if options.InPlace || strings.ContainsAny(dir, " \t") || strings.Contains(os.Getenv("GOFLAGS"), "-overlay") {
		s.legacy = true
	}
	if !options.SharedCache && os.Getenv("GOCACHEPROG") == "" {
		s.cacheLayer = filepath.Join(dir, "buildcache")
		s.cacheProg = buildCacheLayer(s.cacheLayer)
	}
	verbosef(options, "build cache layer=%q", s.cacheProg)
	return s, nil
}

// buildCacheLayer returns a GOCACHEPROG that serves the regular build cache
// read-only with writes going to layer, or "" when that is not possible.
func buildCacheLayer(layer string) string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	var out bytes.Buffer
	if r := execute(command{Shell: "go env GOCACHE", Output: &out, Timeout: time.Minute}); r.Err != nil {
		return ""
	}
	main := strings.TrimSpace(out.String())
	if main == "" || main == "off" || !filepath.IsAbs(main) {
		return ""
	}
	return gocache.Command(exe, main, layer)
}

// discardedCache reports how much the mutation builds wrote to the layer,
// all of which goes away with the session.
func (s *session) discardedCache() int64 {
	var total int64
	if s.cacheLayer == "" {
		return 0
	}
	_ = filepath.WalkDir(s.cacheLayer, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func (s *session) cleanup() {
	if n := s.discardedCache(); n > 0 {
		verbosef(s.options, "discarding %d MB of mutation builds", n>>20)
	}
	s.restore()
	_ = os.RemoveAll(s.dir)
}

// restore puts the original source back after in-place mutation, once.
func (s *session) restore() {
	if !s.legacy {
		return
	}
	s.restoreOnce.Do(func() {
		_ = os.WriteFile(s.options.SourcePath, []byte(s.original), 0o644)
		_ = manifest.CleanupBackup(s.options.SourcePath)
	})
}

func (s *session) run(selected []mutations.Site) ([]Result, error) {
	if err := s.prepare(selected); err != nil {
		return nil, err
	}
	workers := s.options.MaxWorkers
	if workers < 1 || s.legacy {
		if s.legacy && workers > 1 {
			fmt.Println("Note: --max-workers ignored; the test command does not honor go build overlays, so mutants are written in place one at a time.")
		}
		workers = 1
	}
	if workers > len(selected) {
		workers = len(selected)
	}
	return s.runMutants(selected, workers)
}

func (s *session) prepare(selected []mutations.Site) error {
	opts := s.options
	if !s.legacy && !s.overlayHonored() {
		fmt.Println("Note: the test command does not honor go build overlays; falling back to rewriting the source in place.")
		s.legacy = true
	}
	if s.legacy {
		return s.prepareLegacy()
	}

	var cold time.Duration
	switched := 0
	if !opts.NoSchemata {
		var err error
		cold, switched, err = s.buildSchema(selected)
		if err != nil {
			return err
		}
	}
	if switched == 0 {
		out, dur, err := s.baseline(s.writeOverlay("baseline", s.original+"\n// mutate4go baseline\n"))
		if err != nil {
			return fmt.Errorf("baseline failed: %w\n%s", err, out)
		}
		cold = dur
	} else {
		// A second run reuses the schema build, which is what every switched
		// mutant costs.
		_, warm, err := s.baseline(s.schemaOverlay)
		if err != nil {
			return fmt.Errorf("baseline failed: %w", err)
		}
		s.switchedTimeout = timeoutFor(opts.TimeoutFactor, warm)
		verbosef(opts, "warm baseline duration=%s", warm)
	}
	s.compiledTimeout = timeoutFor(opts.TimeoutFactor, cold)
	fmt.Printf("Run-time switched mutants: %d of %d (the rest compile on their own)\n", switched, len(selected))
	verbosef(opts, "timeouts switched=%s compiled=%s", s.switchedTimeout, s.compiledTimeout)
	return nil
}

func timeoutFor(factor int, baseline time.Duration) time.Duration {
	timeout := time.Duration(factor) * baseline
	if timeout < minTimeout {
		timeout = minTimeout
	}
	return timeout
}

// schemaName is distinctive because compiler errors name the overlay file,
// and a project file of the same name must not be mistaken for it.
const schemaName = "mutate4go_schema"

// buildSchema compiles all selected sites into one schema. Sites whose
// switched form does not type-check are dropped from the schema (they still
// run, compiled on their own) and the schema is rebuilt.
func (s *session) buildSchema(selected []mutations.Site) (time.Duration, int, error) {
	generics := moduleGoAtLeast(s.options.SourcePath, 21)
	enabled := append([]mutations.Site(nil), selected...)
	for attempt := 0; attempt < 8; attempt++ {
		count := 0
		for _, site := range enabled {
			if site.Schema != nil && (generics || !site.Schema.Generic) {
				count++
			}
		}
		if count == 0 {
			return 0, 0, nil
		}
		schema, err := schemata.Generate(s.options.SourcePath, s.original, enabled, generics)
		if err != nil {
			return 0, 0, err
		}
		overlay := s.writeOverlay(schemaName, schema.Text)
		out, dur, err := s.baseline(overlay)
		if err == nil {
			s.schemaOverlay = overlay
			for _, site := range enabled {
				if site.Schema != nil && (generics || !site.Schema.Generic) {
					s.switched[site.Index] = true
				}
			}
			verbosef(s.options, "schema build attempt=%d switched=%d duration=%s", attempt+1, count, dur)
			return dur, count, nil
		}
		failing, unmapped := schema.FailingSites(out, s.options.SourcePath, filepath.Join(s.dir, schemaName+".go"))
		verbosef(s.options, "schema build attempt=%d failed failing_sites=%d unmapped=%t", attempt+1, len(failing), unmapped)
		if unmapped || len(failing) == 0 {
			// Not a type error we can pin on a site (for example a test that
			// reads its own source); compile every mutant on its own instead.
			verbosef(s.options, "schema abandoned output:\n%s", out)
			return 0, 0, nil
		}
		for i := range enabled {
			if failing[enabled[i].Index] {
				enabled[i].Schema = nil
			}
		}
	}
	return 0, 0, nil
}

// overlayHonored proves the test command builds through the go command with
// our GOFLAGS: a deliberately broken overlay must make it fail. A command that
// ignores the overlay would otherwise report every mutant as survived.
func (s *session) overlayHonored() bool {
	const canary = "mutate4goCanaryUndefined"
	overlay := s.writeOverlay("canary", s.original+"\nvar _ = "+canary+"\n")
	var out bytes.Buffer
	result := execute(command{Shell: s.options.TestCommand, Env: s.env(overlay, "", true), Output: &out})
	honored := result.Err != nil && strings.Contains(out.String(), canary)
	verbosef(s.options, "overlay canary honored=%t duration=%s", honored, result.Duration)
	if !honored && s.cacheProg != "" && strings.Contains(strings.ToLower(out.String()), "cacheprog") {
		fmt.Println("Note: the build cache layer failed; mutation builds will write to the regular go build cache.")
		s.cacheProg = ""
		return s.overlayHonored()
	}
	return honored
}

func (s *session) prepareLegacy() error {
	if err := manifest.SaveBackup(s.options.SourcePath, s.original); err != nil {
		return err
	}
	if err := os.WriteFile(s.options.SourcePath, []byte(s.original+"\n// mutate4go baseline\n"), 0o644); err != nil {
		return err
	}
	var out bytes.Buffer
	result := execute(command{Shell: s.options.TestCommand, Env: s.env("", "", true), Output: &out})
	if err := os.WriteFile(s.options.SourcePath, []byte(s.original), 0o644); err != nil {
		return err
	}
	if result.Err != nil {
		return fmt.Errorf("baseline failed: %w\n%s", result.Err, out.String())
	}
	s.compiledTimeout = timeoutFor(s.options.TimeoutFactor, result.Duration)
	return nil
}

// baseline runs the unmutated suite through overlay, never from the test
// cache: a cached baseline lasts milliseconds and would make every mutant
// time out.
func (s *session) baseline(overlay string) (string, time.Duration, error) {
	var out bytes.Buffer
	result := execute(command{Shell: s.options.TestCommand, Env: s.env(overlay, "", true), Output: &out})
	verbosef(s.options, "baseline overlay=%q duration=%s result=%s", overlay, result.Duration, resultString(result.Err))
	return out.String(), result.Duration, result.Err
}

func (s *session) writeOverlay(name, content string) string {
	abs, err := filepath.Abs(s.options.SourcePath)
	if err != nil {
		abs = s.options.SourcePath
	}
	file := filepath.Join(s.dir, name+".go")
	_ = os.WriteFile(file, []byte(content), 0o644)
	data, _ := json.Marshal(map[string]map[string]string{"Replace": {abs: file}})
	overlay := filepath.Join(s.dir, name+".json")
	_ = os.WriteFile(overlay, data, 0o644)
	return overlay
}

func (s *session) env(overlay, mutant string, uncached bool) []string {
	base := strings.TrimSpace(os.Getenv("GOFLAGS"))
	flags := []string{}
	if base != "" {
		flags = append(flags, base)
	}
	if overlay != "" {
		flags = append(flags, "-overlay="+overlay)
	}
	// Mutation testing measures the tests; a vet complaint about a mutant is
	// not a test killing it, and vet costs as much as a compile.
	if !strings.Contains(base, "-vet") {
		flags = append(flags, "-vet=off")
	}
	// Report every type error, not the first ten, so one schema rebuild can
	// drop all unswitchable sites.
	if s.importPath != "" && !strings.Contains(base, "-gcflags") {
		flags = append(flags, "-gcflags="+s.importPath+"=-e")
	}
	if uncached {
		flags = append(flags, "-count=1")
	}
	env := append(os.Environ(), "GOFLAGS="+strings.Join(flags, " "))
	if s.cacheProg != "" {
		env = append(env, "GOCACHEPROG="+s.cacheProg)
	}
	return append(env, schemata.EnvVar+"="+mutant)
}

func packageImportPath(sourcePath string) (string, error) {
	dir := filepath.Dir(sourcePath)
	if !filepath.IsAbs(dir) && !strings.HasPrefix(dir, ".") {
		dir = "./" + dir
	}
	var out bytes.Buffer
	result := execute(command{Shell: "go list -e -f '{{.ImportPath}}' " + shellQuote(dir), Output: &out, Timeout: time.Minute})
	if result.Err != nil {
		return "", result.Err
	}
	path := strings.TrimSpace(out.String())
	if path == "" || strings.ContainsAny(path, " \n") {
		return "", fmt.Errorf("unexpected import path %q", path)
	}
	return path, nil
}

// servedFromCache reports whether go test reused a cached result for the
// mutated package. Its tests read the mutant switch while running, which keys
// the cache; a cached result there means the switch was only read during
// package initialization, before go test records environment reads.
// Other packages show "(cached)" legitimately when they never run the site.
func servedFromCache(output, importPath string) bool {
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "ok" && strings.Contains(line, "(cached)") &&
			(importPath == "" || fields[1] == importPath) {
			return true
		}
	}
	return false
}

func (s *session) runMutants(sites []mutations.Site, workers int) ([]Result, error) {
	jobs := make(chan int)
	results := make([]Result, len(sites))
	errs := make(chan error, workers)
	var printMu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range jobs {
				result, output, err := s.runMutant(sites[i], worker)
				if err != nil {
					errs <- err
					return
				}
				results[i] = result
				printMu.Lock()
				fmt.Printf("[%d/%d] %s line %d %s: %s (%s, %s)\n", i+1, len(sites), result.Status, result.Site.Line, result.Site.Description, result.Site.FunctionID, result.Mode, result.Duration.Round(10*time.Millisecond))
				if s.options.Verbose {
					fmt.Fprint(os.Stderr, output)
				}
				printMu.Unlock()
			}
		}(w + 1)
	}
	var firstErr error
	for i := range sites {
		select {
		case jobs <- i:
			continue
		case firstErr = <-errs:
		}
		break
	}
	close(jobs)
	wg.Wait()
	if firstErr == nil {
		select {
		case firstErr = <-errs:
		default:
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return sortResults(results), nil
}

func (s *session) runMutant(site mutations.Site, worker int) (Result, string, error) {
	var out bytes.Buffer
	switch {
	case s.legacy:
		if err := os.WriteFile(s.options.SourcePath, []byte(mutations.Apply(s.original, site)), 0o644); err != nil {
			return Result{}, "", err
		}
		result := execute(command{Shell: s.options.TestCommand, Env: s.env("", "", false), Timeout: s.compiledTimeout, Output: &out})
		if err := os.WriteFile(s.options.SourcePath, []byte(s.original), 0o644); err != nil {
			return Result{}, "", err
		}
		return Result{Site: site, Mode: ModeInPlace, Status: classify(result, out.String(), true), Duration: result.Duration}, out.String(), nil
	case s.switched[site.Index]:
		id := schemata.ID(site)
		result := execute(command{Shell: s.options.TestCommand, Env: s.env(s.schemaOverlay, id, false), Timeout: s.switchedTimeout, Output: &out})
		total := result.Duration
		if result.Err == nil && servedFromCache(out.String(), s.importPath) {
			out.Reset()
			result = execute(command{Shell: s.options.TestCommand, Env: s.env(s.schemaOverlay, id, true), Timeout: s.switchedTimeout, Output: &out})
			total += result.Duration
		}
		return Result{Site: site, Mode: ModeSwitched, Status: classify(result, out.String(), false), Duration: total}, out.String(), nil
	default:
		overlay := s.writeOverlay(fmt.Sprintf("mutant-%d", worker), mutations.Apply(s.original, site))
		result := execute(command{Shell: s.options.TestCommand, Env: s.env(overlay, "", false), Timeout: s.compiledTimeout, Output: &out})
		return Result{Site: site, Mode: ModeCompiled, Status: classify(result, out.String(), true), Duration: result.Duration}, out.String(), nil
	}
}

var buildFailure = regexp.MustCompile(`\[build failed\]|\[setup failed\]|^# .*\n.*\.go:\d+:\d+: `)

func classify(result outcome, output string, compiled bool) string {
	switch {
	case result.TimedOut:
		return StatusTimeout
	case result.Err == nil:
		return StatusSurvived
	case compiled && buildFailure.MatchString(output):
		return StatusInvalid
	default:
		return StatusKilled
	}
}

func sortResults(results []Result) []Result {
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Site.Index < results[j].Site.Index
	})
	return results
}

// moduleGoAtLeast reports whether the go.mod governing path declares at
// least go 1.minor; the generic helpers rely on 1.21 type inference for
// untyped constants.
func moduleGoAtLeast(path string, minor int) bool {
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return false
	}
	for {
		f, err := os.Open(filepath.Join(dir, "go.mod"))
		if err == nil {
			defer f.Close()
			scanner := bufio.NewScanner(f)
			for scanner.Scan() {
				fields := strings.Fields(scanner.Text())
				if len(fields) == 2 && fields[0] == "go" {
					parts := strings.Split(fields[1], ".")
					if len(parts) >= 2 {
						major, _ := strconv.Atoi(parts[0])
						m, _ := strconv.Atoi(parts[1])
						return major > 1 || (major == 1 && m >= minor)
					}
				}
			}
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// CoverageProfile is where coverage data is kept: in the user cache, keyed
// by working directory, so runs leave nothing in the project tree.
func CoverageProfile() string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	wd, _ := os.Getwd()
	sum := sha256.Sum256([]byte(wd))
	return filepath.Join(base, "mutate4go", hex.EncodeToString(sum[:8]), "coverage.out")
}

// coverageEnv is the environment of the coverage run: unchanged except for
// the build cache layer.
func (s *session) coverageEnv() []string {
	if s.cacheProg == "" {
		return nil
	}
	return append(os.Environ(), "GOCACHEPROG="+s.cacheProg)
}

func ensureCoverage(options cli.Options, importPath string, env []string) (map[string][]coverage.Segment, error) {
	path := CoverageProfile()
	if options.ReuseCoverage {
		profile, err := coverage.LoadProfile(path)
		if err != nil {
			return nil, err
		}
		if profile == nil {
			return nil, fmt.Errorf("Error: --reuse-coverage was requested, but %s does not exist.\nRun without --reuse-coverage once to generate coverage", path)
		}
		fmt.Println("Reusing existing coverage; covered/uncovered classification may be stale.")
		return profile, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	shell := coverageCommand(options.TestCommand, path, importPath)
	verbosef(options, "coverage command start command=%q", shell)
	result := execute(command{Shell: shell, Env: env, Output: os.Stdout})
	if result.Err != nil {
		return nil, fmt.Errorf("coverage failed: %w", result.Err)
	}
	verbosef(options, "coverage command finish duration=%s", result.Duration)
	return coverage.LoadProfile(path)
}

// coverageCommand measures coverage of the mutated file's package from every
// test the command runs. Without -coverpkg, go test only records coverage of
// each package's own tests, so a file exercised from another package reads as
// uncovered and its mutants are skipped without a word (unclebob/mutate4go#1).
// Only the target package is instrumented: -coverpkg=./... would recompile
// the whole module with coverage to learn about one file. A -coverpkg the
// caller already chose is left alone.
func coverageCommand(testCommand, profile, importPath string) string {
	command := testCommand
	if importPath != "" && !strings.Contains(testCommand, "-coverpkg") {
		command += " -coverpkg=" + shellQuote(importPath)
	}
	return command + " -coverprofile=" + shellQuote(profile)
}

func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+=:@") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func partitionByCoverage(profile map[string][]coverage.Segment, sourcePath string, sites []mutations.Site) ([]mutations.Site, []mutations.Site) {
	var covered []mutations.Site
	var uncovered []mutations.Site
	for _, site := range sites {
		if coverage.Covered(profile, sourcePath, site.Line) {
			covered = append(covered, site)
		} else {
			uncovered = append(uncovered, site)
		}
	}
	return covered, uncovered
}

func selectSites(sites []mutations.Site, lines map[int]bool, sinceLastRun bool, changed map[string]bool) []mutations.Site {
	var selected []mutations.Site
	for _, site := range sites {
		if lines != nil && !lines[site.Line] {
			continue
		}
		if sinceLastRun && !changed[site.FunctionID] {
			continue
		}
		selected = append(selected, site)
	}
	return selected
}

func countChangedSites(sites []mutations.Site, changed map[string]bool) int {
	n := 0
	for _, site := range sites {
		if changed[site.FunctionID] {
			n++
		}
	}
	return n
}

func printHeader(options cli.Options, all, covered, uncovered, selected []mutations.Site, hasManifest bool, changed map[string]bool) {
	fmt.Printf("Mutation run: %s\n", options.SourcePath)
	fmt.Printf("Total mutation sites: %d\n", len(all))
	fmt.Printf("Covered mutation sites: %d\n", len(covered))
	fmt.Printf("Uncovered mutation sites: %d\n", len(uncovered))
	fmt.Printf("Changed mutation sites: %d\n", countChangedSites(all, changed))
	fmt.Printf("Manifest exists: %t\n", hasManifest)
	fmt.Printf("Selected mutation sites: %d\n", len(selected))
	if len(all) > options.MutationWarning {
		fmt.Printf("Warning: %d mutation sites exceeds threshold %d.\n", len(all), options.MutationWarning)
	}
	if options.MaxWorkers > 0 {
		fmt.Printf("Mutation workers: %d\n", options.MaxWorkers)
	}
}

func printUncovered(sites []mutations.Site) {
	fmt.Println("Uncovered mutations:")
	for _, site := range sites {
		fmt.Printf("  line %d %s %s\n", site.Line, site.Description, site.FunctionID)
	}
}

func summarize(results []Result, uncovered []mutations.Site) {
	counts := map[string]int{}
	for _, result := range results {
		counts[result.Status]++
	}
	fmt.Println()
	fmt.Println("Mutation Report")
	fmt.Println("===============")
	fmt.Printf("Killed: %d\n", counts[StatusKilled]+counts[StatusTimeout])
	if counts[StatusTimeout] > 0 {
		fmt.Printf("  of which by timeout: %d\n", counts[StatusTimeout])
	}
	fmt.Printf("Survived: %d\n", counts[StatusSurvived])
	if counts[StatusInvalid] > 0 {
		fmt.Printf("Invalid (mutant does not compile): %d\n", counts[StatusInvalid])
	}
	fmt.Printf("Uncovered: %d\n", len(uncovered))
	if len(results) > 0 {
		fmt.Println()
		fmt.Println("By category (killed/survived):")
		for _, c := range categoryStats(results) {
			fmt.Printf("  %-11s %d/%d\n", c.Category, c.Killed+c.Timeout, c.Survived)
		}
	}
	if counts[StatusSurvived] > 0 {
		fmt.Println()
		fmt.Println("Survivors:")
		for _, result := range results {
			if result.Status == StatusSurvived {
				fmt.Printf("  line %d %s %s\n", result.Site.Line, result.Site.Description, result.Site.FunctionID)
			}
		}
	}
}

type categoryStat struct {
	Category string `json:"category"`
	Killed   int    `json:"killed"`
	Timeout  int    `json:"timeout"`
	Survived int    `json:"survived"`
	Invalid  int    `json:"invalid"`
}

func categoryStats(results []Result) []categoryStat {
	byName := map[string]*categoryStat{}
	for _, r := range results {
		c := byName[r.Site.Category]
		if c == nil {
			c = &categoryStat{Category: r.Site.Category}
			byName[r.Site.Category] = c
		}
		switch r.Status {
		case StatusKilled:
			c.Killed++
		case StatusTimeout:
			c.Timeout++
		case StatusSurvived:
			c.Survived++
		case StatusInvalid:
			c.Invalid++
		}
	}
	out := make([]categoryStat, 0, len(byName))
	for _, c := range byName {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Category < out[j].Category })
	return out
}

type reportMutant struct {
	Line        int    `json:"line"`
	Column      int    `json:"column"`
	Category    string `json:"category"`
	Original    string `json:"original"`
	Mutant      string `json:"mutant"`
	Description string `json:"description"`
	Function    string `json:"function"`
	Status      string `json:"status"`
	Mode        string `json:"mode,omitempty"`
	DurationMS  int64  `json:"duration_ms"`
}

type report struct {
	Version     int            `json:"version"`
	Source      string         `json:"source"`
	TestCommand string         `json:"test_command"`
	FinishedAt  string         `json:"finished_at"`
	DurationMS  int64          `json:"duration_ms"`
	Summary     map[string]int `json:"summary"`
	ByCategory  []categoryStat `json:"by_category"`
	Mutants     []reportMutant `json:"mutants"`
}

func writeReport(options cli.Options, results []Result, uncovered []mutations.Site, elapsed time.Duration) error {
	r := report{
		Version:     1,
		Source:      options.SourcePath,
		TestCommand: options.TestCommand,
		FinishedAt:  time.Now().Format(time.RFC3339),
		DurationMS:  elapsed.Milliseconds(),
		Summary:     map[string]int{StatusKilled: 0, StatusTimeout: 0, StatusSurvived: 0, StatusInvalid: 0, "uncovered": len(uncovered)},
		ByCategory:  categoryStats(results),
		Mutants:     []reportMutant{},
	}
	add := func(site mutations.Site, status, mode string, d time.Duration) {
		r.Mutants = append(r.Mutants, reportMutant{
			Line: site.Line, Column: site.Column, Category: site.Category, Original: site.Original, Mutant: site.Mutant,
			Description: site.Description, Function: site.FunctionID, Status: status, Mode: mode, DurationMS: d.Milliseconds(),
		})
	}
	for _, result := range results {
		r.Summary[result.Status]++
		add(result.Site, result.Status, result.Mode, result.Duration)
	}
	for _, site := range uncovered {
		add(site, "uncovered", "", 0)
	}
	sort.SliceStable(r.Mutants, func(i, j int) bool {
		if r.Mutants[i].Line != r.Mutants[j].Line {
			return r.Mutants[i].Line < r.Mutants[j].Line
		}
		return r.Mutants[i].Column < r.Mutants[j].Column
	})
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(options.ReportJSON); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(options.ReportJSON, append(data, '\n'), 0o644)
}

func StatusCode(err error) int {
	if err == nil {
		return 0
	}
	return 1
}
