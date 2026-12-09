package main

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"dagger/gobuild/internal/dagger"
)

func TestParseGoSums(t *testing.T) {
	got := parseGoSums([]string{
		"github.com/A/b v1.0.0 h1:zip=\n" +
			"github.com/A/b v1.0.0/go.mod h1:mod=\n" +
			"example.com/only v0.1.0/go.mod h1:onlymod=\n" +
			"not a line\n" +
			"example.com/bad v1 nothash\n",
		// A second go.sum repeats an entry and adds one.
		"github.com/A/b v1.0.0 h1:zip=\n" +
			"golang.org/x/sys v0.42.0 h1:sys=\n",
	})
	want := []sumEntry{
		{path: "example.com/only", version: "v0.1.0", mod: "h1:onlymod="},
		{path: "github.com/A/b", version: "v1.0.0", zip: "h1:zip=", mod: "h1:mod="},
		{path: "golang.org/x/sys", version: "v0.42.0", zip: "h1:sys="},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseGoSums:\n got %+v\nwant %+v", got, want)
	}
}

func TestEscapeModule(t *testing.T) {
	for in, want := range map[string]string{
		"github.com/Azure/go-autorest": "github.com/!azure/go-autorest",
		"golang.org/x/sys":             "golang.org/x/sys",
		"v1.0.0-RC1":                   "v1.0.0-!r!c1",
	} {
		if got := escapeModule(in); got != want {
			t.Errorf("escapeModule(%q) = %q, want %q", in, got, want)
		}
		if got := unescapeModule(escapeModule(in)); got != in {
			t.Errorf("unescapeModule(escapeModule(%q)) = %q", in, got)
		}
	}
}

func TestMatchPrefixPatterns(t *testing.T) {
	for _, c := range []struct {
		patterns, path string
		want           bool
	}{
		{"example.com", "example.com/private/repo", true},
		{"example.com/private", "example.com/private/repo", true},
		{"example.com/private", "example.com/public/repo", false},
		{"*.corp.example.com", "git.corp.example.com/team/repo", true},
		{"*.corp.example.com", "corp.example.com/repo", false},
		{"github.com/org/*", "github.com/org/repo/sub", true},
		{"github.com/org/*", "github.com/other/repo", false},
		{" a.com , example.com/x/ ", "example.com/x/y", true},
		{"", "example.com", false},
		{"example.com/a/b/c", "example.com/a", false},
	} {
		if got := matchPrefixPatterns(c.patterns, c.path); got != c.want {
			t.Errorf("matchPrefixPatterns(%q, %q) = %v, want %v", c.patterns, c.path, got, c.want)
		}
	}
}

