package main

import (
	"encoding/json"
	"fmt"
	"go/build"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A header with go:embed lines goes on past them, so go/build's scan of its
// imports stops at a token before the end of the file: up to Go 1.25, it only
// looks for go:embed lines then, and without them go build -n leaves the
// package's embed configuration out. github.com/vito/booklit's errhtml, a
// package its main package imports, has the first shape here.
func TestHeaderEndsAfterEmbeds(t *testing.T) {
	for name, src := range map[string]string{
		"single": "package errhtml\n\nimport \"embed\"\n\n//go:embed *.tmpl *.css\nvar Assets embed.FS\n",
		"block":  "package x\n\nimport (\n\t\"embed\"\n\t\"fmt\"\n)\n\n//go:embed *.tmpl\nvar files embed.FS\n\nfunc F() { fmt.Println(files) }\n",
		"blank":  "package x\n\nimport _ \"embed\"\n\nvar (\n\t//go:embed a.tmpl\n\ta string\n\t//go:embed b.css\n\tb string\n)",
	} {
		t.Run(name, func(t *testing.T) {
			header := goHeader(name+".go", []byte(src))
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "", header, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("header does not parse: %v\n%s", err, header)
			}
			var end token.Pos
			for _, d := range f.Decls {
				end = max(end, d.End())
			}
			rest := header[fset.Position(end).Offset:]
			var s scanner.Scanner
			s.Init(token.NewFileSet().AddFile("", -1, len(rest)), rest, nil, scanner.ScanComments)
			stops := false
			for {
				_, tok, lit := s.Scan()
				if tok == token.EOF {
					break
				}
				if tok != token.COMMENT && !(tok == token.SEMICOLON && lit == "\n") {
					stops = true
					break
				}
			}
			if !stops {
				t.Errorf("the header ends in comments after its imports, where go/build's import scan reaches the end of the file:\n%s", header)
			}

			// The patterns go/build finds, which go build -n embeds: the
			// same in the header as in the source.
			pkg, err := build.ImportDir(writeTree(t, map[string]string{"x.go": string(header)}), 0)
			if err != nil {
				t.Fatal(err)
			}
			want, err := build.ImportDir(writeTree(t, map[string]string{"x.go": src}), 0)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(pkg.EmbedPatterns, want.EmbedPatterns) || len(want.EmbedPatterns) == 0 {
				t.Errorf("go/build finds embed patterns %q in the header, %q in the source", pkg.EmbedPatterns, want.EmbedPatterns)
			}
		})
	}
	// A header without go:embed lines is as before.
	if src := "package x\n\nimport \"fmt\"\n\nfunc F() { fmt.Println() }\n"; string(goHeader("x.go", []byte(src))) != "package x\n\nimport \"fmt\"\n" {
		t.Errorf("header without embeds: %q", goHeader("x.go", []byte(src)))
	}
}

// A test may be named in any script: the go module's test search matched
// such names with ripgrep's Unicode \w, and discovery must still find them.
func TestFileKindsFindsUnicodeTestNames(t *testing.T) {
	root := writeTree(t, map[string]string{
		"x_test.go": "package x\n\nimport \"testing\"\n\nfunc Test中文(t *testing.T) {}\n",
		"y_test.go": "package x\n\nimport \"testing\"\n\nfunc Fuzzé(ф *testing.F) {}\n",
	})
	for _, name := range []string{"x_test.go", "y_test.go"} {
		src, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if k, _ := fileKinds(name, src, true); k != "t" {
			t.Errorf("%s: kinds %q; want a test", name, k)
		}
	}
}

