package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// A link whose dependency's object code couldn't be read fails with that
// dependency's error, named by its import path, also when the dependency
// call built it and it is no node of the walk.
func TestWalkLinkDependencyError(t *testing.T) {
	dep := &result{done: make(chan struct{}), linkDone: make(chan struct{}),
		importPath: "example.com/dep", linkErr: errors.New("object code unreadable")}
	close(dep.done)
	close(dep.linkDone)
	nodes := map[string]*node{"b2": {ID: "b2", Name: "b2", ImportPath: "example.com/m", Deps: []string{"b1"}, Link: true}}
	w := &walker{heights: map[string]int64{}}
	_, err := w.walk(context.Background(), nodes, map[string]*result{"b1": dep})
	if err == nil || !strings.Contains(err.Error(), "example.com/dep: object code unreadable") {
		t.Fatalf("walk: %v, want the dependency's error named by its import path", err)
	}
}

// A filter pattern made for a path matches that path as written, whatever
// glob characters it holds.
func TestLiteralPatterns(t *testing.T) {
	got := literalPatterns([]string{"a.go/x.go", "b.go/[x]*?^.go", "!c.go/d.go", `e.go/f\g.go`})
	want := []string{"a.go/x.go", `b.go/\[x\]\*\?\^.go`, `\!c.go/d.go`, `e.go/f\\g.go`}
	if !slices.Equal(got, want) {
		t.Errorf("literalPatterns: %q", got)
	}
}

// A package's exec selects its own files from the source, and what the
// symlinks among them lead to, which may be outside its directory: a package
// without a symlink selects what it always did.
func TestLinkTargets(t *testing.T) {
	symlinks := parseSymlinks("lib/chain.go\tmid/hop.go\tshared/chain.go\n" +
		"lib/extra.go\tshared/extra.go\n" +
		"lib/example_test.go\t../tests/x_test.go\n")
	if got, want := symlinks["lib/chain.go"], []string{"mid/hop.go", "shared/chain.go"}; !slices.Equal(got, want) {
		t.Errorf("parseSymlinks: lib/chain.go leads to %q, want %q", got, want)
	}
	if _, ok := symlinks["lib/lib.go"]; ok {
		t.Errorf("parseSymlinks: lib/lib.go is no symlink")
	}

	// A symlink brings what it leads to, through its chain, once, and not
	// what the package selects already.
	files := []string{"lib/chain.go", "lib/extra.go", "lib/lib.go", "shared/extra.go"}
	got := linkTargets(files, symlinks)
	if want := []string{"mid/hop.go", "shared/chain.go"}; !slices.Equal(got, want) {
		t.Errorf("a package with symlinks selected %q besides its files, want %q", got, want)
	}
	if want := []string{"lib/chain.go", "lib/extra.go", "lib/lib.go", "shared/extra.go"}; !slices.Equal(files, want) {
		t.Errorf("selecting changed the package's files to %q", files)
	}
	// No file of the package is a symlink: nothing is added, whatever other
	// packages hold.
	if got := linkTargets([]string{"app/main.go", "app/other.go"}, symlinks); got != nil {
		t.Errorf("a package without a symlink selected %q besides its files", got)
	}
}

// selection of a package that holds no symlink is what it was: the files'
// directory and the files, relative to it. With one, it reaches what the
// link leads to, whatever the directory, and escapes the target's name for
// the filter.
func TestSelection(t *testing.T) {
	symlinks := parseSymlinks("lib/extra.go\tshared/extra.go\n" +
		"linked/extra.go\tshared/_extra[1].go\n" +
		"lib/deep.go\tlib/sub/x[1].go\n" +
		"web/page.go\tweb/src/page.go\n")
	for name, c := range map[string]struct {
		files   []string
		links   map[string][]string
		at      string
		include []string
	}{
		"no symlinks in the source": {[]string{"app/main.go", "app/util.go"}, nil, "app", []string{"main.go", "util.go"}},
		"none among its files":      {[]string{"app/main.go", "app/util.go"}, symlinks, "app", []string{"main.go", "util.go"}},
		"patterns are as they were": {[]string{"cmd/**", "x/y.h"}, symlinks, "", []string{"cmd/**", "x/y.h"}},
		"a link out of the package": {[]string{"lib/extra.go", "lib/lib.go"}, symlinks, "", []string{"lib/extra.go", "lib/lib.go", "shared/extra.go"}},
		"a target with a pattern's characters": {
			[]string{"linked/extra.go", "linked/linked.go"}, symlinks, "", []string{"linked/extra.go", "linked/linked.go", `shared/_extra\[1\].go`}},
		"a target in a directory below": {
			[]string{"lib/deep.go", "lib/lib.go"}, symlinks, "lib", []string{"deep.go", "lib.go", `sub/x\[1\].go`}},
		"a target in the directory": {
			[]string{"web/page.go"}, symlinks, "web", []string{"page.go", "src/page.go"}},
	} {
		at, include := selection(c.files, c.links)
		if at != c.at || !slices.Equal(include, c.include) {
			t.Errorf("%s: selection = %q, %q; want %q, %q", name, at, include, c.at, c.include)
		}
	}
}
