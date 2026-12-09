package main

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"dagger/gobuild/internal/dagger"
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

// The test main of a package is written from its test files whole, so a test
// file that is a symlink brings what it leads to, through its chain, and not
// the links of other files or directories, or the test files that the
// directory's own pattern matches already.
func TestTestLinkTargets(t *testing.T) {
	symlinks := parseSymlinks("client/v3/example_test.go\ttests/examples/example[1]_test.go\n" +
		"client/v3/chain_test.go\tmid/hop_test.go\tshared/chain_test.go\n" +
		"client/v3/twin_test.go\ttests/examples/example[1]_test.go\n" +
		"client/v3/same_test.go\tclient/v3/other_test.go\n" +
		"client/v3/extra.go\tshared/extra.go\n" +
		"client/v3/sub/sub_test.go\tshared/sub_test.go\n" +
		"other/o_test.go\tshared/o_test.go\n")
	got := testLinkTargets([]string{"client/v3"}, symlinks)
	want := []string{`mid/hop_test.go`, `shared/chain_test.go`, `tests/examples/example\[1\]_test.go`}
	if !slices.Equal(got, want) {
		t.Errorf("testLinkTargets = %q, want %q", got, want)
	}
	if got := testLinkTargets([]string{"client/v3", "other"}, symlinks); !slices.Contains(got, "shared/o_test.go") || len(got) != 4 {
		t.Errorf("testLinkTargets of two directories = %q, want the targets of both", got)
	}
	// A package at the root of the source has the directory "", as testmains is
	// given it, and its files are in ".".
	atRoot := parseSymlinks("example_test.go\tsub/_example_test.go\n" +
		"twin_test.go\tsame_test.go\n" +
		"client/v3/example_test.go\ttests/x_test.go\n")
	if got, want := testLinkTargets([]string{""}, atRoot), []string{"sub/_example_test.go"}; !slices.Equal(got, want) {
		t.Errorf("testLinkTargets of the root directory = %q, want %q", got, want)
	}
	if got, want := testLinkTargets([]string{"."}, atRoot), []string{"sub/_example_test.go"}; !slices.Equal(got, want) {
		t.Errorf("testLinkTargets of \".\" = %q, want %q", got, want)
	}
	if got := testLinkTargets([]string{"app"}, symlinks); len(got) != 0 {
		t.Errorf("a directory without a test file that is a symlink selected %q", got)
	}
	if got := testLinkTargets([]string{"client/v3"}, nil); len(got) != 0 {
		t.Errorf("a source without symlinks selected %q", got)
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

// failedDependency is a result already built, as the dependency call's are,
// that failed with err.
func failedDependency(importPath string, err error, build bool) *result {
	r := &result{done: make(chan struct{}), linkDone: make(chan struct{}), importPath: importPath, err: err, buildFailure: build}
	close(r.done)
	close(r.linkDone)
	return r
}

// A walk that keeps failures returns every package's result, a failure in the
// one that failed and in each package that imports it, and doesn't fail: the
// packages that built have theirs beside them.
func TestWalkKeepsBuildFailures(t *testing.T) {
	nodes := map[string]*node{
		"b2": {ID: "b2", Name: "b2", ImportPath: "example.com/m/a", Deps: []string{"b1"}, Link: true},
		"b3": {ID: "b3", Name: "b3", ImportPath: "example.com/m/b", Deps: []string{"b2"}, Link: true},
	}
	done := map[string]*result{"b1": failedDependency("example.com/dep", errors.New("compile error"), true)}
	w := &walker{heights: map[string]int64{}, keepFailures: true}
	results, err := w.walk(context.Background(), nodes, done)
	if err != nil {
		t.Fatalf("walk: %v, want each package's failure in its result", err)
	}
	for id, want := range map[string]string{
		"b2": "example.com/dep: compile error",
		"b3": "example.com/m/a: example.com/dep: compile error",
	} {
		r := results[id]
		if r == nil || r.err == nil || r.err.Error() != want || !r.buildFailure {
			t.Errorf("result %s: %+v, want the build failure %q", id, r, want)
		}
	}

	// Without it, as every other walk, the first failure fails the walk.
	w = &walker{heights: map[string]int64{}}
	if _, err := w.walk(context.Background(), nodes, done); err == nil || err.Error() != "example.com/dep: compile error" {
		t.Errorf("walk that doesn't keep failures: %v, want the dependency's", err)
	}
}

// A failure that isn't a package's build failing, such as an exec killed for
// memory, fails the walk even when it keeps build failures: the result of
// the walk is kept, and the next run may not have it.
func TestWalkFailsForOtherErrors(t *testing.T) {
	nodes := map[string]*node{
		"b2": {ID: "b2", Name: "b2", ImportPath: "example.com/m/a", Deps: []string{"b1"}, Link: true},
		"b4": {ID: "b4", Name: "b4", ImportPath: "example.com/m/b", Deps: []string{"b3"}, Link: true},
	}
	done := map[string]*result{
		"b1": failedDependency("example.com/dep", errors.New("compile error"), true),
		"b3": failedDependency("example.com/killed", errors.New("signal: killed"), false),
	}
	w := &walker{heights: map[string]int64{}, keepFailures: true}
	_, err := w.walk(context.Background(), nodes, done)
	if err == nil || err.Error() != "example.com/killed: signal: killed" {
		t.Fatalf("walk: %v, want the failure that isn't a build's", err)
	}
}

// Only an exec that exited non-zero on its own is a build failure.
func TestBuildFailure(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&dagger.ExecError{ExitCode: 1}, true},
		{&dagger.ExecError{ExitCode: 2}, true},
		{fmt.Errorf("wrapped: %w", &dagger.ExecError{ExitCode: 1}), true},
		{&dagger.ExecError{ExitCode: 127}, true},
		// A signal: 128 and its number, 137 for SIGKILL and 143 for SIGTERM.
		{&dagger.ExecError{ExitCode: 128}, false},
		{&dagger.ExecError{ExitCode: 137}, false},
		{&dagger.ExecError{ExitCode: 143}, false},
		{&dagger.ExecError{ExitCode: 0}, false},
		{context.Canceled, false},
		{errors.New("file not found"), false},
		{nil, false},
	} {
		if got := buildFailure(c.err); got != c.want {
			t.Errorf("buildFailure(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// The set's entries are each package's binary where go test -c puts it, or
// its failure, whichever its result has.
func TestSetEntries(t *testing.T) {
	file := &dagger.File{}
	failure := errors.New("example.com/m/a: compile error")
	plan := &testsPlan{
		cwd:    "/src",
		dirs:   []string{"/src", "/src/a", "/src/b/v2"},
		links:  []string{"l0", "l1", "l2"},
		blocks: map[string]*block{"l0": {out: "m.test"}, "l1": {out: "a.test"}, "l2": {out: "b.test"}},
	}
	got := plan.entries(map[string]*result{
		"l0": {file: file},
		"l1": {err: failure, buildFailure: true},
		"l2": {file: file},
	})
	want := []setEntry{
		{rel: ".", path: "m.test", file: file},
		{rel: "a", path: "a/a.test", failure: failure},
		{rel: "b/v2", path: "b/v2/b.test", file: file},
	}
	if len(got) != len(want) {
		t.Fatalf("entries: %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d: %+v, want %+v", i, got[i], want[i])
		}
	}
}

// No package's failure is another path's, or in a directory that holds a
// binary or another failure, whatever the packages are named: a failure is a
// file under .failures, in a directory named by its package's, where no
// package's name can be.
func TestFailurePaths(t *testing.T) {
	rels := []string{".", "a", "a/a.test", "a.test", "foo.failure", "foo", "m.test.failure", "failure",
		"a/failure", "a/failure/failure", "a.failure", "z/y/x"}
	var paths []string
	for _, rel := range rels {
		paths = append(paths, failurePath(rel))
	}
	// A binary is at its directory's path and its name, which go test -c
	// gives as its import path's last element and ".test".
	var binaries []string
	for _, rel := range rels {
		binaries = append(binaries, path.Join(rel, path.Base(rel)+".test"))
	}
	for i, p := range paths {
		for j, q := range append(append([]string{}, paths...), binaries...) {
			if j == i {
				continue
			}
			if p == q || strings.HasPrefix(q, p+"/") || strings.HasPrefix(p, q+"/") {
				t.Errorf("%q, the failure of %q, conflicts with %q", p, rels[i], q)
			}
		}
	}
	if got := failurePath("."); got != ".failures/.failure" {
		t.Errorf("failurePath(%q) = %q", ".", got)
	}
	if got := failurePath("a/b"); got != ".failures/a/b/.failure" {
		t.Errorf("failurePath(%q) = %q", "a/b", got)
	}
}