func TestScanIndexesTestNames(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod": "module example.com/root\n\ngo 1.26.1\n",
		"a_test.go": `package root
import "testing"
func TestZ(t *testing.T) {}
func Fuzzé(ф *testing.F) {}
func Example() {
	// Output:
}
func TestMain(m *testing.M) {}
func Testify(t *testing.T) {}
func TestWrong(n int) {}
`,
		"z_test.go":                        "//go:build !never\n\npackage root\nimport \"testing\"\nfunc Test中文(t *testing.T) {}\nfunc TestZ(t *testing.T) {}\n",
		"sub/a_test.go":                    "package sub\nimport \"testing\"\nfunc TestZ(t *testing.T) {}\n",
		"sub/main.go":                      "package main\nfunc main() {}\n",
		"testdata/a_test.go":               "package ignored\nimport \"testing\"\nfunc TestIgnored(t *testing.T) {}\n",
		"vendor/example.com/lib/a_test.go": "package lib\nimport \"testing\"\nfunc TestVendored(t *testing.T) {}\n",
		"_ignored/a_test.go":               "package ignored\nimport \"testing\"\nfunc TestIgnored(t *testing.T) {}\n",
		"nested/go.mod":                    "module example.com/nested\n\ngo 1.26.1\n",
		"nested/a_test.go":                 "package nested\nimport \"testing\"\nfunc TestNested(t *testing.T) {}\n",
	})
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	catalog := readDiscoveryCatalog(t, output)
	// testdata, _ignored and vendored directories hold no packages.
	for module, want := range map[string][]string{".": {".", "sub"}, "nested": {"nested"}} {
		var dirs []string
		for _, pkg := range catalog.Packages[module] {
			dirs = append(dirs, pkg.Directory)
		}
		if !slices.Equal(dirs, want) {
			t.Errorf("module %q packages = %q; want %q", module, dirs, want)
		}
	}
	for _, tc := range []struct{ pkg, module, names string }{
		{".", ".", "TestZ\nFuzzé\nExample\nTest中文\nTestZ"},
		{"sub", ".", "TestZ"},
		{"nested", "nested", "TestNested"},
	} {
		pkg := catalogPackage(t, catalog, tc.module, tc.pkg)
		if strings.Join(pkg.Tests, "\n") != tc.names {
			t.Errorf("%s: got %#v; want module %q names %q", tc.pkg, pkg, tc.module, tc.names)
		}
	}
}

func TestDiscoveryIndexKeepsPackageKeysDistinct(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":               "module example.com/index\n\ngo 1.26.1\n",
		"main.go":              "package main\nfunc main() {}\n",
		"tests/main.go":        "package main\nfunc main() {}\n",
		"tests/module/main.go": "package main\nfunc main() {}\n",
		"module/tests/main.go": "package main\nfunc main() {}\n",
	})
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	catalog := readDiscoveryCatalog(t, output)
	for _, key := range []string{".", "tests", "tests/module", "module/tests"} {
		pkg := catalogPackage(t, catalog, ".", key)
		if pkg.Tests == nil || len(pkg.Tests) != 0 {
			t.Errorf("%s: got %#v; want an empty test array", key, pkg)
		}
	}
	paths := make([]string, len(catalog.Packages["."]))
	for i, pkg := range catalog.Packages["."] {
		paths[i] = pkg.Directory
	}
	if !slices.IsSorted(paths) {
		t.Errorf("package records are not in byte order: %q", paths)
	}
}

