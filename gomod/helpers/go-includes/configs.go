package main

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// configPatternsFile is what --configs writes.
const configPatternsFile = "_configs_.inc"

// literalPattern escapes what an include pattern would read as other than the
// character itself.
var literalPattern = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// writeConfigPatterns writes to outputDir, an include pattern per line, the
// files of the tree at configs that are in or above a directory holding a file
// of the tree at root.
func writeConfigPatterns(root, configs, outputDir string) error {
	held := map[string]bool{}
	if err := walkFiles(root, func(file string) {
		for dir := path.Dir(file); !held[dir]; dir = path.Dir(dir) {
			held[dir] = true
		}
	}); err != nil {
		return err
	}
	var patterns strings.Builder
	if err := walkFiles(configs, func(file string) {
		if !held[path.Dir(file)] {
			return
		}
		pattern := literalPattern.Replace(file)
		// A leading "!" would take the file out rather than select it.
		if strings.HasPrefix(pattern, "!") {
			pattern = `\` + pattern
		}
		patterns.WriteString(pattern + "\n")
	}); err != nil {
		return err
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outputDir, configPatternsFile), []byte(patterns.String()), 0o644)
}

// walkFiles calls yield with each file under root, by its slash-separated path
// from root, in lexical order.
func walkFiles(root string, yield func(string)) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		yield(filepath.ToSlash(rel))
		return nil
	})
}