func TestMissingVCS(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&dagger.ExecError{Stderr: `"Error": "dagger.io/dagger@v1.0.0-beta.30: unable to resolve git version: failed to execute git version: exec: \"git\": executable file not found in $PATH"`}, true},
		{&dagger.ExecError{Stdout: "go: missing Mercurial command. See https://go.dev/s/gogetcmd"}, true},
		{&dagger.ExecError{Stderr: "GOVCS disallows using git for public golang.org/x/sync; see 'go help vcs'"}, false},
		{&dagger.ExecError{Stderr: "example.com/m@v1.0.0: checksum mismatch: go.sum has h1:x="}, false},
		{errors.New(`exec: "git": executable file not found in $PATH`), false},
	} {
		// An ExecError made here has no error of its own to print.
		if got := missingVCS(c.err); got != c.want {
			t.Errorf("missingVCS(%#v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestProviders(t *testing.T) {
	byPath := map[string][]sumEntry{
		"github.com/a/b":           {{path: "github.com/a/b", version: "v1.0.0", zip: "h1:x"}},
		"github.com/a/b/v2":        {{path: "github.com/a/b/v2", version: "v2.1.0", zip: "h1:y"}},
		"golang.org/x/sys":         {{path: "golang.org/x/sys", version: "v0.42.0", zip: "h1:z"}},
		"cloud.google.com/go":      {{path: "cloud.google.com/go", version: "v0.1.0", zip: "h1:c"}},
		"cloud.google.com/go/auth": {{path: "cloud.google.com/go/auth", version: "v0.2.0", zip: "h1:d"}},
	}
	for ip, want := range map[string]string{
		"github.com/a/b":                 "github.com/a/b",
		"github.com/a/b/pkg/sub":         "github.com/a/b",
		"github.com/a/b/v2/pkg":          "github.com/a/b/v2",
		"github.com/a/bc":                "",
		"golang.org/x/sys/unix":          "golang.org/x/sys",
		"cloud.google.com/go/auth/oauth": "cloud.google.com/go/auth",
		"cloud.google.com/go/storage":    "cloud.google.com/go",
		"fmt":                            "",
		"dagger/gobuild/internal/dagger": "",
	} {
		got := ""
		if es := providers(byPath, ip); len(es) > 0 {
			got = es[0].path
		}
		if got != want {
			t.Errorf("providers(%q) = %q, want %q", ip, got, want)
		}
	}
}

func TestSourceImports(t *testing.T) {
	src := parseSourceImports(newTarget("linux\narm64\n0\ngo1.27.3\n", nil), "mod . example.com/root\n"+
		"mod tools example.com/root/tools\n"+
		".\tmain.go\t-\texample.com/root/lib fmt\n"+
		"lib\tlib.go\t-\tgithub.com/dep/x\n"+
		"tools/cmd\tmain.go\t-\texample.com/root/tools/inner\n"+
		"tools/inner\tinner.go\t-\tgolang.org/x/sys/unix\n")
	for ip, want := range map[string]string{
		"example.com/root":             ".",
		"example.com/root/lib":         "lib",
		"example.com/root/tools/cmd":   "tools/cmd",
		"example.com/root/tools/inner": "tools/inner",
		"example.com/root/missing":     "",
		"github.com/dep/x":             "",
	} {
		dir, ok := src.dirOf(ip)
		if !ok {
			dir = ""
		}
		if dir != want {
			t.Errorf("dirOf(%q) = %q, want %q", ip, dir, want)
		}
	}
}

func TestTargetMatchFile(t *testing.T) {
	tg := newTarget("linux\narm64\n0\ngo1.27.3\n", []string{"extended"})
	for _, c := range []struct {
		name, expr string
		want       bool
	}{
		{"a.go", "-", true},
		{"a_linux.go", "-", true},
		{"a_windows.go", "-", false},
		{"a_arm64.go", "-", true},
		{"a_amd64.go", "-", false},
		{"a_linux_arm64.go", "-", true},
		{"a_darwin_arm64.go", "-", false},
		{"a_linux_test.go", "-", true},
		{"tools.go", "tools", false},
		{"x.go", "ignore", false},
		{"x.go", "linux && !cgo", true},
		{"x.go", "cgo", false},
		{"x.go", "unix", true},
		{"x.go", "go1.27", true},
		{"x.go", "go1.28", false},
		{"x.go", "extended", true},
		{"x.go", "windows || darwin", false},
	} {
		if got := tg.matchFile(c.name, c.expr); got != c.want {
			t.Errorf("matchFile(%q, %q) = %v, want %v", c.name, c.expr, got, c.want)
		}
	}
}

// planDirsOf follows imports from the package built, whatever their files'
// build constraints, through the source and the downloaded modules' packages,
// and no further: not into another package of a module, nor a module not
// downloaded.
func TestPlanDirsOf(t *testing.T) {
	src := parseSourceImports(newTarget("linux\namd64\n0\ngo1.27.3\n", nil), "mod . example.com/root\n"+
		"mod sub example.com/root/sub\n"+
		"cmd\tmain.go\t-\texample.com/root/lib fmt\n"+
		"lib\tlib_windows.go\t-\tgithub.com/dep/x/win\n"+
		"lib\tlib.go\t-\texample.com/root/sub/inner\n"+
		"sub/inner\tinner.go\t-\tgithub.com/dep/x\n"+
		"unread\tunread.go\t-\tgithub.com/dep/y\n")
	byPath := map[string][]sumEntry{
		"github.com/dep/x": {{path: "github.com/dep/x", version: "v1.0.0", zip: "h1:x"}},
		"github.com/dep/y": {{path: "github.com/dep/y", version: "v1.0.0", zip: "h1:y"}},
		"github.com/dep/z": {{path: "github.com/dep/z", version: "v1.0.0", zip: "h1:z"}},
	}
	pkgs := map[string]modulePackages{
		"github.com/dep/x@v1.0.0": {
			all: map[string][]string{
				"github.com/dep/x":       {"github.com/dep/z/zz"},
				"github.com/dep/x/win":   {"golang.org/x/sys/windows"},
				"github.com/dep/x/other": nil,
			},
			dirs: map[string]string{
				"github.com/dep/x":       "github.com/dep/x@v1.0.0",
				"github.com/dep/x/win":   "github.com/dep/x@v1.0.0/win",
				"github.com/dep/x/other": "github.com/dep/x@v1.0.0/other",
			},
		},
	}
	got, _ := planDirsOf(src, []string{"cmd"}, providerIndex{byPath: byPath}, pkgs)
	want := planDirs{
		src:  []string{"cmd", "lib", "sub/inner"},
		mods: []string{"github.com/dep/x@v1.0.0", "github.com/dep/x@v1.0.0/win"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("planDirsOf:\n got %+v\nwant %+v", got, want)
	}
}

// A package in a testdata directory is followed when the build names it, and
// left out of a build of every package, as "./..." leaves it out.
func TestPlanDirsOfTestdata(t *testing.T) {
	src := parseSourceImports(newTarget("linux\namd64\n0\ngo1.27.3\n", nil), "mod . example.com/root\n"+
		"mod testdata/fixture example.com/fixture\n"+
		"lib\tlib.go\t-\t\n"+
		"testdata/fixture/cmd\tmain.go\t-\texample.com/fixture/inner\n"+
		"testdata/fixture/inner\tinner.go\t-\t\n")
	if got, want := planSrcDirs(src, "testdata/fixture/cmd"), []string{"testdata/fixture/cmd", "testdata/fixture/inner"}; !reflect.DeepEqual(got, want) {
		t.Errorf("planDirsOf(testdata/fixture/cmd).src = %q, want %q", got, want)
	}
	if got, want := planSrcDirs(src, ""), []string{"lib"}; !reflect.DeepEqual(got, want) {
		t.Errorf("planDirsOf(every package).src = %q, want %q", got, want)
	}
}

// A build of every package of a module that is itself under a testdata
// directory has the module's own packages, and leaves out only a testdata
// directory below its working directory, as the go command's "./..." in it
// does.
func TestPlanDirsOfModuleInTestdata(t *testing.T) {
	src := parseSourceImports(newTarget("linux\namd64\n0\ngo1.27.3\n", nil), "mod testdata/fixture example.com/fixture\n"+
		"testdata/fixture\tmain.go\t-\texample.com/fixture/inner\n"+
		"testdata/fixture/inner\tinner.go\t-\tgithub.com/dep/x\n"+
		"testdata/fixture/testdata/skipped\tskipped.go\t-\tgithub.com/dep/skipped\n")
	src.root = "testdata/fixture"
	if got, want := planSrcDirs(src, ""), []string{"testdata/fixture", "testdata/fixture/inner"}; !reflect.DeepEqual(got, want) {
		t.Errorf("planDirsOf(every package, root testdata/fixture).src = %q, want %q", got, want)
	}
	if imports, _, _ := src.outside(); !reflect.DeepEqual(imports, []string{"github.com/dep/x"}) {
		t.Errorf("outside(every package) = %q, want [github.com/dep/x]: the module's own packages' import, not its testdata's", imports)
	}
}

// A package in a directory a go.mod replaces a module with is followed by the
// replaced module's import paths, whatever module path its own go.mod
// declares, as the go command accepts.
func TestPlanDirsOfReplace(t *testing.T) {
	src := parseSourceImports(newTarget("linux\namd64\n0\ngo1.27.3\n", nil), "mod . example.com/app\n"+
		"mod fork example.com/fork\n"+
		"repl fork example.com/original\n"+
		".\tmain.go\t-\texample.com/original/pkg\n"+
		"fork/pkg\tpkg.go\t-\t\n"+
		"fork/other\tother.go\t-\t\n")
	if got, want := planSrcDirs(src, "."), []string{".", "fork/pkg"}; !reflect.DeepEqual(got, want) {
		t.Errorf("planDirsOf(.).src = %q, want %q", got, want)
	}
}

// planSrcDirs is the source directories planDirsOf reaches from pkgDir.
func planSrcDirs(src sourceImports, pkgDir string) []string {
	dirs, _ := planDirsOf(src, []string{pkgDir}, providerIndex{}, nil)
	return dirs.src
}

// outside follows the source's packages from the package built, through the
// source alone, to the import paths outside it that a module may provide:
// by the target's build constraints, and by none, with the directories a
// plan reads. A package of another module that imports nothing stays out,
// as does one no package built imports.
func TestOutside(t *testing.T) {
	src := parseSourceImports(newTarget("linux\namd64\n0\ngo1.27.3\n", nil), "mod . example.com/root\n"+
		"mod fork example.com/fork\n"+
		"repl fork example.com/original\n"+
		".\tmain.go\t-\texample.com/root/lib fmt github.com/dep/x\n"+
		"lib\tlib.go\t-\tgithub.com/dep/y example.com/original/pkg\n"+
		"lib\tlib_windows.go\t-\tgithub.com/dep/win\n"+
		"fork/pkg\tpkg.go\t-\tgithub.com/dep/fork\n"+
		"unread\tunread.go\t-\tgithub.com/dep/unread\n")
	imports, plan, dirs := src.outside(".")
	// The replaced module's package is a module's to discover, which finds
	// no module for it, and the source's to a plan.
	if want := []string{"example.com/original/pkg", "github.com/dep/x", "github.com/dep/y"}; !reflect.DeepEqual(imports, want) {
		t.Errorf("imports = %q, want %q", imports, want)
	}
	if want := []string{"github.com/dep/fork", "github.com/dep/win", "github.com/dep/x", "github.com/dep/y"}; !reflect.DeepEqual(plan, want) {
		t.Errorf("plan = %q, want %q", plan, want)
	}
	if want := []string{".", "fork/pkg", "lib"}; !reflect.DeepEqual(dirs, want) {
		t.Errorf("dirs = %q, want %q", dirs, want)
	}
	if imports, plan, _ := src.outside(""); !slicesContain(imports, "github.com/dep/unread") || !slicesContain(plan, "github.com/dep/unread") {
		t.Errorf("outside(every package) = %q, %q, want github.com/dep/unread in both", imports, plan)
	}
}

func slicesContain(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// The discovery call follows the modules' packages from what the source
// imports from outside it, as from a source of one package that imports
// it: a plan reads the same module directories as when planDirsOf follows
// the source itself, and what it followed is none of the source's.
func TestPlanDirsOfOutside(t *testing.T) {
	src := parseSourceImports(newTarget("linux\namd64\n0\ngo1.27.3\n", nil), "mod . example.com/root\n"+
		"cmd\tmain.go\t-\texample.com/root/lib\n"+
		"lib\tlib.go\t-\tgithub.com/dep/x\n")
	byPath := map[string][]sumEntry{
		"github.com/dep/x": {{path: "github.com/dep/x", version: "v1.0.0", zip: "h1:x"}},
		"github.com/dep/z": {{path: "github.com/dep/z", version: "v1.0.0", zip: "h1:z"}},
	}
	pkgs := map[string]modulePackages{
		"github.com/dep/x@v1.0.0": {
			all:  map[string][]string{"github.com/dep/x": {"github.com/dep/z/zz", "strings"}},
			dirs: map[string]string{"github.com/dep/x": "github.com/dep/x@v1.0.0"},
		},
		"github.com/dep/z@v1.0.0": {
			all:  map[string][]string{"github.com/dep/z/zz": nil},
			dirs: map[string]string{"github.com/dep/z/zz": "github.com/dep/z@v1.0.0/zz"},
		},
	}
	want, _ := planDirsOf(src, []string{"cmd"}, providerIndex{byPath: byPath}, pkgs)
	imports, plan, _ := src.outside("cmd")
	called, followed := planDirsOf(sourceImports{pkgs: map[string][]string{".": imports}, all: map[string][]string{".": plan}}, []string{"."}, providerIndex{byPath: byPath}, pkgs)
	if !reflect.DeepEqual(called.mods, want.mods) {
		t.Errorf("mods through the call = %q, want %q", called.mods, want.mods)
	}
	if want := []string{"github.com/dep/x", "github.com/dep/z/zz", "strings"}; !reflect.DeepEqual(followed, want) {
		t.Errorf("followed = %q, want %q", followed, want)
	}
	if src.providesAny(imports, followed) {
		t.Errorf("providesAny(%q, %q) = true, want false", imports, followed)
	}
}

// A module's package that imports one of the source's sends discover into
// the source, which the discovery call can't follow: the build discovers
// on its own then.
func TestProvidesAny(t *testing.T) {
	src := parseSourceImports(newTarget("linux\namd64\n0\ngo1.27.3\n", nil), "mod . example.com/root\n"+
		"mod fork example.com/fork\n"+
		"repl fork example.com/original\n"+
		".\tmain.go\t-\tgithub.com/dep/x\n"+
		"lib\tlib.go\t-\t\n"+
		"win\twin_windows.go\t-\t\n"+
		"fork/pkg\tpkg.go\t-\t\n")
	for _, c := range []struct {
		followed, plan []string
		want           bool
	}{
		{[]string{"github.com/dep/x", "fmt"}, []string{"github.com/dep/x"}, false},
		{[]string{"github.com/dep/x", "example.com/root/lib"}, nil, true},
		{nil, []string{"example.com/root/lib"}, true},
		// Only a plan follows a package no file of which builds for the
		// target, or a replacement directory's.
		{[]string{"example.com/root/win", "example.com/original/pkg"}, nil, false},
		{nil, []string{"example.com/root/win"}, true},
		{nil, []string{"example.com/original/pkg"}, true},
	} {
		if got := src.providesAny(c.followed, c.plan); got != c.want {
			t.Errorf("providesAny(%q, %q) = %v, want %v", c.followed, c.plan, got, c.want)
		}
	}
}

func TestGoSum(t *testing.T) {
	entries := parseGoSums([]string{
		"github.com/A/b v1.0.0 h1:zip=\ngithub.com/A/b v1.0.0/go.mod h1:mod=\nexample.com/only v0.1.0/go.mod h1:onlymod=\n",
		"golang.org/x/sys v0.42.0 h1:sys=\ngithub.com/A/b v1.0.0 h1:zip=\n",
	})
	want := "github.com/A/b v1.0.0 h1:zip=\ngithub.com/A/b v1.0.0/go.mod h1:mod=\ngolang.org/x/sys v0.42.0 h1:sys=\n"
	if got := goSum(entries); got != want {
		t.Errorf("goSum = %q, want %q", got, want)
	}
	if got := goSum(parseGoSums([]string{want})); got != want {
		t.Errorf("goSum of its own output = %q, want %q", got, want)
	}
}

// The discovery call is given only the source's modules that go.sum may
// also provide a package of: a version of the module itself, of one within
// it, or of one around it. Any other, such as a module named only by its
// source, is left out of the call.
func TestOwnModules(t *testing.T) {
	src := parseSourceImports(newTarget("linux\namd64\n0\ngo1.27.3\n", nil), "mod . example.com/app\n"+
		"mod tools example.com/app/tools\n"+
		"mod lib example.com/lib\n"+
		"mod nested example.com/outer/nested\n"+
		"mod inner example.com/inner\n")
	entries := parseGoSums([]string{
		"example.com/lib v1.0.0 h1:lib=\n" +
			"example.com/outer v1.0.0 h1:outer=\n" +
			"example.com/inner/sub v1.0.0 h1:sub=\n" +
			"example.com/app/tools v0.1.0/go.mod h1:toolsmod=\n" +
			"example.com/apple v1.0.0 h1:apple=\n",
	})
	want := []string{"example.com/inner", "example.com/lib", "example.com/outer/nested"}
	if got := src.ownModules(entries); !reflect.DeepEqual(got, want) {
		t.Errorf("ownModules = %q, want %q", got, want)
	}
	for ip, want := range map[string]bool{
		"example.com/lib":         true,
		"example.com/lib/pkg":     true,
		"example.com/library":     false,
		"example.com/inner/sub/x": true,
	} {
		if got := inModules(ip, []string{"example.com/inner", "example.com/lib"}); got != want {
			t.Errorf("inModules(%q) = %v, want %v", ip, got, want)
		}
	}
}

// What gohdr imports prints for a pack holding an embed, a cgo package, a
// symlink, a plain package and a test file's embed, in build and tests
// mode: gohdr's TestHdrToolImportsMarks checks gohdr prints exactly this.
var hdrImportsMarks = map[string]string{
	"build": "cgo cgo\n" +
		"embed embeds\n" +
		"link links\n" +
		"mod . example.com/m\n" +
		"name\tcgo\tcgo\n" +
		"name\tembeds\tembeds\n" +
		"name\tplain\tplain\n" +
		"unparsed links\n" +
		"embeds\te.go\t-\tembed\n" +
		"cgo\tc.go\t-\t\n" +
		"links\tl.go\t-\t\n" +
		"plain\tp.go\t-\tfmt\n",
	"tests": "cgo cgo\n" +
		"embed embeds\n" +
		"embed tested\n" +
		"link links\n" +
		"mod . example.com/m\n" +
		"name\tcgo\tcgo\n" +
		"name\tembeds\tembeds\n" +
		"name\tplain\tplain\n" +
		"name\ttested\ttested\n" +
		"unparsed links\n" +
		"embeds\te.go\t-\tembed\n" +
		"cgo\tc.go\t-\t\n" +
		"links\tl.go\t-\t\n" +
		"plain\tp.go\t-\tfmt\n" +
		"tested\tt_test.go\t-\tembed\n",
}

// The source's imports, as gohdr lists them, mark the directories whose
// build may read more than their Go files: a //go:embed line, an import of
// "C", a symlink. A test file's mark is listed only with tests.
func TestSourceImportsMarks(t *testing.T) {
	for mode, want := range map[string]map[string][]string{
		"build": {"embeds": {"embed"}, "cgo": {"cgo"}, "links": {"link", "unparsed"}},
		"tests": {"embeds": {"embed"}, "cgo": {"cgo"}, "links": {"link", "unparsed"}, "tested": {"embed"}},
	} {
		src := parseSourceImports(newTarget("linux\namd64\n1\ngo1.27.3\n", nil), hdrImportsMarks[mode])
		if !reflect.DeepEqual(src.marks, want) {
			t.Errorf("imports %s: marks %v, want %v", mode, src.marks, want)
		}
		if want := map[string][]string{"embeds": {"embeds"}, "cgo": {"cgo"}, "plain": {"plain"}}; mode == "build" && !reflect.DeepEqual(src.names, want) {
			t.Errorf("imports %s: package names %v, want %v", mode, src.names, want)
		}
		// The marks are neither Go files' lines nor modules.
		if _, ok := src.all["embed embeds"]; ok {
			t.Errorf("imports %s: a mark read as a package", mode)
		}
		if len(src.mods) != 1 || src.mods[0] != (sourceModule{dir: ".", path: "example.com/m"}) {
			t.Errorf("imports %s: modules %+v", mode, src.mods)
		}
	}
}

// The replacements the discovery reads are the main modules' and the go.work's,
// by a module version, as "go mod edit -json" and "go work edit -json" print
// them: a replacement by a directory is none, a quoted path or version is the
// go command's to unquote, and what doesn't parse is left out.
func TestParseModuleReplaces(t *testing.T) {
	out := `{
	"Module": {"Path": "example.com/app"},
	"Go": "1.25",
	"Require": null,
	"Replace": [
		{"Old": {"Path": "example.com/orig"}, "New": {"Path": "example.com/fork", "Version": "v1.0.0"}},
		{"Old": {"Path": "example.com/pinned", "Version": "v1.2.3"}, "New": {"Path": "example.com/pinned-fork", "Version": "v2.0.0"}},
		{"Old": {"Path": "example.com/dir"}, "New": {"Path": "./dir"}}
	]
}
{
	"Go": "1.25",
	"Use": [{"DiskPath": "."}],
	"Replace": [{"Old": {"Path": "example.com/worked"}, "New": {"Path": "example.com/work-fork", "Version": "v0.2.0"}}]
}
{"Module": {"Path": "example.com/other"}, "Replace": null}
`
	want := []moduleReplace{
		{old: "example.com/orig", new: "example.com/fork", version: "v1.0.0"},
		{old: "example.com/pinned", new: "example.com/pinned-fork", version: "v2.0.0"},
		{old: "example.com/worked", new: "example.com/work-fork", version: "v0.2.0"},
	}
	if got := parseModuleReplaces(out); !reflect.DeepEqual(got, want) {
		t.Errorf("parseModuleReplaces:\n got %+v\nwant %+v", got, want)
	}
	if got := parseModuleReplaces(out + "not json"); !reflect.DeepEqual(got, want) {
		t.Errorf("parseModuleReplaces with what doesn't parse after them:\n got %+v\nwant %+v", got, want)
	}
	if got := parseModuleReplaces(""); len(got) != 0 {
		t.Errorf("parseModuleReplaces of nothing = %+v, want none", got)
	}
}

// A replacement of a module by a module version is the discovery's to read
// when go.sum names a zip of the version, once each, in a stable order.
func TestReplacementsIn(t *testing.T) {
	replaces := []moduleReplace{
		{old: "example.com/zeta", new: "example.com/zeta-fork", version: "v1.0.0"},
		{old: "example.com/orig", new: "example.com/fork", version: "v1.0.0"},
		{old: "example.com/orig", new: "example.com/fork", version: "v1.0.0"},
		{old: "example.com/unsummed", new: "example.com/nosum", version: "v1.0.0"},
		{old: "example.com/modonly", new: "example.com/modonly-fork", version: "v1.0.0"},
	}
	sums := parseGoSums([]string{
		"example.com/fork v1.0.0 h1:fork=\nexample.com/fork v1.0.0/go.mod h1:forkmod=\n" +
			"example.com/zeta-fork v1.0.0 h1:zeta=\n" +
			"example.com/modonly-fork v1.0.0/go.mod h1:modonly=\n"})
	want := []moduleReplace{
		{old: "example.com/orig", new: "example.com/fork", version: "v1.0.0"},
		{old: "example.com/zeta", new: "example.com/zeta-fork", version: "v1.0.0"},
	}
	got := replacementsIn(replaces, sums)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("replacementsIn:\n got %+v\nwant %+v", got, want)
	}
	if back := parseReplaceArgs(replaceArgs(got)); !reflect.DeepEqual(back, want) {
		t.Errorf("replacements through the discovery call's arguments:\n got %+v\nwant %+v", back, want)
	}
	if none := replacementsIn(replaces, nil); len(none) != 0 {
		t.Errorf("replacementsIn without go.sum entries = %+v, want none", none)
	}
}

// forkReplaces is the replacement of example.com/orig by a fork, as go.sum
// names it.
var forkReplaces = []moduleReplace{{old: "example.com/orig", new: "example.com/fork", version: "v1.0.0"}}

// renamedFixture is a source that imports a module a go.mod replaces with a
// fork, as go.sum names it, and the module its fork imports a package of that
// nothing else imports.
func renamedFixture(t *testing.T, replaces []moduleReplace) (src sourceImports, index providerIndex, pkgs map[string]modulePackages) {
	t.Helper()
	tg := newTarget("linux\namd64\n0\ngo1.27.3\n", nil)
	src = parseSourceImports(tg, "mod . example.com/app\n"+
		".\tmain.go\t-\texample.com/orig example.com/util/sub\n")
	sums := parseGoSums([]string{
		"example.com/fork v1.0.0 h1:fork=\nexample.com/util v1.0.0 h1:util=\n" +
			// Another go.mod of the source may use the module itself.
			"example.com/orig v1.5.0 h1:orig=\n"})
	byPath := map[string][]sumEntry{}
	for _, e := range sums {
		byPath[e.path] = append(byPath[e.path], e)
	}
	replaced, aliases := replacedBy(sums, replacementsIn(replaces, sums))
	index = providerIndex{byPath: byPath, replaced: replaced}
	pkgs = map[string]modulePackages{}
	for _, c := range []struct {
		e    sumEntry
		list string
	}{
		{sumEntry{path: "example.com/fork", version: "v1.0.0"},
			"example.com/fork@v1.0.0\torig.go\t-\texample.com/util example.com/orig/inner\n" +
				"example.com/fork@v1.0.0/inner\tinner.go\t-\t\n" +
				"example.com/fork@v1.0.0/unread\tunread.go\t-\texample.com/unread\n"},
		{sumEntry{path: "example.com/util", version: "v1.0.0"},
			"example.com/util@v1.0.0\tutil.go\t-\t\nexample.com/util@v1.0.0/sub\tsub.go\t-\t\n"},
	} {
		_, named := packagesOf(tg, c.e, aliases[moduleDirName(c.e)], c.list)
		for key, p := range named {
			pkgs[key] = p
		}
	}
	return src, index, pkgs
}

// A package of a replaced module is the fork's, found by the replaced
// module's path, and the fork's imports are followed to the directories a plan
// reads, the root package of a module the source imports only a subpackage of
// among them; a package of the fork nothing imports is left out. The replaced
// module's own go.sum entries stay providers beside the fork's.
func TestPlanDirsOfRenamedReplace(t *testing.T) {
	src, index, pkgs := renamedFixture(t, forkReplaces)
	got, _ := planDirsOf(src, []string{"."}, index, pkgs)
	want := []string{"example.com/fork@v1.0.0", "example.com/fork@v1.0.0/inner", "example.com/util@v1.0.0", "example.com/util@v1.0.0/sub"}
	if !reflect.DeepEqual(got.mods, want) {
		t.Errorf("planDirsOf mods:\n got %q\nwant %q", got.mods, want)
	}
	var paths []string
	for _, e := range index.providers("example.com/orig") {
		paths = append(paths, e.path+"@"+e.version)
	}
	if want := []string{"example.com/orig@v1.5.0", "example.com/fork@v1.0.0"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("providers of example.com/orig = %q, want %q", paths, want)
	}
	if own := pkgs["example.com/fork@v1.0.0"]; own.dirs["example.com/fork/inner"] != "example.com/fork@v1.0.0/inner" {
		t.Errorf("the fork's packages by its own path = %v, want example.com/fork/inner", own.dirs)
	}
	if as := pkgs["example.com/fork@v1.0.0 as example.com/orig"]; as.dirs["example.com/orig/inner"] != "example.com/fork@v1.0.0/inner" {
		t.Errorf("the fork's packages by the replaced module's path = %v, want example.com/orig/inner", as.dirs)
	}
}

// A replace that names a version of the replaced module applies to that
// version alone, which the build can't tell, so it is followed for every one:
// a build follows more of the module cache than the go command does for a
// version it doesn't apply to, and no less than it does for one it does.
func TestPlanDirsOfRenamedReplaceVersion(t *testing.T) {
	src, index, pkgs := renamedFixture(t, forkReplaces)
	with, _ := planDirsOf(src, []string{"."}, index, pkgs)
	src, index, pkgs = renamedFixture(t, nil)
	without, _ := planDirsOf(src, []string{"."}, index, pkgs)
	for _, dir := range without.mods {
		if !slicesContain(with.mods, dir) {
			t.Errorf("the replace plans %q fewer than without: %q", dir, with.mods)
		}
	}
	if len(with.mods) <= len(without.mods) {
		t.Errorf("planDirsOf mods with the replace = %q, without = %q, want more with it", with.mods, without.mods)
	}
}

// A replace of a module the build doesn't require, which the go command
// ignores, puts its replacement beside the module that provides the package
// without it, not in its place: a module nested in another by path, replaced
// but not required, leaves its parent's package where the go command finds
// it.
func TestProvidersReplacedNestedModule(t *testing.T) {
	tg := newTarget("linux\namd64\n0\ngo1.27.3\n", nil)
	src := parseSourceImports(tg, "mod . example.com/app\n"+
		".\tmain.go\t-\texample.com/lib example.com/lib/sub/pkg\n")
	sums := parseGoSums([]string{"example.com/lib v1.0.0 h1:lib=\nexample.com/fork v1.0.0 h1:fork=\n"})
	byPath := map[string][]sumEntry{}
	for _, e := range sums {
		byPath[e.path] = append(byPath[e.path], e)
	}
	replaces := []moduleReplace{{old: "example.com/lib/sub", new: "example.com/fork", version: "v1.0.0"}}
	replaced, aliases := replacedBy(sums, replacementsIn(replaces, sums))
	index := providerIndex{byPath: byPath, replaced: replaced}
	pkgs := map[string]modulePackages{}
	for _, c := range []struct {
		e    sumEntry
		list string
	}{
		{sumEntry{path: "example.com/lib", version: "v1.0.0"},
			"example.com/lib@v1.0.0\tlib.go\t-\t\nexample.com/lib@v1.0.0/sub/pkg\tpkg.go\t-\t\n"},
		// The fork has no such package.
		{sumEntry{path: "example.com/fork", version: "v1.0.0"}, "example.com/fork@v1.0.0\tfork.go\t-\t\n"},
	} {
		_, named := packagesOf(tg, c.e, aliases[moduleDirName(c.e)], c.list)
		for key, p := range named {
			pkgs[key] = p
		}
	}
	got, _ := planDirsOf(src, []string{"."}, index, pkgs)
	want := []string{"example.com/lib@v1.0.0", "example.com/lib@v1.0.0/sub/pkg"}
	if !reflect.DeepEqual(got.mods, want) {
		t.Errorf("planDirsOf mods:\n got %q\nwant %q", got.mods, want)
	}
	var paths []string
	for _, e := range index.providers("example.com/lib/sub/pkg") {
		paths = append(paths, e.path)
	}
	if want := []string{"example.com/lib", "example.com/fork"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("providers of example.com/lib/sub/pkg = %q, want the parent module and the fork %q", paths, want)
	}
}

// A fork whose path is nested under the path it replaces has a package of the
// replaced module in a directory of its own module that another of its
// packages is imported from by its own path: both are followed, whichever the
// go command picks, and the same ones every time.
func TestPlanDirsOfNestedReplacement(t *testing.T) {
	tg := newTarget("linux\namd64\n0\ngo1.27.3\n", nil)
	src := parseSourceImports(tg, "mod . example.com/app\n"+
		".\tmain.go\t-\texample.com/lib/fork\n")
	sums := parseGoSums([]string{"example.com/lib/fork v1.0.0 h1:fork=\n"})
	byPath := map[string][]sumEntry{}
	for _, e := range sums {
		byPath[e.path] = append(byPath[e.path], e)
	}
	replaces := []moduleReplace{{old: "example.com/lib", new: "example.com/lib/fork", version: "v1.0.0"}}
	replaced, aliases := replacedBy(sums, replacementsIn(replaces, sums))
	index := providerIndex{byPath: byPath, replaced: replaced}
	// The zip holds a package at its root, and one in fork/.
	fork := sumEntry{path: "example.com/lib/fork", version: "v1.0.0"}
	list := "example.com/lib/fork@v1.0.0\troot.go\t-\t\nexample.com/lib/fork@v1.0.0/fork\tsub.go\t-\t\n"
	// Map order decides which was read last, so more than once.
	for i := 0; i < 20; i++ {
		_, pkgs := packagesOf(tg, fork, aliases[moduleDirName(fork)], list)
		got, _ := planDirsOf(src, []string{"."}, index, pkgs)
		want := []string{"example.com/lib/fork@v1.0.0", "example.com/lib/fork@v1.0.0/fork"}
		if !reflect.DeepEqual(got.mods, want) {
			t.Fatalf("planDirsOf mods:\n got %q\nwant %q", got.mods, want)
		}
	}
}

// reachFixture is what reach reads of a source that imports example.com/lib,
// which the go.sum's lib@v1.1.0 provides and a retained replace of
// example.com/lib v1.0.0 by example.com/fork, as go.sum names it, does too, as
// far as the go.sum goes. load is what each module version's download
// gives, by its directory name: its plan pack's list of its Go files'
// imports, or an error for a zip no proxy serves.
func reachFixture(t *testing.T, load map[string]string, wait func(name string)) (*downloader, sourceImports, providerIndex, map[string][]string) {
	t.Helper()
	tg := newTarget("linux\namd64\n0\ngo1.27.3\n", nil)
	src := parseSourceImports(tg, "mod . example.com/app\n"+
		".\tmain.go\t-\texample.com/lib\n")
	sums := parseGoSums([]string{
		"example.com/lib v1.1.0 h1:lib=\nexample.com/fork v1.0.0 h1:fork=\n" +
			"example.com/mid v1.0.0 h1:mid=\nexample.com/olddep v1.0.0 h1:olddep=\n"})
	byPath := map[string][]sumEntry{}
	for _, e := range sums {
		byPath[e.path] = append(byPath[e.path], e)
	}
	replaced, aliases := replacedBy(sums, replacementsIn([]moduleReplace{{old: "example.com/lib", new: "example.com/fork", version: "v1.0.0"}}, sums))
	d := &downloader{target: tg, sums: sums, load: func(ctx context.Context, e sumEntry) (*dagger.Directory, string, error) {
		name := moduleDirName(e)
		if wait != nil {
			wait(name)
		}
		list, ok := load[name]
		if !ok {
			return nil, "", errors.New("not served: " + name)
		}
		return nil, list, nil
	}}
	return d, src, providerIndex{byPath: byPath, replaced: replaced}, aliases
}

func moduleNames(modules map[string]*module) []string {
	var names []string
	for name := range modules {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// A replace of a version the build doesn't select is ignored by the go command,
// which fetches neither the fork nor what the fork imports: so a module only
// the fork's packages import, directly or through another module, whose zip is
// not served, is dropped and the build goes on, as it does for the fork whose
// zip is not served.
func TestReachInactiveReplacement(t *testing.T) {
	forkImports := "example.com/fork@v1.0.0\tfork.go\t-\texample.com/olddep\n"
	for name, c := range map[string]struct {
		load map[string]string
		want []string
	}{
		"fork not served": {
			load: map[string]string{"example.com/lib@v1.1.0": "example.com/lib@v1.1.0\tlib.go\t-\t\n"},
			want: []string{"example.com/lib@v1.1.0"},
		},
		"fork imports a module not served": {
			load: map[string]string{
				"example.com/lib@v1.1.0":  "example.com/lib@v1.1.0\tlib.go\t-\t\n",
				"example.com/fork@v1.0.0": forkImports,
			},
			want: []string{"example.com/fork@v1.0.0", "example.com/lib@v1.1.0"},
		},
		"through another module": {
			load: map[string]string{
				"example.com/lib@v1.1.0":  "example.com/lib@v1.1.0\tlib.go\t-\t\n",
				"example.com/fork@v1.0.0": "example.com/fork@v1.0.0\tfork.go\t-\texample.com/mid\n",
				"example.com/mid@v1.0.0":  "example.com/mid@v1.0.0\tmid.go\t-\texample.com/olddep\n",
			},
			want: []string{"example.com/fork@v1.0.0", "example.com/lib@v1.1.0", "example.com/mid@v1.0.0"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, src, index, aliases := reachFixture(t, c.load, nil)
			modules, _, err := d.reach(context.Background(), src, []string{"."}, index, aliases)
			if err != nil {
				t.Fatalf("reach: %v", err)
			}
			if got := moduleNames(modules); !reflect.DeepEqual(got, c.want) {
				t.Errorf("reach modules:\n got %q\nwant %q", got, c.want)
			}
		})
	}
}

// A module a path that follows no replacement reaches is required, whether
// that path or one through a replacement reaches it first, and its failure
// fails reach.
func TestReachRequiredAfterReplacement(t *testing.T) {
	load := map[string]string{
		// The go.sum module and the fork both import olddep, the first through
		// mid.
		"example.com/lib@v1.1.0":  "example.com/lib@v1.1.0\tlib.go\t-\texample.com/mid\n",
		"example.com/fork@v1.0.0": "example.com/fork@v1.0.0\tfork.go\t-\texample.com/olddep\n",
		"example.com/mid@v1.0.0":  "example.com/mid@v1.0.0\tmid.go\t-\texample.com/olddep\n",
	}
	for name, c := range map[string]struct{ first, second string }{
		"replacement first": {first: "example.com/fork@v1.0.0", second: "example.com/mid@v1.0.0"},
		"required first":    {first: "example.com/mid@v1.0.0", second: "example.com/fork@v1.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			// The second path's download waits until olddep's is asked for,
			// by the first path's, so the order is the one named.
			asked := make(chan struct{})
			var once sync.Once
			d, src, index, aliases := reachFixture(t, load, func(name string) {
				switch name {
				case "example.com/olddep@v1.0.0":
					once.Do(func() { close(asked) })
				case c.second:
					select {
					case <-asked:
					case <-time.After(10 * time.Second):
						t.Errorf("%s: olddep was not asked for", name)
					}
				}
			})
			_, _, err := d.reach(context.Background(), src, []string{"."}, index, aliases)
			if err == nil || !strings.Contains(err.Error(), "example.com/olddep@v1.0.0") {
				t.Errorf("reach error = %v, want olddep's, which a path that follows no replacement reaches", err)
			}
		})
	}
}