// Discovery lists only the tests go test builds and runs: a test file must
// build for the platform, with the configured cgo, Go version and GOFLAGS
// tags, and an example needs an output comment go test recognizes.
func TestDiscoveryListsOnlyTestsGoTestBuilds(t *testing.T) {
	test := func(name string) string { return "func " + name + "(t *testing.T) {}\n" }
	otherOS := "windows"
	if runtime.GOOS == otherOS {
		otherOS = "linux"
	}
	examples := "func ExampleShown() {\n\t// Output: shown\n}\n" +
		"func ExampleBlock() {\n\t/* Output: block */\n}\n" +
		"func ExampleHidden() {\n}\n" +
		"func ExampleTrailing() {\n\t// Output: trailing\n\n\t// A later comment means go test doesn't run it.\n}\n"
	root := writeTree(t, map[string]string{
		"go.mod":                     "module example.com/c\n\ngo 1.22\n",
		"a_test.go":                  "package c\nimport \"testing\"\n" + test("TestBuilt") + examples,
		"never_test.go":              "//go:build never\n\npackage c\nimport \"testing\"\n" + test("TestNever"),
		"tagged_test.go":             "//go:build integration\n\npackage c\nimport \"testing\"\n" + test("TestTagged"),
		"os_" + otherOS + "_test.go": "package c\nimport \"testing\"\n" + test("TestOtherOS"),
		"cgo_test.go":                "//go:build cgo\n\npackage c\nimport \"testing\"\n" + test("TestCgo"),
		"newer_test.go":              "//go:build go1.23\n\npackage c\nimport \"testing\"\n" + test("TestNewerGo"),
		"module_go_test.go":          "//go:build go1.22\n\npackage c\nimport \"testing\"\n" + test("TestModuleGo"),
		"excluded/excluded_test.go":  "//go:build never\n\npackage excluded\nimport \"testing\"\n" + test("TestExcluded"),
	})
	built := []string{"TestBuilt", "ExampleShown", "ExampleBlock"}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, append(built, "TestModuleGo")},
		{[]string{"--goflags", "-count=1\t'-tags=other integration'"}, append(built, "TestModuleGo", "TestTagged")},
		{[]string{"--go-version", "go1.26.1", "--cgo"}, append(built, "TestCgo", "TestModuleGo", "TestNewerGo")},
	} {
		output := t.TempDir()
		if err := runAll(append([]string{"--root", root, "--output-dir", output}, tc.args...)); err != nil {
			t.Fatal(err)
		}
		catalog := readDiscoveryCatalog(t, output)
		if packages := catalog.Packages["."]; len(packages) != 1 || !slices.Equal(packages[0].Tests, tc.want) {
			t.Errorf("%q: packages %#v; want only . with tests %q", tc.args, packages, tc.want)
		}
	}
}

// The index says whether any test file with tests names a Go release or cgo in
// its build constraints: with a custom base, only then does discovery need the
// base's go, rather than its environment.
func TestDiscoveryIndexNamesToolchainTags(t *testing.T) {
	test := func(name string) string { return "func " + name + "(t *testing.T) {}\n" }
	head := "package c\nimport \"testing\"\n"
	for name, tc := range map[string]struct {
		files map[string]string
		want  toolchainTags
	}{
		"platform and custom tags only": {map[string]string{
			"a_test.go":       "//go:build linux && !windows\n\n" + head + test("TestA"),
			"b_test.go":       "//go:build integration || amd64\n\n" + head + test("TestB"),
			"c_linux_test.go": head + test("TestC"),
		}, toolchainTags{}},
		"a release tag": {map[string]string{
			"a_test.go": "// Copyright\n\n//go:build !go1.23\n\n" + head + test("TestA"),
		}, toolchainTags{Release: true}},
		"cgo in an old-style line": {map[string]string{
			"a_test.go": "/* a block\n   comment */\n// +build cgo\n\n" + head + test("TestA"),
		}, toolchainTags{Cgo: true}},
		"files without tests don't count": {map[string]string{
			"a.go":           "//go:build cgo\n\npackage c\n",
			"helper_test.go": "//go:build go1.23\n\n" + head + "func helper() {}\n",
			"a_test.go":      head + test("TestA"),
		}, toolchainTags{}},
		"a constraint after the package clause doesn't count": {map[string]string{
			"a_test.go": head + test("TestA") + "//go:build cgo\n",
		}, toolchainTags{}},
		"after a byte order mark": {map[string]string{
			"a_test.go": "\ufeff//go:build go1.26\n\n" + head + test("TestA"),
		}, toolchainTags{Release: true}},
		"after block comments ending and starting on one line": {map[string]string{
			"a_test.go": "/* one\n*/ /* two */\n//go:build cgo\n\n" + head + test("TestA"),
		}, toolchainTags{Cgo: true}},
		"an unparsable header asks the toolchain": {map[string]string{
			"a_test.go": "//go:build linux\n\npackage\n" + test("TestA"),
		}, toolchainTags{Release: true, Cgo: true}},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"go.mod": "module example.com/c\n\ngo 1.22\n"}
			for file, src := range tc.files {
				files[file] = src
			}
			root := writeTree(t, files)
			output := t.TempDir()
			if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(output, discoveryCatalogFile))
			if err != nil {
				t.Fatal(err)
			}
			var catalog discoveryCatalog
			if err := json.Unmarshal(data, &catalog); err != nil {
				t.Fatal(err)
			}
			if catalog.Toolchain != tc.want {
				t.Errorf("toolchain %+v; want %+v", catalog.Toolchain, tc.want)
			}
		})
	}
}

