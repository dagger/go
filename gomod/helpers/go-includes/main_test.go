package main

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

func TestGoDirectiveIncludesByMode(t *testing.T) {
	data := []byte(`package includes

import "embed"

//go:test:include local.txt "../shared file.txt" ` + "`raw path.txt`" + `
//go:generate:include generator.txt
//go:embed assets/*.tmpl all:hidden
//go:generate go -C .. run ./cmd/codegen
var embedded embed.FS
`)

	gotTestIncludes, gotTestModules, err := scanGoFileDirectives("pkg/includes_test.go", data, true, false)
	if err != nil {
		t.Fatal(err)
	}
	wantTestIncludes := []string{
		"pkg/local.txt",
		"shared file.txt",
		"pkg/raw path.txt",
		"pkg/assets/*.tmpl",
		"pkg/hidden",
	}
	if !reflect.DeepEqual(gotTestIncludes, wantTestIncludes) {
		t.Fatalf("test includes mismatch:\n got: %#v\nwant: %#v", gotTestIncludes, wantTestIncludes)
	}
	if len(gotTestModules) != 0 {
		t.Fatalf("test modules got %#v, want none", gotTestModules)
	}

	gotGenerateIncludes, gotGenerateModules, err := scanGoFileDirectives("pkg/includes_test.go", data, false, true)
	if err != nil {
		t.Fatal(err)
	}
	wantGenerateIncludes := []string{
		"pkg/generator.txt",
		"pkg/assets/*.tmpl",
		"pkg/hidden",
	}
	wantGenerateModules := []string{"."}
	if !reflect.DeepEqual(gotGenerateIncludes, wantGenerateIncludes) {
		t.Fatalf("generate includes mismatch:\n got: %#v\nwant: %#v", gotGenerateIncludes, wantGenerateIncludes)
	}
	if !reflect.DeepEqual(gotGenerateModules, wantGenerateModules) {
		t.Fatalf("generate modules mismatch:\n got: %#v\nwant: %#v", gotGenerateModules, wantGenerateModules)
	}

	gotCombinedIncludes, gotCombinedModules, err := scanGoFileDirectives("pkg/includes_test.go", data, true, true)
	if err != nil {
		t.Fatal(err)
	}
	wantCombinedIncludes := []string{
		"pkg/local.txt",
		"shared file.txt",
		"pkg/raw path.txt",
		"pkg/generator.txt",
		"pkg/assets/*.tmpl",
		"pkg/hidden",
	}
	wantCombinedModules := []string{"."}
	if !reflect.DeepEqual(gotCombinedIncludes, wantCombinedIncludes) {
		t.Fatalf("combined includes mismatch:\n got: %#v\nwant: %#v", gotCombinedIncludes, wantCombinedIncludes)
	}
	if !reflect.DeepEqual(gotCombinedModules, wantCombinedModules) {
		t.Fatalf("combined modules mismatch:\n got: %#v\nwant: %#v", gotCombinedModules, wantCombinedModules)
	}
}

func TestIncludeHelpers(t *testing.T) {
	moduleSet := map[string]bool{
		".":       true,
		"pkg/mod": true,
	}
	if got, ok := containingModuleDir(moduleSet, "pkg/mod/subdir"); !ok || got != "pkg/mod" {
		t.Fatalf("containingModuleDir got %q, %v", got, ok)
	}
}

