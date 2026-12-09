# mutate4go

Mutation testing for Go. Discovers mutation sites, applies each one, runs your tests, and reports killed, survived, and uncovered mutations.

## Setup

Run from the root of a Go module:

```bash
go run github.com/unclebob/mutate4go/cmd/mutate4go@latest path/to/file.go
```

Or install it:

```bash
go install github.com/unclebob/mutate4go/cmd/mutate4go@latest
mutate4go path/to/file.go
```

## Usage

```bash
# Mutate-test a source file.
# If the file already has a footer manifest, this defaults to changed functions only.
mutate4go internal/foo/foo.go

# Scan a file for mutation counts without running coverage or tests
mutate4go internal/foo/foo.go --scan

# Rewrite the embedded manifest without running coverage or mutations
mutate4go internal/foo/foo.go --update-manifest

# Retest only specific lines
mutate4go internal/foo/foo.go --lines 45,67,89

# Force differential mutation explicitly
mutate4go internal/foo/foo.go --since-last-run

# Override differential behavior and mutate all covered sites
mutate4go internal/foo/foo.go --mutate-all

# Reuse existing coverage data without refreshing coverage
mutate4go internal/foo/foo.go --reuse-coverage

# Warn when a module exceeds a mutation-count threshold
mutate4go internal/foo/foo.go --mutation-warning 75

# Use a custom timeout multiplier
mutate4go internal/foo/foo.go --timeout-factor 15

# Use a custom test command
mutate4go internal/foo/foo.go --test-command "go test ./internal/foo"

# Run up to 4 mutants at the same time
mutate4go internal/foo/foo.go --max-workers 4

# Write a per-mutant JSON report
mutate4go internal/foo/foo.go --report-json target/mutation/foo.json

# Keep the manifest outside the source tree instead of in the file footer
mutate4go internal/foo/foo.go --manifest-dir ~/.cache/mutate4go-manifests

# Mutate a file marked "Code generated ... DO NOT EDIT" (refused by default)
mutate4go internal/foo/foo_gen.go --allow-generated

# For test commands that read the source file from disk (see "How mutants run")
mutate4go internal/foo/foo.go --in-place

# Let mutation builds write to the regular go build cache
mutate4go internal/foo/foo.go --shared-cache

# Log major actions before and after they run
mutate4go internal/foo/foo.go --verbose

# Show help
mutate4go --help
```

The tool automatically:

- Refuses generated files (`// Code generated ... DO NOT EDIT.`) unless `--allow-generated`
- Runs coverage with the configured test command plus `-coverpkg=<package of the file>` (unless the command already sets `-coverpkg`), so tests in other packages count
- Never edits the source to run a mutant: mutants reach the compiler through `go build -overlay`
- Compiles the selected mutants once, behind run-time switches, instead of once per mutant (see "How mutants run")
- Runs a baseline with the test cache disabled and derives the timeouts from it
- Kills the whole process tree of a test command that times out, and of every running test command on Ctrl-C
- Keeps mutation builds out of the go build cache (see "Build cache")
- Writes an embedded footer manifest with the last test date and function hashes
- Defaults to differential mutation when that footer manifest already exists
- Prints a warning when mutation count exceeds `--mutation-warning` (default `50`)
- Can reuse existing coverage data with `--reuse-coverage`
- Can log major actions, arguments, and results to stderr with `--verbose`

`--scan` is the fast structural mode. It skips coverage, skips test execution, and reports:

- total mutation sites
- changed mutation sites relative to the embedded manifest
- the standard mutation-count warning

`--update-manifest` rewrites the embedded footer manifest for the file's current contents without running coverage, baseline tests, or mutation workers.

## How mutants run

Compiling the package is usually most of the cost of a mutant: on a real
service package, 11 of the 18 seconds per mutant and its entire 3.9 GB memory
peak. So mutate4go builds one *mutant schema*: a copy of the file where every
selected site is wrapped in a switch read from `MUTATE4GO_MUTANT`
(`a < b` becomes `mutate4goLss("7", a, b)`, and so on). The schema
compiles once; each mutant is then just a test run with the switch set.

The switched forms evaluate every operand as often and in the same order as
the original, and keep `&&`/`||` short-circuiting. A site is
compiled as its own textual mutant instead whenever the switch could behave
differently from it:

- constant contexts (`const`, array lengths, composite literal keys, `case` values)
- package-level initializers
- literals the compiler checks against their neighbours (divisors, indices,
  slice bounds, `make` sizes), where the textual mutant might not compile