// GOFLAGS is split as cmd/go splits it, and its last -tags is parsed as
// cmd/go's -tags flag parses it.
func TestTestConfigReadsGOFLAGSTags(t *testing.T) {
	for goflags, want := range map[string][]string{
		"":                           nil,
		"-count=1":                   nil,
		"-tags=a,b":                  {"a", "b"},
		"--tags=a,,b":                {"a", "b"},
		"-count=1\t-tags=a\n-race":   {"a", "race"},
		"-tags=a -tags=b":            {"b"},
		`"-tags=a b" -count=1`:       {"a", "b"},
		`'-tags=a' '-ldflags=-s -w'`: {"a"},
		"-tags=":                     nil,
		"-race -tags=a":              {"a", "race"},
		"--race=true -asan=false":    {"race"},
		"-msan -race -msan=0":        {"race"},
	} {
		config, err := newTestConfig(goflags, "", false)
		if err != nil || !slices.Equal(config.tags, want) {
			t.Errorf("GOFLAGS %q: tags %q, %v; want %q", goflags, config.tags, err, want)
		}
	}
	if _, err := newTestConfig("'-tags=a", "", false); err == nil {
		t.Error("accepted an unterminated quote")
	}
}

// A module's own directory is its first package in workspace-path order, even
// beside a directory whose relative name sorts before ".".
func TestDiscoveryIndexOrdersNestedModuleByWorkspacePath(t *testing.T) {
	root := writeTree(t, map[string]string{
		"m/go.mod":              "module example.com/m\n\ngo 1.26.1\n",
		"m/m_test.go":           "package m\nimport \"testing\"\nfunc TestRoot(t *testing.T) {}\n",
		"m/-tools/t_test.go":    "package tools\nimport \"testing\"\nfunc TestTools(t *testing.T) {}\n",
		"m/tools/tools_test.go": "package tools\nimport \"testing\"\nfunc TestMore(t *testing.T) {}\n",
	})
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, pkg := range readDiscoveryCatalog(t, output).Packages["m"] {
		paths = append(paths, pkg.Directory)
	}
	if want := []string{"m", "m/-tools", "m/tools"}; !slices.Equal(paths, want) {
		t.Errorf("package records = %q; want %q", paths, want)
	}
}

// The index lists the modules with a go:generate line, in module order, so a
// listing of generators reads the catalogues of those and no others. A
// directive counts in a test file too, and does not without a command, with a
// space after the slashes, or under testdata.
func TestDiscoveryIndexListsModulesWithGenerate(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":            "module example.com/root\n\ngo 1.26.1\n",
		"main.go":           "package main\n\n//go:generate go version\nfunc main() {}\n",
		"a/go.mod":          "module example.com/a\n\ngo 1.26.1\n",
		"a/a.go":            "package a\n\n//go:generate go version\n",
		"b/go.mod":          "module example.com/b\n\ngo 1.26.1\n",
		"b/b_test.go":       "package b\nimport \"testing\"\nfunc TestB(t *testing.T) {}\n",
		"c/go.mod":          "module example.com/c\n\ngo 1.26.1\n",
		"c/sub/c_test.go":   "package sub\nimport \"testing\"\n//go:generate go version\nfunc TestC(t *testing.T) {}\n",
		"d/go.mod":          "module example.com/d\n\ngo 1.26.1\n",
		"d/d.go":            "package d\n\n//go:generate\n// go:generate go version\n",
		"e/go.mod":          "module example.com/e\n\ngo 1.26.1\n",
		"e/testdata/gen.go": "package ignored\n\n//go:generate go version\n",
	})
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	catalog := readDiscoveryCatalog(t, output)
	// The list is in the roots' order, which sorts each root's go.mod: the
	// root module "." comes after "a" and "c".
	var want []string
	for _, root := range catalog.Roots {
		if root == "." || root == "a" || root == "c" {
			want = append(want, root)
		}
	}
	if len(want) != 3 {
		t.Fatalf("roots = %q; want \".\", \"a\" and \"c\" among them", catalog.Roots)
	}
	if !slices.Equal(catalog.Generators, want) {
		t.Errorf("modules with a go:generate line = %q; want %q, the roots' order", catalog.Generators, want)
	}
}