func TestIsLocalReplace(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		version string
		want    bool
	}{
		{name: "current directory", path: ".", want: true},
		{name: "parent directory", path: "..", want: true},
		{name: "current subdirectory", path: "./local", want: true},
		{name: "parent subdirectory", path: "../local", want: true},
		{name: "absolute directory", path: "/local", want: true},
		{name: "module path", path: "example.com/local", want: false},
		{name: "versioned module path", path: "example.com/local", version: "v1.0.0", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			replace := &modfile.Replace{
				New: module.Version{
					Path:    test.path,
					Version: test.version,
				},
			}
			if got := isLocalReplace(replace); got != test.want {
				t.Fatalf("isLocalReplace() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestIncludeBasePreservesNestedModuleBoundaries(t *testing.T) {
	got := includeBasePatterns("pkg")
	want := []string{
		"pkg/**/*.go",
		"pkg/**/*.c",
		"pkg/**/*.cc",
		"pkg/**/*.cpp",
		"pkg/**/*.cxx",
		"pkg/**/*.h",
		"pkg/**/*.hh",
		"pkg/**/*.hpp",
		"pkg/**/*.hxx",
		"pkg/**/*.s",
		"pkg/**/*.S",
		"pkg/**/*.syso",
		"pkg/go.mod",
		"pkg/**/go.mod",
		"pkg/go.sum",
		"pkg/**/go.sum",
		"pkg/go.work",
		"pkg/go.work.sum",
		"pkg/vendor/modules.txt",
		"pkg/**/default.pgo",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("includeBasePatterns mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestTestDirectoriesFromFiles(t *testing.T) {
	got := testDirectoriesFromFiles([]string{
		"root_test.go",
		"pkg/b/b_test.go",
		"pkg/a/another_test.go",
		"pkg/a/a_test.go",
	})
	want := []string{
		".",
		"pkg/a",
		"pkg/b",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("testDirectoriesFromFiles mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestLocalIndexTestDirectories(t *testing.T) {
	index := &localIndex{goFilesByModule: map[string][]string{
		"api": {
			"api/auth/auth.go",
			"api/auth/auth_test.go",
			"api/auth/more_test.go",
			"api/db/db_test.go",
		},
	}}
	want := []string{"api/auth", "api/db"}
	if got := index.testDirectoriesFor("api"); !reflect.DeepEqual(got, want) {
		t.Fatalf("testDirectoriesFor mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestInvalidQuotedDirectiveArg(t *testing.T) {
	_, err := (goDirective{
		position: "test.go:1:1",
		comment:  `//go:test:include "unterminated`,
	}).includePatterns()
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestNonDirectiveCommentsAreIgnored(t *testing.T) {
	tests := []string{
		"// go:embed assets",
		"// go:generate go -C . run ./cmd/codegen",
		"//go:test:included assets",
		"//go:generate:included assets",
		"//go:generate:include assets",
		"// workspace:include assets",
		"/* go:test:include assets */",
	}
	for _, test := range tests {
		directive := goDirective{comment: test}
		var got []string
		if directive.isEmbed() || directive.isTestInclude() {
			var err error
			got, err = directive.includePatterns()
			if err != nil {
				t.Fatalf("%q: %v", test, err)
			}
		}
		_, isGenerateGoDashC, err := directive.generateGoDashC()
		if err != nil {
			t.Fatalf("%q: %v", test, err)
		}
		if len(got) != 0 || isGenerateGoDashC {
			t.Fatalf("%q: got includes %#v", test, got)
		}
	}
}

// The directives found without a parse are the ones a full parse finds, at
// the same positions, wherever a // sits in or next to strings, runes and
// other comments.
func TestDirectivesMatchParse(t *testing.T) {
	for name, src := range map[string]string{
		"string":       "package x\n\nvar s = \"//go:embed a\" //go:embed b\n",
		"escapes":      "package x\n\nvar s, r = \"\\\"//go:embed a\\\\\", '\\''//go:embed b\nvar q = '\"' //go:embed c\n",
		"raw":          "package x\n\nvar s = `\n//go:embed a\n` //go:embed b\n",
		"block":        "package x\n\n/*\n//go:embed a\n*/ //go:embed b\n/*/ //go:embed c */\n",
		"slashes":      "package x\n\nvar d = 1 / 2 //go:embed a\nvar e = 1 /* x *//2\n//go:generate go run .\n",
		"crlf":         "package x\r\n\r\nimport \"embed\"\r\n\r\n//go:embed a\r\nvar f embed.FS\r\n//go:generate\r\n",
		"line":         "package x\n\n//line other.go:10\n//go:embed a\nvar f string\n/*line more.go:20:5*/ //go:embed b\n",
		"trailing":     "package x\n\nfunc F() {\n\tF() //go:generate go run .\n}\n//go:embed",
		"header":       "//go:build linux\n\n// Package x.\n//go:generate go run ./gen\npackage x\n\nimport \"embed\" //go:embed a\n",
		"no directive": "package x\n\n// go:embed a\n//go:embedded b\n",
	} {
		t.Run(name, func(t *testing.T) {
			n, parsed := checkDirectivesMatchParse(t, name+".go", []byte(src))
			if !parsed || (n == 0) != (name == "no directive") {
				t.Fatalf("parsed: %v, directives: %d", parsed, n)
			}
		})
	}
}

// The same over every Go file of the toolchain's own source that parses.
func TestDirectivesMatchParseInGoroot(t *testing.T) {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(strings.TrimSpace(string(out)), "src")
	var files []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasSuffix(p, ".go") {
			files = append(files, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var directives atomic.Int64
	forEach(len(files), func(i int) {
		data, err := os.ReadFile(files[i])
		if err != nil {
			t.Error(err)
			return
		}
		n, _ := checkDirectivesMatchParse(t, files[i], data)
		directives.Add(int64(n))
	})
	if len(files) < 1000 || directives.Load() < 100 {
		t.Fatalf("checked %d files holding %d directives: too few to show anything", len(files), directives.Load())
	}
}

// checkDirectivesMatchParse compares the directives directivesIn finds in a
// file with those its full parse holds. It returns how many there are, and
// whether the file parses at all; one that doesn't is not compared.
func checkDirectivesMatchParse(t *testing.T, filePath string, data []byte) (int, bool) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, data, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return 0, false
	}
	var want []goDirective
	for _, group := range file.Comments {
		for _, comment := range group.List {
			if directive, ok := supportedDirective(filePath, fset.Position(comment.Slash), comment.Text); ok {
				want = append(want, directive)
			}
		}
	}
	got := directivesIn(filePath, data)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: directives\n got: %#v\nwant: %#v", filePath, got, want)
	}
	return len(want), true
}

// A file whose body does not parse is the compiler's to report, as with go
// build: the scan reads it up to its imports, and its directives still count.
func TestBodySyntaxErrorIsNoScanFailure(t *testing.T) {
	data := []byte("package x\n\nimport \"embed\"\n\n//go:embed a.txt\nvar f embed.FS\n\nfunc {{{\n")
	includes, _, err := scanGoFileDirectives("x/x.go", data, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(includes, []string{"x/a.txt"}) {
		t.Fatalf("includes: %#v", includes)
	}
}

func scanGoFileDirectives(filePath string, data []byte, test, generate bool) ([]string, []string, error) {
	directives, err := goDirectivesInFile(filePath, data)
	if err != nil {
		return nil, nil, err
	}
	var includes []string
	var modules []string

	for _, directive := range directives {
		switch {
		case directive.isEmbed():
		case generate && directive.isGenerateInclude():
		case test && directive.isTestInclude():
		default:
			if !generate {
				continue
			}
			workdir, ok, err := directive.generateGoDashC()
			if err != nil {
				return nil, nil, err
			}
			if ok {
				modules = append(modules, path.Join(directive.dir(), workdir))
			}
			continue
		}
		patterns, err := directive.includePatterns()
		if err != nil {
			return nil, nil, err
		}
		includes = append(includes, patterns...)
	}
	return includes, modules, nil
}

// writeTree writes a map of relative paths to contents under a new temp root.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, contents := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A go.mod with no module line is not a module to any Go command, and the
// toolchain's own complaint about it names no file. The scan has to.
func TestGoModMissingModuleDeclarationNamesFile(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":               "module example.com/root\n\ngo 1.25\n",
		"root.go":              "package root\n",
		"vendored/go.mod":      "// no module line here\n\ngo 1.25\n",
		"vendored/vendored.go": "package vendored\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = index.includesFor("vendored", false, false)
	if err == nil {
		t.Fatal("a go.mod with no module declaration was accepted")
	}
	if got := err.Error(); got != "vendored/go.mod: missing module declaration" {
		t.Fatalf("error did not name the file: %q", got)
	}
}

// An empty go.mod is the same fault, and reaches the same message.
func TestEmptyGoModNamesFile(t *testing.T) {
	root := writeTree(t, map[string]string{
		"a/go.mod": "",
		"a/a.go":   "package a\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := index.includesFor("a", false, false); err == nil ||
		err.Error() != "a/go.mod: missing module declaration" {
		t.Fatalf("empty go.mod: got %v", err)
	}
}

// A replace target that resolves to no module names the go.mod and the line
// that declares it, not just the target path.
func TestUnresolvableReplaceNamesDeclaringLine(t *testing.T) {
	// No module above app: containingModuleDir walks up, so an ancestor would
	// absorb the bad target instead of failing.
	root := writeTree(t, map[string]string{
		"app/go.mod": "module example.com/app\n\n" +
			"go 1.25\n\n" +
			"require example.com/lib v0.0.0\n\n" +
			"replace example.com/lib => ../nowhere\n",
		"app/app.go": "package app\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = index.includesFor("app", false, false)
	if err == nil {
		t.Fatal("an unresolvable local replace was accepted")
	}
	want := "app/go.mod:7: no Go module found for local replace target: ../nowhere"
	if got := err.Error(); got != want {
		t.Fatalf("replace error:\n got: %q\nwant: %q", got, want)
	}
}

// go build reads a local replace's target only for a module the build needs.
// A replace of a module go.mod doesn't list, with nothing else needing it, is
// unused, and go build doesn't look for its target. The scan must not fail on
// it either, or a module that builds with go build doesn't build here.
func TestUnusedReplaceOfAbsentTargetIsIgnored(t *testing.T) {
	root := writeTree(t, map[string]string{
		"app/go.mod": "module example.com/app\n\n" +
			"go 1.25\n\n" +
			"replace example.com/unused => ../nowhere\n",
		"app/app.go": "package app\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	includes, err := index.includesFor("app", false, false)
	if err != nil {
		t.Fatalf("an unused local replace failed the scan: %v", err)
	}
	for _, include := range includes {
		if strings.Contains(include, "nowhere") {
			t.Fatalf("an unused replace's target is included: %q", includes)
		}
	}
}

// One module the scan cannot read must not cost every other module its slice
// of the scan: the whole workspace shares one pass.
func TestScanRecordsFailurePerModuleAndCarriesOn(t *testing.T) {
	root := writeTree(t, map[string]string{
		"broken/go.mod":      "// no module line\n\ngo 1.25\n",
		"broken/b.go":        "package broken\n",
		"good/go.mod":        "module example.com/good\n\ngo 1.25\n",
		"good/g.go":          "package good\n",
		"good/g_test.go":     "package good\n",
		"unparseable/go.mod": "module example.com/unparseable\n\ngo 1.25\n",
		"unparseable/u.go":   "package unparseable\n\nimport {{{\n",
	})
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatalf("one bad module failed the whole scan: %v", err)
	}

	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(output, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	if got := strings.TrimSpace(read("broken.err")); got != "broken/go.mod: missing module declaration" {
		t.Errorf("broken module reason: %q", got)
	}
	if got := strings.TrimSpace(read("unparseable.err")); !strings.HasPrefix(got, "unparseable/u.go:") {
		t.Errorf("unparseable module reason did not name the file: %q", got)
	}
	if got := read("good.err"); got != "" {
		t.Errorf("a readable module recorded a reason: %q", got)
	}
	if got := read("good.inc"); !strings.Contains(got, "good/**/*.go") {
		t.Errorf("a readable module lost its includes: %q", got)
	}
	if got := strings.TrimSpace(read("good.testdirs")); got != "good" {
		t.Errorf("a readable module lost its test directories: %q", got)
	}
	// A module with no slice still gets its files, so a reader never has to
	// tell "absent" from "empty".
	if got := read("broken.inc"); got != "" {
		t.Errorf("broken module wrote includes: %q", got)
	}
}

// A directory holding a go.mod is not automatically a Go module a tool can
// work on. Handing one that is not to golangci-lint produces a complaint about
// golangci-lint, so the scan leaves it out of the module list.
func TestScanListsOnlyRealGoModules(t *testing.T) {
	root := writeTree(t, map[string]string{
		"real/go.mod": "module example.com/real\n\ngo 1.25\n",
		"real/r.go":   "package real\n",

		// A module whose only Go files are ones Go itself skips.
		"real/testdata/fixture/go.mod": "module example.com/fixture\n\ngo 1.25\n",
		"real/testdata/fixture/f.go":   "package fixture\n",

		"no-files/go.mod":    "module example.com/nofiles\n\ngo 1.25\n",
		"no-files/README.md": "no Go here\n",

		"ignored-files/go.mod":           "module example.com/ignored\n\ngo 1.25\n",
		"ignored-files/testdata/skip.go": "package skip\n",
		"ignored-files/_scratch/skip.go": "package skip\n",
		"ignored-files/.hidden/skip.go":  "package skip\n",

		"no-module-line/go.mod": "// nothing here\n\ngo 1.25\n",
		"no-module-line/n.go":   "package nomoduleline\n",

		"unparseable-mod/go.mod": "this is not a go.mod\n",
		"unparseable-mod/u.go":   "package unparseable\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"real", "real/testdata/fixture"}
	if got := index.goModules(); !reflect.DeepEqual(got, want) {
		t.Errorf("go modules:\n got: %q\nwant: %q", got, want)
	}

	// A module below a testdata directory is still a module: Go's ignore rules
	// apply below the module root, not above it.
	if reason := index.moduleSkipReason("real/testdata/fixture"); reason != "" {
		t.Errorf("a module under testdata was skipped: %s", reason)
	}
	for _, skipped := range []string{"no-files", "ignored-files"} {
		if reason := index.moduleSkipReason(skipped); reason != skipped+"/go.mod: module holds no Go files" {
			t.Errorf("%s: reason %q", skipped, reason)
		}
	}
	if reason := index.moduleSkipReason("no-module-line"); reason != "no-module-line/go.mod: missing module declaration" {
		t.Errorf("no-module-line: reason %q", reason)
	}
	if reason := index.moduleSkipReason("unparseable-mod"); !strings.HasPrefix(reason, "unparseable-mod/go.mod:") {
		t.Errorf("unparseable-mod: reason did not name the file: %q", reason)
	}

	// The list is written out for the module layer to filter discovery by.
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(output, "_modules_"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(data)); !reflect.DeepEqual(got, want) {
		t.Errorf("_modules_:\n got: %q\nwant: %q", got, want)
	}
}

// The Go version a module's commands run under comes from its own go directive,
// as written: the caller decides which image satisfies it.
func TestModuleGoVersion(t *testing.T) {
	root := writeTree(t, map[string]string{
		"minor/go.mod": "module example.com/minor\n\ngo 1.25\n",
		"minor/m.go":   "package minor\n",
		"patch/go.mod": "module example.com/patch\n\ngo 1.26.1\n",
		"patch/p.go":   "package patch\n",
		"toolchain/go.mod": "module example.com/toolchain\n\n" +
			"go 1.26.0\n\ntoolchain go1.26.1\n",
		"toolchain/t.go": "package toolchain\n",
		"none/go.mod":    "module example.com/none\n",
		"none/n.go":      "package none\n",
	})
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	for module, want := range map[string]string{
		"minor":     "1.25",
		"patch":     "1.26.1",
		"toolchain": "1.26.0",
		"none":      "",
	} {
		if got := index.goVersion(module); got != want {
			t.Errorf("%s: go version %q, want %q", module, got, want)
		}
	}

	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(output, "patch.goversion"))
	if err != nil || string(data) != "1.26.1" {
		t.Fatalf("patch.goversion: %q, %v", data, err)
	}
	// A module that declares none records nothing, so the caller supplies its
	// own fallback rather than being handed a guess.
	if data, err := os.ReadFile(filepath.Join(output, "none.goversion")); err != nil || string(data) != "" {
		t.Fatalf("none.goversion: %q, %v", data, err)
	}
}

// The go command opens every Go file of a package it loads, a symlink's target
// included, so a module's source needs what its Go files that are symlinks
// lead to: etcd's client/v3 examples are links into its tests module, which
// no replace reaches. A target the module's own patterns match, a Go file in
// its tree or a replaced module's, adds nothing. A link that is in a module
// no replace reaches adds nothing to the others, and one that leads out of the
// workspace, or to an absolute path, adds nothing at all. A pattern matches one
// path as written.
func TestIncludesFollowSymlinks(t *testing.T) {
	root := writeTree(t, map[string]string{
		"app/go.mod":                     "module example.com/app\n\ngo 1.25\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ../lib\n",
		"app/app.go":                     "package app\n",
		"app/sub/real_test.go":           "package app\n",
		"lib/go.mod":                     "module example.com/lib\n\ngo 1.25\n",
		"lib/lib.go":                     "package lib\n",
		"other/go.mod":                   "module example.com/other\n\ngo 1.25\n",
		"other/other.go":                 "package other\n",
		"tests/go.mod":                   "module example.com/tests\n\ngo 1.25\n",
		"tests/examples/example_test.go": "package app_test\n",
		"tests/chain.go":                 "package app\n",
		"tests/lib_link.go":              "package lib\n",
		"tests/x.go":                     "package other\n",
		"tests/ex[1]/brk_test.go":        "package app_test\n",
		"mid/placeholder":                "",
		"ext/abs.go":                     "package ext\n",
	})
	// Out of the workspace: a file beside its root.
	if err := os.WriteFile(filepath.Join(filepath.Dir(root), "out.go"), []byte("package out\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		// A test link to another module's file.
		"app/example_test.go": "../tests/examples/example_test.go",
		// A chain, through a link that is in no module.
		"app/chain.go": "../mid/hop.go",
		"mid/hop.go":   "../tests/chain.go",
		// A target in the module's tree, which its patterns match.
		"app/inside_test.go": "sub/real_test.go",
		// A name a pattern reads specially.
		"app/brk_test.go": "../tests/ex[1]/brk_test.go",
		// A link in a module the app replaces.
		"lib/link.go": "../tests/lib_link.go",
		// A link in a module no replace reaches from app.
		"other/x.go": "../tests/x.go",
		// Out of the workspace, and absolute.
		"app/out.go": "../../out.go",
		"app/abs.go": filepath.Join(root, "ext", "abs.go"),
	} {
		if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(link))); err != nil {
			t.Fatal(err)
		}
	}
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	// A module's patterns are its base patterns, then those of the modules it
	// replaces, then the files its links lead to.
	includes := func(module string, replaced ...string) (base, links []string) {
		t.Helper()
		got, err := index.includesFor(module, false, false)
		if err != nil {
			t.Fatal(err)
		}
		n := len(includeBasePatterns(module))
		for _, r := range replaced {
			n += len(includeBasePatterns(r))
		}
		return got[:n], got[n:]
	}
	base, links := includes("app", "lib")
	if want := append(includeBasePatterns("app"), includeBasePatterns("lib")...); !reflect.DeepEqual(base, want) {
		t.Errorf("app's base patterns:\n got: %q\nwant: %q", base, want)
	}
	// In the order of the links' paths: brk_test.go, chain.go, example_test.go,
	// then lib's.
	want := []string{
		`tests/ex\[1\]/brk_test.go`,
		"mid/hop.go",
		"tests/chain.go",
		"tests/examples/example_test.go",
		"tests/lib_link.go",
	}
	if !reflect.DeepEqual(links, want) {
		t.Errorf("app's link patterns:\n got: %q\nwant: %q", links, want)
	}
	if _, links := includes("other"); !reflect.DeepEqual(links, []string{"tests/x.go"}) {
		t.Errorf("other's link patterns: %q", links)
	}
	if _, links := includes("lib"); !reflect.DeepEqual(links, []string{"tests/lib_link.go"}) {
		t.Errorf("lib's link patterns: %q", links)
	}
	if _, links := includes("tests"); len(links) != 0 {
		t.Errorf("tests holds no link, but its link patterns are %q", links)
	}
}

func TestLiteralPattern(t *testing.T) {
	for in, want := range map[string]string{
		"a/b.go":     "a/b.go",
		"a/[1].go":   `a/\[1\].go`,
		"a/x*?.go":   `a/x\*\?.go`,
		"a/b^c.go":   `a/b\^c.go`,
		`a/b\c.go`:   `a/b\\c.go`,
		"!x.go":      `\!x.go`,
		"a/!x.go":    "a/!x.go",
		"a b/c d.go": "a b/c d.go",
	} {
		if got := literalPattern(in); got != want {
			t.Errorf("literalPattern(%q) = %q, want %q", in, got, want)
		}
	}
}