- sites whose switched form does not type-check, found by compiling the schema
- every site of a module older than Go 1.21 that needs a generic helper

A test checks, site by site, that each switched mutant behaves exactly like
its textual mutant. The report shows which way each mutant ran (`switched`,
`compiled` or `in-place`). `--no-schemata` compiles every mutant on its own.

Mutants are handed to the compiler with `go build -overlay` through
`GOFLAGS`, so the source file is never rewritten and workers share one
directory and one build cache. Before running, mutate4go checks that the test
command honors the overlay (a deliberately broken overlay must fail it); if it
does not, it falls back to writing each mutant into the file, one at a time.
A command that mixes a Go test with a check that reads the source file from
disk honors the overlay but its disk check would not see the mutant: use
`--in-place` for such commands.

Mutant runs use `-vet=off`: a vet complaint is not a test killing the mutant.

## Build cache

Every compiled mutant leaves objects in the go build cache that nothing will
ever ask for again, and the go command only trims entries unused for five
days: a night of mutation runs can leave tens of gigabytes behind. mutate4go
therefore runs its builds with `GOCACHEPROG` pointing at itself: reads come
from the regular build cache, so dependencies stay warm, while everything the
run writes goes to a temporary layer that is deleted when the run ends. The
run reports how much it kept out of the cache. Coverage runs still use the
regular cache.

The layer is skipped when `GOCACHEPROG` is already set, and `--shared-cache`
turns it off. It needs Go 1.24 or later; older toolchains ignore it.

## Results

- **killed**: the tests failed
- **timeout**: the tests ran past the timeout (reported as killed)
- **survived**: the tests passed
- **invalid**: the textual mutant does not compile; not counted as killed
- **uncovered**: no test reaches the line, so the mutant is not run

The summary also counts killed and survived mutants per mutation category.
`--report-json PATH` writes every mutant with its file position, operator,
status, how it ran and how long it took.

Timeouts are `--timeout-factor` (default 10) times the baseline: the
baseline that includes a fresh compile for compiled mutants, a warm one for
switched mutants, never less than 5 seconds. The baseline always runs with
`-count=1`, so a cached test result cannot shrink it to milliseconds.

## Recommended Workflow

Run mutation testing one file at a time.

```bash
go test ./...
mutate4go internal/foo/foo.go --scan
mutate4go internal/foo/foo.go
```

Recommended loop for each file:

1. Run `mutate4go path/to/file.go --max-workers 3`.
2. If any mutations are uncovered, add or fix tests until they are covered.
3. If any mutations survive, change code or tests until they are killed.
4. Rerun the same single-file mutation command.
5. Only start the next file when the current file has no uncovered mutations and no survivors.

For local incremental work, once a file has a footer manifest the default run is differential. You can still be explicit:

```bash
mutate4go internal/foo/foo.go --since-last-run
```

To force a full rerun on a file with a manifest:

```bash
mutate4go internal/foo/foo.go --mutate-all
```

## Mutation Rules

| Category | Mutations |
|----------|-----------|
| Arithmetic | `+` -> `-`, `-` -> `+`, `*` -> `/` |
| Comparison | `>` <-> `>=`, `<` <-> `<=` |
| Equality | `==` <-> `!=` |
| Boolean | `true` <-> `false` |
| Logical | `&&` <-> `||` |
| Constant | `0` <-> `1` |

## Coverage Integration

mutate4go keeps its coverage profile in the user cache directory
(`$XDG_CACHE_HOME/mutate4go/<hash of the working directory>/coverage.out`,
`~/Library/Caches/...` on macOS), so a run leaves nothing in the project
tree. A caller supplying its own profile for `--reuse-coverage` should
generate it with `-coverpkg` covering the file's package.

Coverage freshness is regenerated automatically unless `--reuse-coverage` is supplied. If a mutation site is not covered by the profile, mutate4go reports it as uncovered and does not spend time running the mutation.

## Manifest

The footer manifest is embedded at the end of the source file and records:

- the last successful mutation test date
- each function's id
- its line span
- a hash of its normalized source text

Differential mutation runs update the footer manifest after completion, so the next differential run compares against the latest mutation baseline.

With `--manifest-dir DIR` the manifest is kept in `DIR` (one JSON file per
source file) and the source file is never written.

## Claude Code Skill

This repo includes a Claude Code skill at `skills/using-mutate4go/SKILL.md`.

## Development

```bash
go test ./...
go run ./cmd/mutate4go --help
go run ./cmd/mutate4go internal/mutations/mutations.go --scan
```

## License

Copyright (c) Robert C. Martin. All rights reserved.
