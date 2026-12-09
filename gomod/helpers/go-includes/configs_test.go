package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A test holds the configs in or above its source's files, and no others.
func TestConfigPatternsNameTheConfigsAboveSourceFiles(t *testing.T) {
	source := writeTree(t, map[string]string{
		"app/go.mod":        "module example.com/app\n",
		"app/serve/main.go": "package main\n",
		"lib[1]/lib.go":     "package lib\n",
		"!tool/tool.go":     "package tool\n",
	})
	configs := writeTree(t, map[string]string{
		"dagger.json":                  "{}",
		"app/dagger-module.toml":       "",
		"app/serve/dagger.json":        "{}",
		"app/other/dagger.json":        "{}",
		"docs/dagger.json":             "{}",
		"lib[1]/dagger.json":           "{}",
		"lib1/dagger.json":             "{}",
		"!tool/dagger.json":            "{}",
		"app/serve/deeper/dagger.json": "{}",
	})
	out := filepath.Join(t.TempDir(), "output")
	if err := runAll([]string{"--configs", configs, "--root", source, "--output-dir", out}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, configPatternsFile))
	if err != nil {
		t.Fatal(err)
	}
	want := `\!tool/dagger.json
app/dagger-module.toml
app/serve/dagger.json
dagger.json
lib\[1\]/dagger.json
`
	if string(data) != want {
		t.Errorf("patterns:\n%s\nwant:\n%s", data, want)
	}
}
