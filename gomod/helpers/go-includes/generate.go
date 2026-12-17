package main

import (
	"path"
	"sort"
	"strings"
)

// generateDirectoriesFor scans command lines as go generate does, rather than
// mistaking go:generate:include annotations for executable directives.
func (index *localIndex) generateDirectoriesFor(moduleRoot string) ([]string, error) {
	seen := map[string]bool{}
	facts := index.goFileFacts()
	for _, file := range index.goFilesByModule[moduleRoot] {
		// Go ignores these files, even when selecting their package explicitly.
		name := path.Base(file)
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if err := facts[file].readErr; err != nil {
			return nil, err
		}
		if facts[file].generates {
			seen[path.Dir(file)] = true
		}
	}
	var dirs []string
	for dir := range seen {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs, nil
}