func TestDiscoveryGenerateTreeHoldsTheGenerateDirectories(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":              "module example.com/root\n\ngo 1.26.1\n",
		"a.go":                "package root\n",
		"b.go":                "package root\n\n//go:generate go version\n",
		"c.go":                "package root\n\n//go:generate go env\n",
		"plain/plain.go":      "package plain\n\n// go:generate go version\n",
		"sub/go.mod":          "module example.com/sub\n\ngo 1.26.1\n",
		"sub/pkg/pkg_test.go": "package pkg\n\n//go:generate\tgo version\n",
		// Go's package patterns leave testdata out, but go generate runs
		// there when the directory is named.
		"testdata/gen/gen.go": "package gen\n\n//go:generate go version\n",
	})
	// Discovery's listing and the generate scan write the same tree.
	for _, mode := range [][]string{{"--test"}, {"--generate"}} {
		output := t.TempDir()
		if err := runAll(append(mode, "--root", root, "--output-dir", output)); err != nil {
			t.Fatal(err)
		}
		tree := os.DirFS(filepath.Join(output, discoveryGenerateDir))
		var got []string
		if err := fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				got = append(got, p)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		want := []string{"b.go", "sub/pkg/pkg_test.go", "testdata/gen/gen.go"}
		if !slices.Equal(got, want) {
			t.Errorf("%v: generate tree = %q; want %q", mode, got, want)
		}
	}

	// A workspace with no go:generate line still has a tree to search.
	root = writeTree(t, map[string]string{
		"go.mod": "module example.com/none\n\ngo 1.26.1\n",
		"a.go":   "package none\n",
	})
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(output, discoveryGenerateDir))
	if err != nil || len(entries) != 0 {
		t.Errorf("generate tree without go:generate lines = %v, %v; want an empty directory", entries, err)
	}
}

type completeDiscoveryCatalog struct {
	Roots      []string
	Generators []string
	Modules    map[string][]string
	Packages   map[string][]discoveryPackage
}

func catalogPackage(t *testing.T, catalog completeDiscoveryCatalog, module, directory string) discoveryPackage {
	t.Helper()
	for _, pkg := range catalog.Packages[module] {
		if pkg.Directory == directory {
			return pkg
		}
	}
	t.Fatalf("package %q not found in module %q", directory, module)
	return discoveryPackage{}
}

