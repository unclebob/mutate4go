package gocache

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == Arg {
		if err := Serve(os.Stdin, os.Stdout, os.Args[2], os.Args[3]); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestLayerReadsMainCacheAndKeepsWritesOut(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the runtime into a fresh cache")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go tool not available")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	mainCache := filepath.Join(root, "main")
	layerDir := filepath.Join(root, "layer")
	mod := filepath.Join(root, "mod")
	write(t, filepath.Join(mod, "go.mod"), "module sample\n\ngo 1.21\n")
	write(t, filepath.Join(mod, "main.go"), "package main\n\nimport \"strings\"\n\nfunc main() { println(strings.ToUpper(\"a\")) }\n")

	build := func(cacheProg string) string {
		t.Helper()
		cmd := exec.Command("go", "build", "-o", filepath.Join(root, "bin"), ".")
		cmd.Dir = mod
		cmd.Env = append(os.Environ(), "GOCACHE="+mainCache, "GOCACHEPROG="+cacheProg, "GOFLAGS=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("build failed: %v\n%s", err, out)
		}
		return string(out)
	}
	build("")
	before := snapshot(t, mainCache)

	write(t, filepath.Join(mod, "main.go"), "package main\n\nimport \"strings\"\n\nfunc main() { println(strings.ToLower(\"A\")) }\n")
	prog := Command(exe, mainCache, layerDir)
	if prog == "" {
		t.Skip("temp paths contain spaces")
	}
	build(prog)
	after := snapshot(t, mainCache)
	for name := range after {
		if !before[name] {
			t.Fatalf("layered build wrote %s into the main cache", name)
		}
	}
	puts := snapshot(t, layerDir)
	if len(puts) == 0 {
		t.Fatal("the changed package was not written to the layer")
	}
	// The runtime and strings came from the main cache; only the changed
	// main package (and its link inputs) may land in the layer.
	if len(puts) > 20 {
		t.Fatalf("%d entries in the layer: dependencies were rebuilt instead of read", len(puts))
	}

	build(prog)
	if again := snapshot(t, layerDir); len(again) != len(puts) {
		t.Fatalf("an unchanged rebuild wrote %d new layer entries", len(again)-len(puts))
	}
}

func snapshot(t *testing.T, dir string) map[string]bool {
	t.Helper()
	files := map[string]bool{}
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(path, "-a") || strings.HasSuffix(path, "-d")) {
			files[path] = true
		}
		return nil
	})
	return files
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