func readDiscoveryCatalog(t *testing.T, output string) completeDiscoveryCatalog {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(output, discoveryCatalogFile))
	if err != nil {
		t.Fatal(err)
	}
	var catalog discoveryCatalog
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}
	complete := completeDiscoveryCatalog{
		Roots: catalog.Roots, Generators: catalog.Generators,
		Modules: map[string][]string{}, Packages: map[string][]discoveryPackage{},
	}
	for root, ordinal := range catalog.Modules {
		data, err := os.ReadFile(filepath.Join(output, discoveryModulesDir, strconv.Itoa(ordinal)+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var module discoveryModule
		if err := json.Unmarshal(data, &module); err != nil {
			t.Fatal(err)
		}
		complete.Modules[root] = module.Lines
		complete.Packages[root] = module.Packages
	}
	return complete
}

func TestDiscoveryModuleFilesKeepPathAndTestDataSeparate(t *testing.T) {
	longRoot := strings.Repeat("a", 120) + "/" + strings.Repeat("b", 120)
	roots := []string{".", "0.json", "index.json", "parts/0.json", longRoot}
	files := map[string]string{}
	for i, root := range roots {
		files[filepath.Join(root, "go.mod")] = fmt.Sprintf("module example.com/module%d\n\ngo 1.26.1\n", i)
		files[filepath.Join(root, "main_test.go")] = fmt.Sprintf("package example\nimport \"testing\"\nfunc TestCatalogueMarker%d(t *testing.T) {}\n", i)
	}
	root := writeTree(t, files)
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(output, discoveryCatalogFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "TestCatalogueMarker") {
		t.Fatal("reading the small module index would also read test data")
	}
	catalog := readDiscoveryCatalog(t, output)
	if len(catalog.Roots) != len(roots) {
		t.Fatalf("module roots = %q; want %q", catalog.Roots, roots)
	}
	for i, module := range roots {
		pkg := catalogPackage(t, catalog, module, module)
		if len(pkg.Tests) != 1 || pkg.Tests[0] != fmt.Sprintf("TestCatalogueMarker%d", i) {
			t.Errorf("module %q read another module's data: %#v", module, pkg)
		}
	}
}

func TestGoIgnoresVendoredPackages(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"vendor/example.com/lib/a_test.go", true},
		{"pkg/vendor/lib/a_test.go", true},
		{"vendor/a_test.go", false},
		{"pkg/vendor/a_test.go", false},
		{"vendored/a_test.go", false},
	} {
		if got := goIgnores(tc.path); got != tc.want {
			t.Errorf("goIgnores(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// Generated files can hold lines longer than any scanner buffer.
func TestFileKindsReadsLongLines(t *testing.T) {
	root := writeTree(t, map[string]string{
		"gen.go": "package main\n\nvar x = \"" + strings.Repeat("a", 17<<20) + "\"\n\nfunc main() {}\n",
	})
	src, err := os.ReadFile(filepath.Join(root, "gen.go"))
	if err != nil {
		t.Fatal(err)
	}
	if k, _ := fileKinds("gen.go", src, false); k != "m" {
		t.Errorf("kinds %q; want a main package", k)
	}
}

// A Go file that can't be read fails its own module's scan, as before, and
// leaves the header pack and discovery of the other modules whole.
func TestUnreadableFileStaysInItsModule(t *testing.T) {
	root := writeTree(t, map[string]string{
		"a/go.mod":  "module example.com/a\n\ngo 1.25\n",
		"a/main.go": "package main\n\nfunc main() {}\n",
		"b/go.mod":  "module example.com/b\n\ngo 1.25\n",
		"b/main.go": "package main\n\nfunc main() {}\n",
	})
	if err := os.Symlink(filepath.Join(root, "missing.go"), filepath.Join(root, "b", "broken.go")); err != nil {
		t.Fatal(err)
	}
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatalf("one unreadable file failed the whole scan: %v", err)
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(output, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	catalog := readDiscoveryCatalog(t, output)
	for _, root := range []string{"a", "b"} {
		if want := "package\t" + root + "\t.\tm"; !slices.Contains(catalog.Modules[root], want) {
			t.Errorf("discovery lost %q: %q", want, catalog.Modules[root])
		}
	}
	if pack := read(headerPackFile); !strings.Contains(pack, "a/main.go\n") || !strings.Contains(pack, "b/main.go\n") {
		t.Errorf("header pack lost a readable file")
	}
	if got := read("a.err"); got != "" {
		t.Errorf("a readable module recorded a reason: %q", got)
	}
	if got := read("b.err"); !strings.Contains(got, "broken.go") {
		t.Errorf("the unreadable file's module reason: %q", got)
	}
}

// The header pack holds what a build plan reads of a //go:embed's files that
// the plan's view of the source leaves out: test files, as headers, and the
// files in a directory named like a Go file, whole.
func TestHeaderPackHoldsEmbeddable(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":                     "module example.com/x\n\ngo 1.25\n",
		"x.go":                       "package x\n",
		"x_test.go":                  "package x\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"body\") }\n",
		"tmpl/_dagger.gen.go/a.tmpl": "{{ .A }}\n",
	})
	if err := os.Symlink("a.tmpl", filepath.Join(root, "tmpl", "_dagger.gen.go", "link.tmpl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("x_test.go", filepath.Join(root, "link_test.go")); err != nil {
		t.Fatal(err)
	}
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(output, headerPackFile))
	if err != nil {
		t.Fatal(err)
	}
	pack := string(data)
	if !strings.Contains(pack, "x_test.go\n") || strings.Contains(pack, "body") {
		t.Errorf("the test file is not in the pack as its header:\n%s", pack)
	}
	if !strings.Contains(pack, "tmpl/_dagger.gen.go/a.tmpl\n") || !strings.Contains(pack, "{{ .A }}") {
		t.Errorf("the file in a directory named like a Go file is not in the pack whole:\n%s", pack)
	}
	if want := fmt.Sprintf("tmpl/_dagger.gen.go/link.tmpl\n%o\n6\na.tmpl\n", uint32(fs.ModeSymlink|0o777)); !strings.Contains(pack, want) {
		t.Errorf("the symlink is not in the pack as one:\n%s", pack)
	}
	if want := fmt.Sprintf("link_test.go\n%o\n9\nx_test.go\n", uint32(fs.ModeSymlink|0o777)); !strings.Contains(pack, want) {
		t.Errorf("the test file symlink is not in the pack as one:\n%s", pack)
	}
}

// packEntry is one entry of a header pack.
type packEntry struct {
	mode uint32
	data string
}

// packEntries reads the header pack that index writes. After its first line,
// each entry is its path, its mode in octal and its length, on lines of their
// own, then that many bytes of data and a newline. A path twice is a fatal
// error.
func packEntries(t *testing.T, index *localIndex) map[string]packEntry {
	t.Helper()
	out := filepath.Join(t.TempDir(), headerPackFile)
	if err := index.writeHeaderPack(out); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	rest, ok := strings.CutPrefix(string(raw), "gohdr 1\n")
	if !ok {
		t.Fatalf("not a header pack: %q", raw)
	}
	entries := map[string]packEntry{}
	for rest != "" {
		var name, mode, size string
		var found bool
		if name, rest, found = strings.Cut(rest, "\n"); !found {
			t.Fatalf("truncated entry %q", name)
		}
		if mode, rest, found = strings.Cut(rest, "\n"); !found {
			t.Fatalf("truncated entry %q", name)
		}
		if size, rest, found = strings.Cut(rest, "\n"); !found {
			t.Fatalf("truncated entry %q", name)
		}
		m, err := strconv.ParseUint(mode, 8, 32)
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(size)
		if err != nil || len(rest) < n+1 {
			t.Fatalf("entry %q: size %q, %d bytes left", name, size, len(rest))
		}
		if _, dup := entries[name]; dup {
			t.Fatalf("entry %q is in the pack twice", name)
		}
		entries[name] = packEntry{mode: uint32(m), data: rest[:n]}
		rest = rest[n+1:]
	}
	return entries
}

// The header pack holds the Go files that symlinks lead to when they lie in no
// module of the root, as a link of a module whose source holds the trees it
// replaces and not those of other modules does: the go command opens every
// Go file of a package, and the plan, which reads the pack alone, fails on a
// link to nothing. A file in a module of the root is in the pack once, and a
// link to nothing adds nothing.
func TestHeaderPackHoldsLinkTargets(t *testing.T) {
	root := writeTree(t, map[string]string{
		"lib/go.mod":   "module example.com/lib\n\ngo 1.25\n",
		"lib/lib.go":   "package lib\n",
		"other/go.mod": "module example.com/other\n\ngo 1.25\n",
		"other/o.go":   "package lib\n\nimport \"os\"\n\nvar _ = os.Args\n",
		// In no module of the root:
		"tests/examples/example_test.go": "package lib_test\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/lib\"\n)\n\nfunc ExampleAnswer() { fmt.Println(\"body\") }\n",
		"more/real.go":                   "package lib\n\nimport \"strings\"\n\nvar _ = strings.ToUpper\n",
	})
	if err := os.MkdirAll(filepath.Join(root, "mid"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"lib/example_test.go": "../tests/examples/example_test.go",
		"lib/chain.go":        "../mid/hop.go",
		"mid/hop.go":          "../more/real.go",
		"lib/in.go":           "../other/o.go",
		"lib/gone.go":         "../missing/gone.go",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	entries := packEntries(t, index)

	example, ok := entries["tests/examples/example_test.go"]
	if !ok || !strings.Contains(example.data, "\"example.com/lib\"") || strings.Contains(example.data, "body") {
		t.Errorf("the target of a test file's link, in no module, is not in the pack as its header: %+v", example)
	}
	for file, imported := range map[string]string{"mid/hop.go": "strings", "more/real.go": "strings"} {
		if e, ok := entries[file]; !ok || !strings.Contains(e.data, "\""+imported+"\"") {
			t.Errorf("%s, in a chain of links that leads out of every module, is not in the pack as its header: %+v", file, e)
		}
	}
	if link := entries["lib/example_test.go"]; link.mode&uint32(fs.ModeSymlink) == 0 || link.data != "../tests/examples/example_test.go" {
		t.Errorf("the test file's link is not in the pack as a link: %+v", link)
	}
	if _, ok := entries["other/o.go"]; !ok {
		t.Errorf("a file of a module of the root is not in the pack")
	}
	if _, ok := entries["missing/gone.go"]; ok {
		t.Errorf("a link to nothing put its target in the pack")
	}

	// With the module's tree holding the links' targets, nothing is added.
	inside := writeTree(t, map[string]string{
		"go.mod":        "module example.com/in\n\ngo 1.25\n",
		"a.go":          "package in\n",
		"sub/x_test.go": "package in\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n",
	})
	if err := os.Symlink("sub/x_test.go", filepath.Join(inside, "link_test.go")); err != nil {
		t.Fatal(err)
	}
	insideIndex, err := indexLocal(inside)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range packEntries(t, insideIndex) {
		names = append(names, name)
	}
	slices.Sort(names)
	if want := []string{"a.go", "go.mod", "link_test.go", "sub/x_test.go"}; !slices.Equal(names, want) {
		t.Errorf("the pack of a root whose links lead inside it holds %q, want %q", names, want)
	}
}

// The header pack holds a go.work whole, as it holds go.mod files: the plan
// follows its replacements to the source's directories.
func TestHeaderPackHoldsGoWork(t *testing.T) {
	work := "go 1.25\n\nuse ./app\n\nreplace example.com/original => ./fork\n"
	root := writeTree(t, map[string]string{
		"go.work":      work,
		"app/go.mod":   "module example.com/app\n\ngo 1.25\n",
		"app/main.go":  "package main\n\nimport _ \"example.com/original\"\n\nfunc main() {}\n",
		"fork/go.mod":  "module example.com/fork\n\ngo 1.25\n",
		"fork/fork.go": "package fork\n",
	})
	output := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", output}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(output, headerPackFile))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("go.work\n644\n%d\n%s\n", len(work), work); !strings.Contains(string(data), want) {
		t.Errorf("the header pack doesn't hold go.work whole:\n%s", data)
	}
}

// A build's source is scanned for its headers alone, and holds what the
// workspace's scan holds of the same files.
func TestHeadersOnlyWritesTheScansPack(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":   "module example.com/root\n\ngo 1.26.1\n",
		"main.go":  "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println() }\n",
		"a/go.mod": "module example.com/a\n\ngo 1.26.1\n",
		"a/a.go":   "package a\n\n//go:embed data\nvar data string\n",
		"a/data":   "data\n",
	})
	scan, headers := t.TempDir(), filepath.Join(t.TempDir(), "output")
	if err := runAll([]string{"--root", root, "--output-dir", scan}); err != nil {
		t.Fatal(err)
	}
	if err := runAll([]string{"--headers-only", "--root", root, "--output-dir", headers}); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadDir(headers)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 || written[0].Name() != headerPackFile {
		t.Fatalf("wrote %v, want only %s", written, headerPackFile)
	}
	var packs [2]string
	for i, dir := range []string{scan, headers} {
		data, err := os.ReadFile(filepath.Join(dir, headerPackFile))
		if err != nil {
			t.Fatal(err)
		}
		packs[i] = string(data)
	}
	if packs[0] != packs[1] || !strings.Contains(packs[1], "a/a.go\n") {
		t.Errorf("the header pack alone differs from the scan's:\n%q\n%q", packs[0], packs[1])
	}
}
