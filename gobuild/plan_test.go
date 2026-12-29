package main

import (
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

var testRoots = roots{Src: "/src", Mod: "/go/pkg/mod", Cwd: "/src"}

// mainLink is a main package's compile and link, as go build -n prints them,
// with extra lines for the package's compile step.
func mainLink(compile ...string) string {
	return strings.Join(append(append([]string{
		"mkdir -p $WORK/b001/",
		"",
		"#",
		"# example.com/m",
		"#",
		"",
	}, compile...),
		"cat >$WORK/b001/importcfg.link << 'EOF' # internal",
		"packagefile example.com/m=$WORK/b001/_pkg_.a",
		"EOF",
		"mkdir -p $WORK/b001/exe/",
		"cd .",
		"/usr/local/go/pkg/tool/linux_amd64/link -o $WORK/b001/exe/a.out -importcfg $WORK/b001/importcfg.link -buildmode=exe $WORK/b001/_pkg_.a",
		"mv $WORK/b001/exe/a.out /gobuild/out/out",
	), "\n")
}

func TestShellWords(t *testing.T) {
	got := shellWords(`a 'b c' "d \"e\"" f\ g "-ldflags=\"-O2\" \"-g\""`)
	want := []string{"a", "b c", `d "e"`, "f g", `-ldflags="-O2" "-g"`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("shellWords: %q, want %q", got, want)
	}
	got = shellWords(" a\tb  -o=c/d ")
	want = []string{"a", "b", "-o=c/d"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("shellWords, nothing quoted: %q, want %q", got, want)
	}
}

// workRefs finds what reWorkRef does, in the same order.
func TestWorkRefs(t *testing.T) {
	for _, l := range []string{
		"",
		"$WORK/b",
		"$WORK/bx $WORK/b7",
		"packagefile fmt=$WORK/b012/_pkg_.a",
		"cd $WORK/b001 && x $WORK/b002/a $WORK/b002/b $$WORK/b3",
		"$WORK/b12$WORK/b34x",
		"./$WORK/b5/x",
	} {
		var want []string
		for _, m := range reWorkRef.FindAllStringSubmatch(l, -1) {
			want = append(want, m[1])
		}
		got := slices.Collect(workRefs(l))
		if !slices.Equal(got, want) {
			t.Errorf("workRefs(%q) = %q, want %q", l, got, want)
		}
		if first := firstWorkRef(l); (len(want) == 0 && first != "") || (len(want) > 0 && first != want[0]) {
			t.Errorf("firstWorkRef(%q) = %q, want the first of %q", l, first, want)
		}
	}
}

// mayNameInput leaves out only lines addInputs finds nothing in.
func TestMayNameInput(t *testing.T) {
	r := roots{Src: "/src/p", Mod: "/gobuild/modcache", Cwd: "/src/p"}
	for _, l := range []string{
		"packagefile fmt=$WORK/b012/_pkg_.a",
		"$WORK/b001/compile -o $WORK/b001/_pkg_.a -p main -lang=go1.27 /src/p/main.go",
		"gcc -I /gobuild/modcache/x@v1/include -c a.c",
		"gcc -I ./include -c ../a.c",
		"cat //src/p/x",
		"cat '/src/p/a b'",
		"cat /src/p/.",
		"cat /src/p/x/..",
		"echo /srcx/y",
	} {
		b := &block{}
		addInputs(b, r, r.Cwd, l)
		if (len(b.srcFiles) > 0 || len(b.modFiles) > 0) && !mayNameInput(l, r) {
			t.Errorf("mayNameInput(%q) = false, but it names %q %q", l, b.srcFiles, b.modFiles)
		}
	}
	if mayNameInput("packagefile fmt=$WORK/b012/_pkg_.a", r) {
		t.Errorf("an import config line may name an input")
	}
}

// A cgo package's steps run as the plan has them: the C compiler's flag
// probes are dropped, its directory changes kept, and the package's
// directory, which C compiles read by bare names, mounted whole.
func TestParsePlanCgo(t *testing.T) {
	plan := mainLink(
		"cd /src/cgoapp",
		"TERM='dumb' CGO_LDFLAGS='' /usr/local/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b001/ -importpath example.com/m -- -I $WORK/b001/ -O2 -g ./main.go",
		"cd $WORK",
		"gcc -fno-caret-diagnostics -O2 -g -c -x c - -o /dev/null || true",
		"cd /src/cgoapp",
		"TERM='dumb' gcc -I . -fPIC -m64 -pthread -I $WORK/b001/ -O2 -g -o $WORK/b001/_x001.o -c add.c",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -trimpath \"$WORK/b001=>\" -p main -pack $WORK/b001/_cgo_gotypes.go $WORK/b001/main.cgo1.go",
		"go tool pack r $WORK/b001/_pkg_.a $WORK/b001/_x001.o # internal",
	)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	b := blocks["b001"]
	if !b.cgo {
		t.Error("cgo step not marked")
	}
	if !slices.Contains(b.srcFiles, "cgoapp/**") || !slices.Contains(b.srcFiles, "cgoapp/main.go") {
		t.Errorf("srcFiles: %q", b.srcFiles)
	}
	if b.out != "exe/a.out" {
		t.Errorf("out: %q", b.out)
	}
	script := b.script(blocks, soloCompileC)
	if strings.Contains(script, "/dev/null || true") {
		t.Error("a flag probe was kept")
	}
	if !strings.Contains(script, "cd /src/cgoapp\nTERM='dumb' gcc") {
		t.Errorf("the change to the package's directory before the C compile was dropped:\n%s", script)
	}
	if strings.Contains(script, "$WORK") {
		t.Errorf("$WORK left in the script:\n%s", script)
	}
}

// A downloaded module's package reads its module whole, by name, whatever
// the plan names of it: cgo and assembly can #include any file of the module.
func TestParsePlanModuleIncludes(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b002/",
		"",
		"#",
		"# example.com/dep/asm",
		"#",
		"",
		"cd /go/pkg/mod/example.com/dep@v1.0.0/asm",
		"/usr/local/go/pkg/tool/linux_amd64/asm -p example.com/dep/asm -trimpath \"$WORK/b002=>\" -I $WORK/b002/ -I /usr/local/go/pkg/include -o $WORK/b002/value_amd64.o ./value_amd64.s",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -trimpath \"$WORK/b002=>\" -p example.com/dep/asm -pack ./value.go",
		"mkdir -p $WORK/b003/",
		"",
		"#",
		"# example.com/dep/cgo",
		"#",
		"",
		"cd /go/pkg/mod/example.com/dep@v1.0.0/cgo",
		"TERM='dumb' CGO_LDFLAGS='' /usr/local/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b003/ -importpath example.com/dep/cgo -- -I $WORK/b003/ -O2 -g ./value.go",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b003/_pkg_.a -trimpath \"$WORK/b003=>\" -p example.com/dep/cgo -pack $WORK/b003/_cgo_gotypes.go $WORK/b003/value.cgo1.go",
		"mkdir -p $WORK/b004/",
		"",
		"#",
		"# example.com/other/pure",
		"#",
		"",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b004/_pkg_.a -trimpath \"$WORK/b004=>\" -p example.com/other/pure -pack /go/pkg/mod/example.com/other@v1.0.0/pure/pure.go",
	}, "\n") + "\n" + mainLink(
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -importcfg $WORK/b001/importcfg -pack ./main.go",
	)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"b002": "example.com/dep@v1.0.0", "b003": "example.com/dep@v1.0.0", "b004": "example.com/other@v1.0.0"} {
		b := blocks[id]
		if len(b.modFiles) == 0 {
			t.Errorf("%s (%s) reads no module files", id, b.importPath)
		}
		for _, f := range b.modFiles {
			if moduleRoot(f) != want {
				t.Errorf("%s (%s): %q is not in %s", id, b.importPath, f, want)
			}
		}
	}
}

// An embedded file is named in embedcfg JSON, spaces and all.
func TestParsePlanEmbedcfg(t *testing.T) {
	plan := mainLink(
		"cat >$WORK/b001/embedcfg << 'EOF' # internal",
		`{"Patterns":{"assets/*":["assets/hello world.txt"]},"Files":{"assets/hello world.txt":"/src/assets/hello world.txt"}}EOF`,
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -embedcfg $WORK/b001/embedcfg -pack ./main.go",
	)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(blocks["b001"].srcFiles, "assets/hello world.txt") {
		t.Errorf("srcFiles: %q", blocks["b001"].srcFiles)
	}
}

// A PGO profile's preprocessing has no package header, and every compile
// reads its output: it isn't a dependency, so the standard library and
// dependencies that read it stay outside the source.
func TestParsePlanProfile(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b002/",
		"/usr/local/go/pkg/tool/linux_amd64/preprofile -o $WORK/b002/pgo.preprofile -i /src/default.pgo",
		"mkdir -p $WORK/b003/",
		"",
		"#",
		"# fmt",
		"#",
		"",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b003/_pkg_.a -p fmt -std -pgoprofile=$WORK/b002/pgo.preprofile -pack /usr/local/go/src/fmt/print.go",
	}, "\n") + "\n" + mainLink(
		"cat >$WORK/b001/importcfg << 'EOF' # internal",
		"packagefile fmt=$WORK/b003/_pkg_.a",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pgoprofile=$WORK/b002/pgo.preprofile -importcfg $WORK/b001/importcfg -pack ./main.go",
	)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	p := blocks["b002"]
	if !p.isProfile || !slices.Contains(p.srcFiles, "default.pgo") || p.output() != "pgo.preprofile" {
		t.Errorf("profile step: %+v", p)
	}
	for _, id := range []string{"b001", "b003"} {
		b := blocks[id]
		if b.profile != "b002" || slices.Contains(b.deps, "b002") {
			t.Errorf("%s: profile %q, deps %q", id, b.profile, b.deps)
		}
	}
	if !outsideSet(blocks)["b003"] {
		t.Error("fmt left the outside set")
	}
}

// -trimpath's rewrites name the source root, but the source root isn't an
// input of the compile: mounting it would make every package read the whole
// tree.
func TestParsePlanTrimpathIsNotAnInput(t *testing.T) {
	plan := mainLink(
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -trimpath \"$WORK/b001=>;/src=>example.com/m\" -p main -pack ./main.go",
	)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if got := blocks["b001"].srcFiles; !reflect.DeepEqual(got, []string{"main.go"}) {
		t.Errorf("srcFiles: %q", got)
	}
}

// A directory change names where the next commands run: a standard library
// package's step that changes to the source doesn't read it.
func TestParsePlanCdIsNotAnInput(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b002/",
		"",
		"#",
		"# fmt",
		"#",
		"",
		"cd /src/sub",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -p fmt -std -pack /usr/local/go/src/fmt/print.go",
	}, "\n") + "\n" + mainLink("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pack ./main.go")
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if got := blocks["b002"].srcFiles; len(got) != 0 {
		t.Errorf("fmt's srcFiles: %q", got)
	}
	if !outsideSet(blocks)["b002"] {
		t.Error("fmt left the outside set")
	}
}

// A cgo step keeps the plan's changes to its package's directory, but not the
// one carried in from the step before or one back to the build's directory,
// which would tie it to the project.
func TestCgoScriptDropsCarriedDirectory(t *testing.T) {
	plan := mainLink(
		"cd /usr/local/go/src/runtime/cgo",
		"TERM='dumb' /usr/local/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b001/ -importpath runtime/cgo -- -I $WORK/b001/ ./cgo.go",
		"TERM='dumb' gcc -I . -o $WORK/b001/_x001.o -c gcc_linux.c",
		"cd /proj/sub",
		"TERM='dumb' gcc -I /usr/local/go/src/runtime/cgo -o $WORK/b001/_cgo_.o $WORK/b001/_cgo_main.o $WORK/b001/_x001.o",
	)
	blocks, err := parsePlan(plan, roots{Src: "/proj", Mod: "/go/pkg/mod", Cwd: "/proj/sub"})
	if err != nil {
		t.Fatal(err)
	}
	script := blocks["b001"].script(blocks, soloCompileC)
	if strings.Contains(script, "/proj/sub") {
		t.Errorf("the project's directory is in the script:\n%s", script)
	}
	if !strings.Contains(script, "cd /usr/local/go/src/runtime/cgo\n") {
		t.Errorf("the plan's own directory change was dropped:\n%s", script)
	}
}

// A quoted directory is decoded for inputs and quoted again in scripts.
func TestParsePlanQuotedDirectory(t *testing.T) {
	plan := mainLink(
		"cd '/src/my dir'",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pack ./main.go",
	)
	blocks, err := parsePlan(plan, roots{Src: "/src", Mod: "/go/pkg/mod", Cwd: "/src/my dir"})
	if err != nil {
		t.Fatal(err)
	}
	b := blocks["b001"]
	if !slices.Contains(b.srcFiles, "my dir/main.go") {
		t.Errorf("srcFiles: %q", b.srcFiles)
	}
	if script := b.script(blocks, soloCompileC); !strings.Contains(script, "cd '/src/my dir'") {
		t.Errorf("the directory isn't quoted:\n%s", script)
	}
}

// As with any repeated go flag, the last -modfile or -mod counts, and the
// call's flags count over GOFLAGS.
func TestLastFlag(t *testing.T) {
	for _, c := range []struct {
		flags, goflags []string
		want           string
		set            bool
	}{
		{[]string{"-modfile=a.mod", "-modfile=b.mod"}, nil, "b.mod", true},
		{[]string{"-modfile", "a.mod"}, []string{"-modfile=g.mod"}, "a.mod", true},
		{nil, []string{"-modfile=g.mod", "-modfile=h.mod"}, "h.mod", true},
		// An empty one in the call means the module's own go.mod.
		{[]string{"-modfile="}, []string{"-modfile=g.mod"}, "", true},
		{[]string{"-trimpath"}, nil, "", false},
	} {
		if got, set := lastFlag("modfile", c.flags, c.goflags); got != c.want || set != c.set {
			t.Errorf("lastFlag(modfile, %q, %q) = %q, %v; want %q, %v", c.flags, c.goflags, got, set, c.want, c.set)
		}
	}
	// -mod is not -modfile.
	for _, c := range []struct {
		flags, goflags []string
		want           string
		set            bool
	}{
		{[]string{"-modfile=a.mod"}, []string{"-mod=vendor"}, "vendor", true},
		{[]string{"-mod", "mod"}, []string{"-mod=vendor"}, "mod", true},
		{[]string{"-mod", "vendor", "-trimpath"}, nil, "vendor", true},
		{[]string{"-modfile", "mod"}, nil, "", false},
		{nil, []string{"-modfile=g.mod"}, "", false},
	} {
		if got, set := lastFlag("mod", c.flags, c.goflags); got != c.want || set != c.set {
			t.Errorf("lastFlag(mod, %q, %q) = %q, %v; want %q, %v", c.flags, c.goflags, got, set, c.want, c.set)
		}
	}
}

// GOFLAGS splits as the go command splits it, not as a shell would.
// A flag whose packages are those on go test's command line plans a test
// binary alone; one with a package pattern, or another flag, doesn't.
func TestCommandLineFlags(t *testing.T) {
	quoted, err := splitGOFLAGS(`"-gcflags=-N -l" -trimpath`)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		flags []string
		want  bool
	}{
		{[]string{"-coverpkg=./..."}, true},
		{[]string{"-coverpkg", "./..."}, true},
		{[]string{"-gcflags=-N -l"}, true},
		{[]string{"--gcflags=-N -l"}, true},
		{[]string{"-gcflags= -N -d=checkptr=0"}, true},
		{[]string{"-gcflags", "-N -l"}, true},
		{[]string{"-asmflags=-trimpath=x"}, true},
		{[]string{"-gcflags=all=-N", "-gcflags="}, true},
		{[]string{"-gcflags= "}, true},
		{quoted, true},
		{[]string{"-gcflags=all=-N -l"}, false},
		{[]string{"-gcflags=example.com/m/...=-N"}, false},
		{[]string{"-race", "-ldflags=-X a=b", "-cover"}, false},
		{nil, false},
	} {
		if got := commandLineFlags(c.flags); got != c.want {
			t.Errorf("commandLineFlags(%q) = %v, want %v", c.flags, got, c.want)
		}
	}
}

func TestSplitGOFLAGS(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"-tags=foo\n-modfile=alt.mod", []string{"-tags=foo", "-modfile=alt.mod"}},
		{" '-ldflags=-X a=b'\t-trimpath ", []string{"-ldflags=-X a=b", "-trimpath"}},
		{`-tags=a\b -x"y"`, []string{`-tags=a\b`, `-x"y"`}},
		{`"-gcflags=all=-N -l"`, []string{"-gcflags=all=-N -l"}},
		{"", nil},
	} {
		got, err := splitGOFLAGS(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("splitGOFLAGS(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	if _, err := splitGOFLAGS("'-tags=a"); err == nil {
		t.Error("an unterminated quote was accepted")
	}
}

// go build installs the header of a c-shared or c-archive library's
// exported functions next to it.
func TestExportsHeader(t *testing.T) {
	cshared := strings.Replace(mainLink(
		"TERM='dumb' /usr/local/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b001/ -importpath example.com/m -exportheader=$WORK/b001/_cgo_install.h -- ./main.go",
	), "-buildmode=exe", "-buildmode=c-shared", 1)
	blocks, err := parsePlan(cshared, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if !blocks["b001"].exportsHeader() {
		t.Error("a c-shared build's header was not found")
	}
	exe, err := parsePlan(mainLink("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pack ./main.go"), testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if exe["b001"].exportsHeader() {
		t.Error("an executable has a header")
	}
}

// A plugin or c-shared library links in its exe directory with a relative
// -o, whether or not the main package uses cgo.
func TestScriptKeepsLinkDirectory(t *testing.T) {
	plan := strings.NewReplacer(
		"cd .\n", "cd $WORK/b001/exe/\n",
		"-o $WORK/b001/exe/a.out ", "-o a.out.so ",
		"-buildmode=exe", "-buildmode=c-shared",
		"mv $WORK/b001/exe/a.out ", "mv $WORK/b001/exe/a.out.so ",
	).Replace(mainLink("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pack ./main.go"))
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	b := blocks["b001"]
	if b.cgo {
		t.Fatal("no cgo step here")
	}
	script := b.script(blocks, soloCompileC)
	if !strings.Contains(script, "cd /work/"+b.name+"/exe/\n") || !strings.Contains(script, "link -o a.out.so ") {
		t.Errorf("the link's directory change was dropped:\n%s", script)
	}
}

// A dependency compiles its export data and its object code to two
// archives, and packs its assembly into the object code's; its importer's
// compile reads the export data, and the link reads the object code from
// /work/linklib. The main package that links writes one archive.
func TestScriptSplitsExportData(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b002/",
		"",
		"#",
		"# example.com/m/lib",
		"#",
		"",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -p example.com/m/lib -pack -asmhdr $WORK/b002/go_asm.h ./lib/lib.go",
		"/usr/local/go/pkg/tool/linux_amd64/asm -p example.com/m/lib -o $WORK/b002/x.o ./lib/x.s",
		"go tool pack r $WORK/b002/_pkg_.a $WORK/b002/x.o # internal",
	}, "\n") + "\n" + strings.Replace(mainLink(
		"cat >$WORK/b001/importcfg << 'EOF' # internal",
		"packagefile example.com/m/lib=$WORK/b002/_pkg_.a",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -importcfg $WORK/b001/importcfg -pack ./main.go",
	), "packagefile example.com/m=$WORK/b001/_pkg_.a", "packagefile example.com/m=$WORK/b001/_pkg_.a\npackagefile example.com/m/lib=$WORK/b002/_pkg_.a\npackagefile example.com/m/dep=$WORK/b003/_pkg_.a", 1) +
		"\n" + strings.Join([]string{
		"mkdir -p $WORK/b003/",
		"",
		"#",
		"# example.com/m/dep",
		"#",
		"",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b003/_pkg_.a -p example.com/m/dep -pack ./dep/dep.go",
	}, "\n")
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	lib, main := blocks["b002"], blocks["b001"]
	if !lib.splits() || main.splits() {
		t.Fatalf("splits: lib %v, main %v", lib.splits(), main.splits())
	}
	export, object := "/work/"+lib.name+"/"+lib.name+".a", "/work/"+lib.name+"/"+lib.name+".link.a"
	script := lib.script(blocks, soloCompileC)
	for _, want := range []string{"-linkobj " + object + " -o " + export + " ", gopack(true), "\ngopack " + object + " "} {
		if !strings.Contains(script, want) {
			t.Errorf("lib's script lacks %q:\n%s", want, script)
		}
	}
	script = main.script(blocks, soloCompileC)
	if strings.Contains(script, "gopack") {
		t.Errorf("the script of a package that doesn't pack has the pack function:\n%s", script)
	}
	for _, want := range []string{"packagefile example.com/m/lib=/work/lib/" + lib.name + ".a'", "packagefile example.com/m/lib=/work/linklib/" + lib.name + ".link.a'"} {
		if !strings.Contains(script, want) {
			t.Errorf("main's script lacks %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "-linkobj") {
		t.Errorf("the main package that links splits:\n%s", script)
	}
	// The link reads the main package's own archive, which its exec wrote.
	if own := "/work/" + main.name + "/" + main.name + ".a"; !strings.Contains(script, "-buildmode=exe "+own+"\n") || !strings.Contains(script, "-o "+own+" ") {
		t.Errorf("main's script doesn't compile to and link %s:\n%s", own, script)
	}
	// The link reads every dependency, its own compile only its imports.
	if !slices.Equal(main.deps, []string{"b002", "b003"}) || !slices.Equal(main.compileDeps(), []string{"b002"}) {
		t.Errorf("main's deps %v, compile deps %v", main.deps, main.compileDeps())
	}
}

// Go leaves -c out when it would be 1, as on a one-CPU engine: the script is
// the same either way.
func TestScriptCompileConcurrency(t *testing.T) {
	script := func(compile string) string {
		blocks, err := parsePlan(mainLink(compile), testRoots)
		if err != nil {
			t.Fatal(err)
		}
		return blocks["b001"].script(blocks, soloCompileC)
	}
	with := script("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -c=4 -nolocalimports -pack ./main.go")
	without := script("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -nolocalimports -pack ./main.go")
	if with != without || strings.Count(with, " -c=") != 1 || !strings.Contains(with, "compile -c="+soloCompileC+" -o ") {
		t.Errorf("with -c:\n%s\nwithout:\n%s", with, without)
	}
	wrapped := script("/opt/wrap /usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pack ./main.go")
	if !strings.Contains(wrapped, "/opt/wrap /usr/local/go/pkg/tool/$gohost/compile -c="+soloCompileC+" -o ") {
		t.Errorf("a -toolexec compile:\n%s", wrapped)
	}
}

// A compile whose toolchain has -d=gcstart (Go 1.26 and later, by the line's
// own -goversion) gets it once, right after the compiler and its -c; others
// get nothing.
func TestScriptStartHeap(t *testing.T) {
	script := func(compile string) string {
		blocks, err := parsePlan(mainLink(compile), testRoots)
		if err != nil {
			t.Fatal(err)
		}
		return blocks["b001"].script(blocks, soloCompileC)
	}
	flag := " -d=gcstart=" + startHeapMiB
	for _, v := range []string{"go1.26.10", "go1.26rc1", "go1.27", `"go1.26.10-custom X:boringcrypto"`} {
		s := script("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -lang=go1.26 -goversion " + v + " -pack ./main.go")
		if strings.Count(s, "-d=gcstart") != 1 || !strings.Contains(s, "compile -c="+soloCompileC+flag+" -o ") {
			t.Errorf("%s:\n%s", v, s)
		}
	}
	wrapped := script(`/opt/wrap /usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -goversion "go1.26.10 X:nocoverageredesign" -pack ./main.go`)
	if !strings.Contains(wrapped, "/opt/wrap /usr/local/go/pkg/tool/$gohost/compile -c="+soloCompileC+flag+" -o ") {
		t.Errorf("a -toolexec compile:\n%s", wrapped)
	}
	for _, v := range []string{" -goversion go1.25.3", " -goversion go1.9", ` -goversion "go1.25.3 X:boringcrypto"`, ` -goversion "devel go1.27-0123456789 Mon Oct 26 2026"`, ""} {
		s := script("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main" + v + " -pack ./main.go")
		if strings.Contains(s, "gcstart") {
			t.Errorf("%q got the flag:\n%s", v, s)
		}
	}
}

// A script's gopack keeps a long name's .syso suffix when the toolchain that
// compiles the package does, by its compile's own -goversion.
func TestScriptPackSysoSuffix(t *testing.T) {
	script := func(goversion string) string {
		blocks, err := parsePlan(mainLink(
			"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main"+goversion+" -pack ./main.go",
			"go tool pack r $WORK/b001/_pkg_.a ./a.syso # internal",
		), testRoots)
		if err != nil {
			t.Fatal(err)
		}
		return blocks["b001"].script(blocks, soloCompileC)
	}
	for v, keeps := range map[string]bool{
		" -goversion go1.25.14":                 false,
		" -goversion go1.26rc1":                 false,
		" -goversion go1.26.10":                 false,
		" -goversion go1.26.11":                 true,
		" -goversion go1.27":                    false,
		" -goversion go1.27.3":                  false,
		" -goversion go1.27.4":                  true,
		" -goversion go1.28rc1":                 true,
		` -goversion "go1.27.3 X:boringcrypto"`: false,
		"":                                      true,
	} {
		if s := script(v); !strings.Contains(s, "gopack() (") || strings.Contains(s, "*.syso)") != keeps {
			t.Errorf("%q: want the suffix kept %t:\n%s", v, keeps, s)
		}
	}
}

// A -d=gcstart in the call's own -gcflags comes later on the line, so it wins.
func TestScriptStartHeapUserFlag(t *testing.T) {
	blocks, err := parsePlan(mainLink("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -goversion go1.26.10 -d=gcstart=64 -pack ./main.go"), testRoots)
	if err != nil {
		t.Fatal(err)
	}
	s := blocks["b001"].script(blocks, soloCompileC)
	ours, theirs := strings.Index(s, " -d=gcstart="+startHeapMiB+" "), strings.Index(s, " -d=gcstart=64 ")
	if ours < 0 || theirs < 0 || ours > theirs {
		t.Errorf("the call's -d=gcstart should come after gobuild's:\n%s", s)
	}
}

// Only the Go compile gets -d=gcstart: not the assembler, cgo, the C
// compiler or the link, even with a Go 1.26 -goversion in the plan.
func TestScriptStartHeapOnlyCompile(t *testing.T) {
	plan := mainLink(
		"cd /src/cgoapp",
		"TERM='dumb' CGO_LDFLAGS='' /usr/local/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b001/ -importpath example.com/m -- -I $WORK/b001/ -O2 -g ./main.go",
		"TERM='dumb' gcc -I . -fPIC -m64 -pthread -I $WORK/b001/ -O2 -g -o $WORK/b001/_x001.o -c add.c",
		"/usr/local/go/pkg/tool/linux_amd64/asm -p main -trimpath \"$WORK/b001=>\" -I $WORK/b001/ -I /usr/local/go/pkg/include -D GOOS_linux -D GOARCH_amd64 -gensymabis -o $WORK/b001/symabis ./a.s",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -trimpath \"$WORK/b001=>\" -p main -goversion go1.26.10 -symabis $WORK/b001/symabis -pack $WORK/b001/_cgo_gotypes.go $WORK/b001/main.cgo1.go",
		"go tool pack r $WORK/b001/_pkg_.a $WORK/b001/_x001.o # internal",
	)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	s := blocks["b001"].script(blocks, soloCompileC)
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "gcstart") != strings.Contains(l, "/compile ") {
			t.Errorf("line %q:\n%s", l, s)
		}
	}
	if strings.Count(s, "-d=gcstart") != 1 {
		t.Errorf("want one -d=gcstart:\n%s", s)
	}
}

// The link's build ID is made in its exec from what it reads; a -buildid
// in the call's -ldflags still comes last.
func TestScriptLinkBuildID(t *testing.T) {
	plan := strings.Replace(mainLink("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -buildid PlanC/PlanC -pack ./main.go"),
		"-buildmode=exe ", "-buildmode=exe -buildid=PlanX/PlanY/PlanY/PlanX -X main.v=1 ", 1)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	b := blocks["b001"]
	script := b.script(blocks, soloCompileC)
	if !strings.Contains(script, "id=$("+hdrBin+" linkid /work/"+b.name+"/importcfg.link ") ||
		!strings.Contains(script, " -buildid=$id -X main.v=1 ") || strings.Contains(script, "Plan") {
		t.Errorf("link build ID:\n%s", script)
	}
	user, err := parsePlan(strings.Replace(plan, "-X main.v=1", "-buildid=", 1), testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if s := user["b001"].script(user, soloCompileC); !strings.Contains(s, " -buildid=$id -buildid= ") {
		t.Errorf("the call's own -buildid was dropped:\n%s", s)
	}
}

// A script names no machine: the plan names the toolchain's tools by the
// machine that made it, and the script runs them from the same toolchain's
// tool directory for the machine the exec runs on, so the plans of two
// machines for one target are the same scripts, the link's build ID salt
// included, and the same package builds.
func TestScriptNamesNoMachine(t *testing.T) {
	scripts := func(host string) map[string]string {
		plan := strings.Replace(mainLink("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -buildid PlanC/PlanC -pack ./main.go"),
			"-buildmode=exe ", "-buildmode=exe -buildid=PlanX/PlanY/PlanY/PlanX ", 1)
		blocks, err := parsePlan(strings.ReplaceAll(plan, "linux_amd64", host), testRoots)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for id, b := range blocks {
			out[id] = b.script(blocks, soloCompileC)
		}
		return out
	}
	amd64, arm64 := scripts("linux_amd64"), scripts("linux_arm64")
	for id, s := range amd64 {
		if s != arm64[id] {
			t.Errorf("%s differs by machine:\n%s\n---\n%s", id, s, arm64[id])
		}
		if strings.Contains(s, "linux_") {
			t.Errorf("%s names a machine:\n%s", id, s)
		}
		if strings.Contains(s, "/pkg/tool/$gohost/") && !strings.Contains(s, "gohost=$(GOTOOLCHAIN=local go env GOHOSTOS GOHOSTARCH") {
			t.Errorf("%s runs a tool without reading its machine:\n%s", id, s)
		}
	}
}

// A dependency can have a pkg/tool directory of its own. Only the Go
// toolchain's executable path changes to the host running the script.
func TestScriptKeepsModuleToolSourcePath(t *testing.T) {
	for _, version := range []string{"v0.10.1", "v0.17.1"} {
		t.Run(version, func(t *testing.T) {
			moduleFile := "/go/pkg/mod/cuelang.org/go@" + version + "/pkg/tool/cli/cli.go"
			plan := mainLink("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pack " + moduleFile)
			blocks, err := parsePlan(plan, testRoots)
			if err != nil {
				t.Fatal(err)
			}
			script := blocks["b001"].script(blocks, soloCompileC)
			if !strings.Contains(script, "/usr/local/go/pkg/tool/$gohost/compile ") {
				t.Errorf("the toolchain compiler was not adjusted for the script host:\n%s", script)
			}
			if !strings.Contains(script, moduleFile) {
				t.Errorf("the dependency's source path was changed:\n%s", script)
			}
		})
	}
}

func TestScriptToolDirectoryIsExecutableOnly(t *testing.T) {
	const moduleFile = "/go/pkg/mod/example.com/dep@v1.0.0/pkg/tool/cli/compile"
	const hostNamedModuleFile = "/go/pkg/mod/example.com/dep@v1.0.0/pkg/tool/linux_amd64/compile"
	b := &block{id: "b001", name: "tools", importPath: "example.com/m", lines: []string{
		"cat " + moduleFile,
		"/bin/cat " + moduleFile,
		"/bin/cat " + hostNamedModuleFile,
		"/bin/cat " + hostNamedModuleFile + " -p foo",
		`"/usr/local/go/pkg/tool/linux_amd64/compile" /tmp/lib.a`,
		"TOOL=/usr/local/go/pkg/tool/linux_amd64/asm /usr/local/go/pkg/tool/linux_amd64/asm -p example.com/m ./x.s",
		"TOOL=/usr/local/go/pkg/tool/linux_amd64/compile /usr/local/go/pkg/tool/linux_amd64/compile -o /tmp/a -p example.com/m ./x.go",
		"/opt/wrap -v /usr/local/go/pkg/tool/linux_amd64/asm -p example.com/m ./x.s",
	}}
	script := b.script(map[string]*block{"b001": b}, soloCompileC)
	for _, want := range []string{
		"cat " + moduleFile,
		"/bin/cat " + moduleFile,
		"/bin/cat " + hostNamedModuleFile,
		"/bin/cat " + hostNamedModuleFile + " -p foo",
		`"/usr/local/go/pkg/tool/$gohost/compile" /tmp/lib.a`,
		"TOOL=/usr/local/go/pkg/tool/linux_amd64/asm /usr/local/go/pkg/tool/$gohost/asm -p example.com/m ./x.s",
		"TOOL=/usr/local/go/pkg/tool/linux_amd64/compile /usr/local/go/pkg/tool/$gohost/compile -c=" + soloCompileC + " ",
		"/opt/wrap -v /usr/local/go/pkg/tool/$gohost/asm -p example.com/m ./x.s",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script does not preserve executable position or input path %q:\n%s", want, script)
		}
	}
}

// The C compiler flags the go command adds after probing the compiler come
// back, in the go command's places.
func TestAddCFlags(t *testing.T) {
	probes := []string{
		"probe\tgcc\t-fno-caret-diagnostics\tno",
		"probe\tgcc\t-Qunused-arguments\tno",
		"probe\tgcc\t-Wl,--no-gc-sections\tyes",
		"probe\tgcc\t-fdebug-prefix-map=a=b\tyes",
		"probe\tgcc\t-ffile-prefix-map=a=b\tyes",
		"probe\tgcc\t-gno-record-gcc-switches\tyes",
		"probe\tgcc\t-frandom-seed=1\tyes",
	}
	cc := parseCC(strings.Join(slices.Concat(probes, []string{"modroot\t/src/cgoapp\t/src", "goos\tlinux"}), "\n"))
	windows := parseCC(strings.Join(slices.Concat(probes, []string{"goos\twindows"}), "\n"))
	block := func(cc ccInfo, dir, importPath, compileFlags string) *block {
		blocks, err := parsePlan(strings.Replace(mainLink(
			"cd "+dir,
			"TERM='dumb' /usr/local/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b001/ -importpath "+importPath+" -- -I $WORK/b001/ -O2 -g ./x.go",
			"TERM='dumb' gcc -I . -fPIC -m64 -pthread -fmessage-length=0 -I $WORK/b001/ -O2 -g -o $WORK/b001/_x001.o -c x.c",
			"TERM='dumb' gcc -I . -fPIC -m64 -pthread -fmessage-length=0 -o $WORK/b001/_cgo_.o $WORK/b001/_x001.o -O2 -g",
			"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a "+compileFlags+" -p "+importPath+" -buildid Seed/Seed -pack $WORK/b001/x.cgo1.go",
		), "# example.com/m\n", "# "+importPath+"\n", 1), testRoots)
		if err != nil {
			t.Fatal(err)
		}
		b := blocks["b001"]
		b.addCFlags(cc)
		return b
	}
	const compiler = "TERM='dumb' gcc -I . -fPIC -m64 -pthread -Wl,--no-gc-sections -fmessage-length=0 -ffile-prefix-map=$WORK/b001=/tmp/go-build -gno-record-gcc-switches"
	for _, c := range []struct {
		name                            string
		cc                              ccInfo
		dir, importPath, flags, mapping string
	}{
		{"std", cc, "/usr/local/go/src/runtime/cgo", "runtime/cgo", `-trimpath "$WORK/b001=>" -std`, " -ffile-prefix-map=/usr/local/go=/_/GOROOT"},
		{"windows std", windows, "/usr/local/go/src/runtime/cgo", "runtime/cgo", `-trimpath "$WORK/b001=>" -std`, ` '-ffile-prefix-map=/usr/local/go=\\_\_/GOROOT'`},
		// -modfile=alt.mod naming another module path: the import path has it.
		{"alternate module file", cc, "/src/cgoapp", "example.com/alt/cgoapp", `-trimpath "/src/cgoapp=>example.com/alt/cgoapp;$WORK/b001=>"`, " -ffile-prefix-map=/src=/_/example.com/alt"},
		{"no -trimpath", cc, "/src/cgoapp", "example.com/m/cgoapp", `-trimpath "$WORK/b001=>"`, ""},
		{"main module", cc, "/src/cgoapp", "example.com/m/cgoapp", `-trimpath "/src/cgoapp=>example.com/m/cgoapp;$WORK/b001=>"`, " -ffile-prefix-map=/src=/_/example.com/m"},
		{"module cache", cc, "/go/pkg/mod/example.com/x@v1.2.0/sub", "example.com/x/sub", `-trimpath "/go/pkg/mod/example.com/x@v1.2.0/sub=>example.com/x@v1.2.0/sub;$WORK/b001=>"`, " -ffile-prefix-map=/go/pkg/mod/example.com/x@v1.2.0=/_/example.com/x@v1.2.0"},
		{"vendored", cc, "/src/vendor/example.com/x/sub", "example.com/x/sub", `-trimpath "/src/vendor/example.com/x/sub=>example.com/x@v1.2.0/sub;$WORK/b001=>"`, " -ffile-prefix-map=/src/vendor=/_/vendor"},
	} {
		b := block(c.cc, c.dir, c.importPath, c.flags)
		want := compiler + " -I $WORK/b001/ -O2 -g" + c.mapping + " -frandom-seed=Seed -o $WORK/b001/_x001.o -c x.c"
		if !slices.Contains(b.lines, want) {
			t.Errorf("%s: no C compile\n%s\nin\n%s", c.name, want, strings.Join(b.lines, "\n"))
		}
		if link := compiler + " -o $WORK/b001/_cgo_.o $WORK/b001/_x001.o -O2 -g"; !slices.Contains(b.lines, link) {
			t.Errorf("%s: no C link\n%s\nin\n%s", c.name, link, strings.Join(b.lines, "\n"))
		}
	}
}

// A position in a header is moved to the source's line and column: the
// lines up to the end of the imports are the source's own, and each go:embed
// line after them is the next one in the source, trimmed.
func TestSourcePosition(t *testing.T) {
	src := []byte("package x\n\nimport \"embed\"\n\n// Files.\n//go:embed a.txt\nvar a string\n\n\t//go:embed b\nvar b embed.FS\n")
	for _, c := range []struct{ line, col, wantLine, wantCol int }{
		{3, 8, 3, 8},
		{4, 12, 6, 12},
		{5, 12, 9, 13},
	} {
		line, col, ok := sourcePosition(src, c.line, c.col)
		if !ok || line != c.wantLine || col != c.wantCol {
			t.Errorf("sourcePosition(%d:%d) = %d:%d, %v; want %d:%d", c.line, c.col, line, col, ok, c.wantLine, c.wantCol)
		}
	}
	if _, _, ok := sourcePosition(src, 6, 1); ok {
		t.Errorf("a line past the header's was placed")
	}
}

// A go test -c plan: the test main's work directory is made first, its
// header comes after the packages it imports, its compile reads the
// _testmain.go the go command writes, and its link's output stays in its
// work directory, with no move.
func TestParsePlanTest(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b001/",
		"mkdir -p $WORK/b002/",
		"",
		"#",
		"# example.com/x",
		"#",
		"",
		"cat >$WORK/b002/importcfg << 'EOF' # internal",
		"# import config",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -trimpath \"$WORK/b002=>\" -p example.com/x -importcfg $WORK/b002/importcfg -pack ./x.go ./x_test.go",
		"",
		"#",
		"# example.com/x.test",
		"#",
		"",
		"cat >$WORK/b001/importcfg << 'EOF' # internal",
		"# import config",
		"packagefile example.com/x=$WORK/b002/_pkg_.a",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -trimpath \"$WORK/b001=>\" -p main -importcfg $WORK/b001/importcfg -pack $WORK/b001/_testmain.go",
		"cat >$WORK/b001/importcfg.link << 'EOF' # internal",
		"packagefile example.com/x.test=$WORK/b001/_pkg_.a",
		"packagefile example.com/x=$WORK/b002/_pkg_.a",
		"EOF",
		"cd .",
		"/usr/local/go/pkg/tool/linux_amd64/link -o $WORK/b001/x.test -importcfg $WORK/b001/importcfg.link -buildmode=exe -buildid=a/b/c/d $WORK/b001/_pkg_.a",
	}, "\n")
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	main, x := blocks[mainID], blocks["b002"]
	if main.importPath != "example.com/x.test" || x.importPath != "example.com/x" {
		t.Fatalf("headers: %q, %q", main.importPath, x.importPath)
	}
	if !main.isLink || main.out != "x.test" {
		t.Errorf("test link: isLink %v, out %q", main.isLink, main.out)
	}
	if !reflect.DeepEqual(main.deps, []string{"b002"}) || len(x.deps) != 0 {
		t.Errorf("deps: main %v, x %v", main.deps, x.deps)
	}
	for _, l := range x.lines {
		if strings.Contains(l, "$WORK/b001") {
			t.Errorf("a test main line landed in the package's block: %q", l)
		}
	}
	if !reflect.DeepEqual(x.srcFiles, []string{"x.go", "x_test.go"}) {
		t.Errorf("package inputs: %v", x.srcFiles)
	}
}

// Go 1.25 prints a package's header before its work directory's mkdir, not
// after it as Go 1.26 does, so after the test main's mkdir the first header
// is the next package's.
func TestParsePlanTestHeaderBeforeMkdir(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b001/",
		"",
		"#",
		"# example.com/x",
		"#",
		"",
		"mkdir -p $WORK/b002/",
		"cat >$WORK/b002/importcfg << 'EOF' # internal",
		"# import config",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -trimpath \"$WORK/b002=>\" -p example.com/x -importcfg $WORK/b002/importcfg -pack ./x.go ./x_test.go",
		"",
		"#",
		"# example.com/x.test",
		"#",
		"",
		"cat >$WORK/b001/importcfg << 'EOF' # internal",
		"# import config",
		"packagefile example.com/x=$WORK/b002/_pkg_.a",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -trimpath \"$WORK/b001=>\" -p main -importcfg $WORK/b001/importcfg -pack $WORK/b001/_testmain.go",
		"cat >$WORK/b001/importcfg.link << 'EOF' # internal",
		"packagefile example.com/x.test=$WORK/b001/_pkg_.a",
		"packagefile example.com/x=$WORK/b002/_pkg_.a",
		"EOF",
		"cd .",
		"GOROOT='/usr/local/go' /usr/local/go/pkg/tool/linux_amd64/link -o $WORK/b001/x.test -importcfg $WORK/b001/importcfg.link -buildmode=exe -buildid=a/b/c/d $WORK/b001/_pkg_.a",
	}, "\n")
	for name, parse := range map[string]func(string, roots) (map[string]*block, error){"one": parsePlan, "set": parseTestsPlan} {
		blocks, err := parse(plan, testRoots)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		main, x := blocks[mainID], blocks["b002"]
		if main.importPath != "example.com/x.test" || x.importPath != "example.com/x" {
			t.Fatalf("%s: headers: %q, %q", name, main.importPath, x.importPath)
		}
		if !main.isLink || main.out != "x.test" {
			t.Errorf("%s: test link: isLink %v, out %q", name, main.isLink, main.out)
		}
		if !reflect.DeepEqual(x.srcFiles, []string{"x.go", "x_test.go"}) {
			t.Errorf("%s: package inputs: %v", name, x.srcFiles)
		}
	}
}

// With -cover, a test main's cover run comes after the other packages' steps
// and before its header, and with -coverpkg its block is not b001: its steps
// are its own wherever they come, and the block that links is the main one.
func TestParsePlanTestCover(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b002/",
		"mkdir -p $WORK/b003/",
		"cd $WORK/b003/",
		"/usr/local/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode set -var goCover_x -outfilelist ./coveroutfiles.txt /src/x.go",
		"",
		"#",
		"# example.com/x",
		"#",
		"",
		"cat >$WORK/b003/importcfg << 'EOF' # internal",
		"# import config",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b003/_pkg_.a -trimpath \"$WORK/b003=>\" -p example.com/x -importcfg $WORK/b003/importcfg -pack $WORK/b003/x.cover.go ./x_test.go",
		"echo '{\"OutConfig\":\"$WORK/b002/coveragecfg\"}' > $WORK/b002/pkgcfg.txt # internal",
		"cd $WORK/b002/",
		"/usr/local/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode testmain -var goCover_m -outfilelist ./coveroutfiles.txt ./_testmain.go",
		"",
		"#",
		"# example.com/x.test",
		"#",
		"",
		"cat >$WORK/b002/importcfg << 'EOF' # internal",
		"# import config",
		"packagefile example.com/x=$WORK/b003/_pkg_.a",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -trimpath \"$WORK/b002=>\" -p main -importcfg $WORK/b002/importcfg -pack $WORK/b002/_testmain.cover.go",
		"cat >$WORK/b002/importcfg.link << 'EOF' # internal",
		"packagefile example.com/x.test=$WORK/b002/_pkg_.a",
		"packagefile example.com/x=$WORK/b003/_pkg_.a",
		"EOF",
		"cd .",
		"/usr/local/go/pkg/tool/linux_amd64/link -o $WORK/b002/x.test -importcfg $WORK/b002/importcfg.link -buildmode=exe -buildid=a/b/c/d $WORK/b002/_pkg_.a",
	}, "\n")
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	main, x := blocks["b002"], blocks["b003"]
	if linkID(blocks) != "b002" || !main.isLink || main.out != "x.test" {
		t.Fatalf("link: %s, isLink %v, out %q", linkID(blocks), main.isLink, main.out)
	}
	if main.importPath != "example.com/x.test" || x.importPath != "example.com/x" {
		t.Fatalf("headers: %q, %q", main.importPath, x.importPath)
	}
	if !reflect.DeepEqual(main.deps, []string{"b003"}) || len(x.deps) != 0 {
		t.Errorf("deps: main %v, x %v", main.deps, x.deps)
	}
	for _, l := range x.lines {
		if strings.Contains(l, "$WORK/b002") {
			t.Errorf("a test main line landed in the package's block: %q", l)
		}
	}
	// The cover run gets _testmain.go's whole path, as from the go command,
	// which wrote "./" for the directory it runs in.
	if !slices.ContainsFunc(main.lines, func(l string) bool {
		return strings.Contains(l, "/cover ") && strings.HasSuffix(l, " $WORK/b002/_testmain.go") && strings.Contains(l, " -pkgcfg $WORK/b002/pkgcfg.txt ")
	}) {
		t.Errorf("the test main's cover run kept its ./ paths: %q", main.lines)
	}
}

// With -cover, a package's cover run can leave the plan in its work
// directory when the next package's block starts: that block doesn't depend
// on it, and doesn't start there. The covered package's own steps resume
// after that block, in the directory the plan is in by then.
func TestParsePlanCarriesNoOtherWorkDirectory(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b001/",
		"echo '{\"OutConfig\":\"$WORK/b001/coveragecfg\"}' > $WORK/b001/pkgcfg.txt # internal",
		"cd $WORK/b001/",
		"/usr/local/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode set -var goCover_x -outfilelist ./coveroutfiles.txt /src/x.go",
		"mkdir -p $WORK/b002/",
		"",
		"#",
		"# example.com/x",
		"#",
		"",
		"echo '# import config' > $WORK/b002/importcfg # internal",
		"cd /src",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -trimpath \"$WORK/b002=>\" -p example.com/x -importcfg $WORK/b002/importcfg -pack ./x.go",
		"",
		"#",
		"# example.com/x",
		"#",
		"",
		"cat >$WORK/b001/importcfg << 'EOF' # internal",
		"packagefile example.com/x=$WORK/b002/_pkg_.a",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -trimpath \"$WORK/b001=>\" -p example.com/x -importcfg $WORK/b001/importcfg -pack $WORK/b001/x.cover.go ./x_test.go",
	}, "\n")
	blocks, err := parseArchivePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if deps := blocks["b002"].deps; len(deps) != 0 {
		t.Errorf("b002 depends on %v", deps)
	}
	if deps := blocks["b001"].deps; !slices.Equal(deps, []string{"b002"}) {
		t.Errorf("b001 depends on %v, want [b002]", deps)
	}
	if strings.Contains(blocks["b002"].script(blocks, soloCompileC), "b001") {
		t.Errorf("b002's script names b001:\n%s", blocks["b002"].script(blocks, soloCompileC))
	}
	// b001's compile, which resumes after b002's block, runs in the source,
	// where b002 changed to and its test file is, not in b001's work directory.
	script := blocks["b001"].script(blocks, soloCompileC)
	compile := strings.Index(script, "/compile ")
	if compile < 0 || strings.LastIndex(script[:compile], "cd ") < 0 || !strings.HasPrefix(script[strings.LastIndex(script[:compile], "cd "):], "cd '/src'") {
		t.Errorf("b001's compile doesn't run in /src:\n%s", script)
	}
}

// A heredoc line that names the linker, such as an embedded file's in an
// embedcfg, is not a link: the main package is the one that runs the linker.
func TestParsePlanLinkIsTheLinker(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b002/",
		"",
		"#",
		"# example.com/m/assets",
		"#",
		"",
		"cat >$WORK/b002/embedcfg << 'EOF' # internal",
		"{",
		"\t\"Patterns\": {",
		"\t\t\"pkg/tool/linux_amd64/link data.txt\": [",
		"\t\t\t\"pkg/tool/linux_amd64/link data.txt\"",
		"\t\t]",
		"\t},",
		"\t\"Files\": {",
		"\t\t\"pkg/tool/linux_amd64/link data.txt\": \"/src/assets/pkg/tool/linux_amd64/link data.txt\"",
		"\t}",
		"}EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -trimpath \"$WORK/b002=>\" -p example.com/m/assets -embedcfg $WORK/b002/embedcfg -pack ./assets/assets.go",
		mainLink("/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pack ./main.go"),
	}, "\n")
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if linkID(blocks) != mainID || blocks["b002"].isLink {
		t.Errorf("link: %s, assets isLink %v", linkID(blocks), blocks["b002"].isLink)
	}
}

// A work file go hands the cgo tool from a source directory, printed as
// "./$WORK/...", is the work file: an input of no source file, run at the
// work path.
func TestParsePlanCgoCoverWorkFile(t *testing.T) {
	plan := mainLink(
		"cd /src",
		"TERM='dumb' CGO_LDFLAGS='' /usr/local/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b001/ -importpath example.com/m -- -I $WORK/b001/ -O2 -g ./$WORK/b001/m.cover.go",
	)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	b := blocks[mainID]
	if !slices.ContainsFunc(b.lines, func(l string) bool { return strings.HasSuffix(l, " -g $WORK/b001/m.cover.go") }) {
		t.Errorf("the cgo run kept ./$WORK: %q", b.lines)
	}
	for _, f := range b.srcFiles {
		if strings.Contains(f, "WORK") || strings.Contains(f, "cover.go") {
			t.Errorf("a work file is a source input: %q", b.srcFiles)
		}
	}
}

// A profile outside the source, such as one a -pgo flag names in the base
// image, is preprocessed on its own like any other, not as a package.
func TestProfileOutsideTheSource(t *testing.T) {
	plan := strings.Join([]string{
		"mkdir -p $WORK/b002/",
		"/usr/local/go/pkg/tool/linux_amd64/preprofile -o $WORK/b002/pgo.preprofile -i /profile.pprof",
	}, "\n") + "\n" + mainLink(
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pgoprofile=$WORK/b002/pgo.preprofile -pack ./main.go",
	)
	blocks, err := parsePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if p := blocks["b002"]; !p.isProfile || len(p.srcFiles) != 0 {
		t.Fatalf("profile step: %+v", p)
	}
	if outsideSet(blocks)["b002"] {
		t.Error("the profile step is in the outside set, which builds packages")
	}
}

// The module cache writes an upper-case letter as "!" and the letter in lower
// case; the go command takes the module and version as they are.
func TestUnescapeModule(t *testing.T) {
	for in, want := range map[string]string{
		"github.com/!burnt!sushi/toml@v1.2.0": "github.com/BurntSushi/toml@v1.2.0",
		"golang.org/x/sys@v0.30.0":            "golang.org/x/sys@v0.30.0",
		"example.com/m@v1.0.0-!r!c1":          "example.com/m@v1.0.0-RC1",
	} {
		if got := unescapeModule(in); got != want {
			t.Errorf("unescapeModule(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitPattern(t *testing.T) {
	for in, want := range map[string][2]string{
		"m@v1/**/*.h":  {"m@v1", "**/*.h"},
		"m@v1/inc/**":  {"m@v1/inc", "**"},
		"m@v1/x/y.h":   {"m@v1/x", "y.h"},
		"m@v1/a/*/b.h": {"m@v1/a", "*/b.h"},
	} {
		dir, glob := splitPattern(in)
		if dir != want[0] || glob != want[1] {
			t.Errorf("splitPattern(%q) = %q, %q; want %q, %q", in, dir, glob, want[0], want[1])
		}
	}
}

// The module cache records each download's checksum next to it, under the
// escaped module path and version, which name the module's directory too.
func TestParseSums(t *testing.T) {
	sums := parseSums("./github.com/!burnt!sushi/toml/@v/v1.2.0.ziphash h1:abc=\n./golang.org/x/sys/@v/v0.30.0.ziphash h1:def=\n\n")
	want := map[string]string{"github.com/!burnt!sushi/toml@v1.2.0": "h1:abc=", "golang.org/x/sys@v0.30.0": "h1:def="}
	if len(sums) != len(want) {
		t.Fatalf("sums: %q", sums)
	}
	for k, v := range want {
		if sums[k] != v {
			t.Errorf("sums[%q] = %q, want %q", k, sums[k], v)
		}
	}
}

// A module's tests and testdata are left out of its extraction, by
// patterns under its directory in the zip, but for what the build reads:
// a dependency's test files, compiled by go test -c, a file embedded from
// testdata, or a directory read whole, each put back by a pattern that
// names just it. A module read whole, for its C or assembly, is extracted
// whole.
func TestExcludeUnread(t *testing.T) {
	m := &modules{sums: map[string]string{
		"github.com/!burnt!sushi/toml@v1.2.0": "h1:a=",
		"golang.org/x/sys@v0.30.0":            "h1:b=",
		"example.com/testdata/lib@v1.0.0":     "h1:c=",
		"example.com/incdep@v1.0.0":           "h1:d=",
	}}
	m.excludeUnread(map[string]*block{
		"b001": {modFiles: []string{
			"github.com/!burnt!sushi/toml@v1.2.0/decode.go",
			"github.com/!burnt!sushi/toml@v1.2.0/decode_test.go",
			"github.com/!burnt!sushi/toml@v1.2.0/testdata/[x].toml",
			"github.com/!burnt!sushi/toml@v1.2.0/fixtures_test.go/value.go",
		}},
		"b002": {modFiles: []string{
			"golang.org/x/sys@v0.30.0/unix/syscall.go",
			"golang.org/x/sys@v0.30.0/cpu/**",
			"cache/download/golang.org/x/sys/@v/list",
		}},
		"b003": {modFiles: []string{"example.com/testdata/lib@v1.0.0/lib.go"}},
		"b004": {modFiles: []string{
			"example.com/incdep@v1.0.0/asm/value_amd64.s",
			"example.com/incdep@v1.0.0/**",
		}},
	})
	want := map[string][]string{
		"github.com/!burnt!sushi/toml@v1.2.0": {
			"github.com/BurntSushi/toml@v1.2.0/**/*_test.go",
			"github.com/BurntSushi/toml@v1.2.0/**/testdata",
			"!github.com/BurntSushi/toml@v1.2.0/decode_test.go",
			"!github.com/BurntSushi/toml@v1.2.0/fixtures_test.go/value.go",
			`!github.com/BurntSushi/toml@v1.2.0/testdata/\[x\].toml`,
		},
		"golang.org/x/sys@v0.30.0": {
			"golang.org/x/sys@v0.30.0/**/*_test.go",
			"golang.org/x/sys@v0.30.0/**/testdata",
			"!golang.org/x/sys@v0.30.0/cpu/**",
		},
		"example.com/testdata/lib@v1.0.0": {
			"example.com/testdata/lib@v1.0.0/**/*_test.go",
			"example.com/testdata/lib@v1.0.0/**/testdata",
		},
	}
	if !reflect.DeepEqual(m.exclude, want) {
		t.Errorf("exclude = %q, want %q", m.exclude, want)
	}
}

// A plan of many packages for their archives keeps each main package's
// compile and leaves out its link, from its import config on: no block
// links, and a main package depends on what it imports, not on what its
// link reads.
func TestParseArchivePlan(t *testing.T) {
	link := func(id string) []string {
		return []string{
			"cat >$WORK/" + id + "/importcfg.link << 'EOF' # internal",
			"packagefile example.com/m/cmd/" + id + "=$WORK/" + id + "/_pkg_.a",
			"packagefile example.com/m/lib=$WORK/b002/_pkg_.a",
			"packagefile runtime=$WORK/b009/_pkg_.a",
			"EOF",
			"mkdir -p $WORK/" + id + "/exe/",
			"cd .",
			"/usr/local/go/pkg/tool/linux_amd64/link -o $WORK/" + id + "/exe/a.out -importcfg $WORK/" + id + "/importcfg.link -buildmode=exe $WORK/" + id + "/_pkg_.a",
			"go tool buildid -w $WORK/" + id + "/exe/a.out # internal",
		}
	}
	compile := func(id, pkg string, deps ...string) []string {
		lines := []string{"mkdir -p $WORK/" + id + "/", "", "#", "# " + pkg, "#", "", "cat >$WORK/" + id + "/importcfg << 'EOF' # internal"}
		for _, d := range deps {
			lines = append(lines, "packagefile "+d+"=$WORK/"+map[string]string{"example.com/m/lib": "b002"}[d]+"/_pkg_.a")
		}
		return append(lines, "EOF",
			"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/"+id+"/_pkg_.a -p "+pkg+" -importcfg $WORK/"+id+"/importcfg -pack ./"+id+".go",
			"go tool buildid -w $WORK/"+id+"/_pkg_.a # internal")
	}
	var lines []string
	lines = append(lines, compile("b002", "example.com/m/lib")...)
	lines = append(lines, compile("b001", "example.com/m/cmd/b001", "example.com/m/lib")...)
	lines = append(lines, link("b001")...)
	lines = append(lines, compile("b003", "example.com/m/cmd/b003", "example.com/m/lib")...)
	lines = append(lines, link("b003")...)
	plan := strings.Join(lines, "\n")
	if _, err := parsePlan(plan, testRoots); err == nil {
		t.Fatal("parsePlan took a plan with two links")
	}
	blocks, err := parseArchivePlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("%d blocks, want 3", len(blocks))
	}
	for _, id := range []string{"b001", "b003"} {
		b := blocks[id]
		if b.isLink || b.linkAt != 0 || b.output() != b.name+".a" {
			t.Errorf("%s: isLink %v, linkAt %d, output %s", id, b.isLink, b.linkAt, b.output())
		}
		if !slices.Equal(b.deps, []string{"b002"}) {
			t.Errorf("%s: deps %v, want [b002]", id, b.deps)
		}
		script := b.script(blocks, soloCompileC)
		if strings.Contains(script, "importcfg.link") || strings.Contains(script, "/link ") || strings.Contains(script, "exe/") {
			t.Errorf("%s: the script links:\n%s", id, script)
		}
		if !strings.Contains(script, "/compile ") {
			t.Errorf("%s: the script doesn't compile:\n%s", id, script)
		}
	}
}

// A go test -c plan of several packages' test binaries links each one in
// its test main's block, where -o /dev/null leaves it; parsePlan, which
// builds one binary, takes no such plan.
func TestParseTestsPlan(t *testing.T) {
	testBinary := func(main, pkg, name string) []string {
		return []string{
			"mkdir -p $WORK/" + main + "/",
			"",
			"#",
			"# " + pkg + ".test",
			"#",
			"",
			"cat >$WORK/" + main + "/importcfg << 'EOF' # internal",
			"packagefile " + pkg + "=$WORK/b002/_pkg_.a",
			"EOF",
			"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/" + main + "/_pkg_.a -trimpath \"$WORK/" + main + "=>\" -p main -importcfg $WORK/" + main + "/importcfg -pack $WORK/" + main + "/_testmain.go",
			"cat >$WORK/" + main + "/importcfg.link << 'EOF' # internal",
			"packagefile " + pkg + ".test=$WORK/" + main + "/_pkg_.a",
			"packagefile " + pkg + "=$WORK/b002/_pkg_.a",
			"EOF",
			"cd .",
			"/usr/local/go/pkg/tool/linux_amd64/link -o $WORK/" + main + "/" + name + " -importcfg $WORK/" + main + "/importcfg.link -buildmode=exe -buildid=a/b/c/d $WORK/" + main + "/_pkg_.a",
		}
	}
	lines := []string{
		"mkdir -p $WORK/b002/",
		"",
		"#",
		"# example.com/x",
		"#",
		"",
		"cat >$WORK/b002/importcfg << 'EOF' # internal",
		"# import config",
		"EOF",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -trimpath \"$WORK/b002=>\" -p example.com/x -importcfg $WORK/b002/importcfg -pack ./x.go ./x_test.go",
	}
	lines = append(lines, testBinary("b001", "example.com/x", "x.test")...)
	lines = append(lines, testBinary("b003", "example.com/x", "y.test")...)
	plan := strings.Join(lines, "\n")
	if _, err := parsePlan(plan, testRoots); err == nil {
		t.Fatal("parsePlan took a plan with two links")
	}
	blocks, err := parseTestsPlan(plan, testRoots)
	if err != nil {
		t.Fatal(err)
	}
	for id, out := range map[string]string{"b001": "x.test", "b003": "y.test"} {
		b := blocks[id]
		if b == nil || !b.isLink || b.out != out || !slices.Equal(b.deps, []string{"b002"}) {
			t.Errorf("%s: %+v, want a link to %s after b002", id, b, out)
		}
	}
	if blocks["b002"].isLink {
		t.Error("the package's block links")
	}
	if _, err := parseTestsPlan(strings.Join(lines[:10], "\n"), testRoots); err == nil {
		t.Error("parseTestsPlan took a plan without a test binary")
	}
}

// In a plan of several test binaries the test mains stay, each named by its
// own ID, and a package two tests compile is named once for each.
func TestIdentifyVariantsTestMains(t *testing.T) {
	compile := func(id, pkg string, files []string, deps ...string) []string {
		lines := []string{"mkdir -p $WORK/" + id + "/", "", "#", "# " + pkg, "#", "", "cat >$WORK/" + id + "/importcfg << 'EOF' # internal"}
		for _, d := range deps {
			lines = append(lines, "packagefile x=$WORK/"+d+"/_pkg_.a")
		}
		return append(lines, "EOF",
			"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/"+id+"/_pkg_.a -p "+pkg+" -importcfg $WORK/"+id+"/importcfg -pack "+strings.Join(files, " "))
	}
	var lines []string
	lines = append(lines, compile("b002", "example.com/m/p", []string{"./p/p.go"})...)
	lines = append(lines, compile("b003", "example.com/m/q", []string{"./q/q.go", "./q/q_test.go"}, "b002")...)
	lines = append(lines, compile("b004", "example.com/m/q.test", []string{"$WORK/b004/_testmain.go"}, "b003")...)
	lines = append(lines, compile("b005", "example.com/m/p", []string{"./p/p.go", "./p/p_test.go"})...)
	lines = append(lines, compile("b006", "example.com/m/q", []string{"./q/q.go"}, "b005")...)
	lines = append(lines, compile("b007", "example.com/m/p_test", []string{"./p/x_test.go"}, "b005", "b006")...)
	lines = append(lines, compile("b008", "example.com/m/p.test", []string{"$WORK/b008/_testmain.go"}, "b005", "b007")...)
	blocks, err := parseArchivePlan(strings.Join(lines, "\n"), testRoots)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{
		"example.com/m/p": true, "example.com/m/q": true, "example.com/m/p.test": true, "example.com/m/q.test": true,
		"example.com/m/p [example.com/m/p.test]": true, "example.com/m/q [example.com/m/p.test]": true,
		"example.com/m/q [example.com/m/q.test]": true, "example.com/m/p_test [example.com/m/p.test]": true,
	}
	if err := identifyVariants(blocks, ids, map[string]bool{}, true); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"b002": "example.com/m/p",
		"b003": "example.com/m/q [example.com/m/q.test]",
		"b004": "example.com/m/q.test",
		"b005": "example.com/m/p [example.com/m/p.test]",
		"b006": "example.com/m/q [example.com/m/p.test]",
		"b007": "example.com/m/p_test [example.com/m/p.test]",
		"b008": "example.com/m/p.test",
	}
	names := map[string]bool{}
	for id, v := range want {
		b := blocks[id]
		if b == nil || b.importPath != v || b.name != stableName(v) {
			t.Errorf("%s: %+v, want %s", id, b, v)
			continue
		}
		names[b.name] = true
	}
	if len(blocks) != len(want) || len(names) != len(want) {
		t.Errorf("%d blocks with %d names, want %d of each", len(blocks), len(names), len(want))
	}
}

// A "go list -export -deps -test -n" plan names each step by import path
// only: identifyVariants gives each its package's ID, a test variant by its
// test files, a package recompiled for a test by its imports, and leaves
// the test mains out.
func TestIdentifyVariants(t *testing.T) {
	compile := func(id, pkg string, files []string, deps ...string) []string {
		lines := []string{"mkdir -p $WORK/" + id + "/", "", "#", "# " + pkg, "#", "", "cat >$WORK/" + id + "/importcfg << 'EOF' # internal"}
		for _, d := range deps {
			lines = append(lines, "packagefile x=$WORK/"+d+"/_pkg_.a")
		}
		return append(lines, "EOF",
			"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/"+id+"/_pkg_.a -p "+pkg+" -importcfg $WORK/"+id+"/importcfg -pack "+strings.Join(files, " "))
	}
	var lines []string
	lines = append(lines, compile("b002", "example.com/m/p", []string{"./p/p.go"})...)
	lines = append(lines, compile("b003", "example.com/m/q", []string{"./q/q.go"}, "b002")...)
	lines = append(lines, compile("b004", "example.com/m/p", []string{"./p/p.go", "./p/p_test.go"})...)
	lines = append(lines, compile("b005", "example.com/m/q", []string{"./q/q.go"}, "b004")...)
	lines = append(lines, compile("b006", "example.com/m/p_test", []string{"./p/x_test.go"}, "b004", "b005")...)
	lines = append(lines, compile("b007", "example.com/m/p.test", []string{"$WORK/b007/_testmain.go"}, "b004", "b006")...)
	// A main package whose only tests are external: compiled once as main,
	// and once for its tests as a library.
	lines = append(lines, strings.Replace(strings.Join(compile("b008", "example.com/m/cmd", []string{"./cmd/main.go"}), "\n"), "-p example.com/m/cmd ", "-p main ", 1))
	lines = append(lines, compile("b009", "example.com/m/cmd", []string{"./cmd/main.go"})...)
	blocks, err := parseArchivePlan(strings.Join(lines, "\n"), testRoots)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{
		"example.com/m/cmd": true, "example.com/m/cmd [example.com/m/cmd.test]": true,
		"example.com/m/p": true, "example.com/m/q": true, "example.com/m/p.test": true,
		"example.com/m/p [example.com/m/p.test]": true, "example.com/m/q [example.com/m/p.test]": true,
		"example.com/m/p_test [example.com/m/p.test]": true,
	}
	mains := map[string]bool{"example.com/m/cmd": true}
	if err := identifyVariants(blocks, ids, mains, false); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"b002": "example.com/m/p",
		"b003": "example.com/m/q",
		"b004": "example.com/m/p [example.com/m/p.test]",
		"b005": "example.com/m/q [example.com/m/p.test]",
		"b006": "example.com/m/p_test [example.com/m/p.test]",
		"b008": "example.com/m/cmd",
		"b009": "example.com/m/cmd [example.com/m/cmd.test]",
	}
	if len(blocks) != len(want) {
		t.Errorf("%d blocks, want %d: the test main stays", len(blocks), len(want))
	}
	names := map[string]bool{}
	for id, v := range want {
		b := blocks[id]
		if b == nil || b.importPath != v || b.name != stableName(v) {
			t.Errorf("%s: %+v, want %s", id, b, v)
			continue
		}
		names[b.name] = true
	}
	if len(names) != len(want) {
		t.Errorf("variants share names: %v", names)
	}
	// With -buildmode=plugin, a main package compiles as a library, alike in
	// both steps: the first is the plain package. Without tests, it has one.
	plugin := strings.ReplaceAll(strings.Join(lines, "\n"), "-p main ", "-p example.com/m/cmd ")
	blocks, _ = parseArchivePlan(plugin, testRoots)
	if err := identifyVariants(blocks, ids, mains, false); err != nil {
		t.Fatal(err)
	}
	if blocks["b008"].importPath != "example.com/m/cmd" || blocks["b009"].importPath != "example.com/m/cmd [example.com/m/cmd.test]" {
		t.Errorf("plugin build mode: %s, %s", blocks["b008"].importPath, blocks["b009"].importPath)
	}
	// Step numbers have at least three digits: b1000 comes after b900.
	blocks, _ = parseArchivePlan(strings.NewReplacer("$WORK/b008/", "$WORK/b900/", "$WORK/b009/", "$WORK/b1000/").Replace(plugin), testRoots)
	if err := identifyVariants(blocks, ids, mains, false); err != nil {
		t.Fatal(err)
	}
	if blocks["b900"].importPath != "example.com/m/cmd" || blocks["b1000"].importPath != "example.com/m/cmd [example.com/m/cmd.test]" {
		t.Errorf("past step 999: %s, %s", blocks["b900"].importPath, blocks["b1000"].importPath)
	}
	blocks, _ = parseArchivePlan(strings.Join(lines[:len(lines)-len(compile("b009", "example.com/m/cmd", []string{"./cmd/main.go"}))], "\n"), testRoots)
	if err := identifyVariants(blocks, map[string]bool{"example.com/m/cmd": true, "example.com/m/p": true, "example.com/m/q": true,
		"example.com/m/p [example.com/m/p.test]": true, "example.com/m/q [example.com/m/p.test]": true, "example.com/m/p_test [example.com/m/p.test]": true}, mains, false); err != nil || blocks["b008"].importPath != "example.com/m/cmd" {
		t.Errorf("a main package without tests: %v, %s", err, blocks["b008"].importPath)
	}
	delete(ids, "example.com/m/q [example.com/m/p.test]")
	blocks, _ = parseArchivePlan(strings.Join(lines, "\n"), testRoots)
	if err := identifyVariants(blocks, ids, mains, false); err == nil {
		t.Error("a step that is no listed package was taken")
	}
}

// A cgo package's compile reads cgo's Go output from its work directory,
// which cgoOutputs names in the compile's order.
func TestCgoOutputs(t *testing.T) {
	blocks, err := parsePlan(mainLink(
		"cd /src",
		"TERM='dumb' CGO_LDFLAGS='' /usr/local/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b001/ -importpath example.com/m -- -I $WORK/b001/ -O2 -g ./main.go ./b.go",
		"/usr/local/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -pack ./plain.go $WORK/b001/_cgo_gotypes.go $WORK/b001/main.cgo1.go $WORK/b001/b.cgo1.go $WORK/b001/_cgo_import.go",
	), testRoots)
	if err != nil {
		t.Fatal(err)
	}
	got := blocks["b001"].cgoOutputs()
	want := []string{"_cgo_gotypes.go", "main.cgo1.go", "b.cgo1.go", "_cgo_import.go"}
	if !slices.Equal(got, want) {
		t.Errorf("cgoOutputs: %q, want %q", got, want)
	}
}

// The manifest's build tags are go build's: the last -tags flag's, whatever
// its form.
func TestBuildTags(t *testing.T) {
	for _, c := range []struct {
		flags []string
		want  []string
	}{
		{nil, nil},
		{[]string{"-race", "-ldflags=-X a.b=c"}, nil},
		{[]string{"-tags=b,a"}, []string{"b", "a"}},
		{[]string{"-tags", "x y", "-trimpath"}, []string{"x", "y"}},
		{[]string{"--tags=one", "-tags=two"}, []string{"two"}},
	} {
		if got := buildTags(c.flags); !slices.Equal(got, c.want) {
			t.Errorf("buildTags(%q): %q, want %q", c.flags, got, c.want)
		}
	}
}

func TestCompileC(t *testing.T) {
	for _, tc := range []struct {
		outside bool
		weight  int64
		want    string
	}{
		{false, 8 << 10, soloCompileC},
		{false, 8 << 20, soloCompileC},
		{true, 8 << 10, depCompileC},
		{true, heavyWeight - 1, depCompileC},
		{true, heavyWeight, soloCompileC},
		{true, 8 << 20, soloCompileC},
	} {
		if got := compileC(tc.outside, tc.weight); got != tc.want {
			t.Errorf("compileC(%v, %d) = %s, want %s", tc.outside, tc.weight, got, tc.want)
		}
	}
}

func TestByHeight(t *testing.T) {
	got := byHeight(map[string]int64{"a@v1": 5, "b@v1": 90, "c@v1": 5, "d@v1": 40})
	want := []string{"b@v1", "d@v1", "a@v1", "c@v1"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("byHeight = %v, want %v", got, want)
	}
}

// The first slots go to the highest packages that import nothing the walk
// builds; a package importing one waits, however high.
func TestFirstSlots(t *testing.T) {
	nodes := map[string]*node{
		"low":    {},
		"high":   {Deps: []string{"outside"}},
		"mid":    {},
		"higher": {Deps: []string{"low"}},
	}
	heights := map[string]int64{"low": 1, "high": 50, "mid": 20, "higher": 90}
	got := firstSlots(nodes, heights, 2)
	if len(got) != 2 || !got["high"] || !got["mid"] {
		t.Errorf("firstSlots = %v, want high and mid", got)
	}
	if got := firstSlots(nodes, heights, 16); len(got) != 3 || got["higher"] {
		t.Errorf("firstSlots with room for all = %v, want the three leaves", got)
	}
}

// A source package weighs its Go files' real sizes, not the headers the plan
// saw; a dependency keeps the plan's weight.
func TestWeighSource(t *testing.T) {
	blocks := map[string]*block{
		"b001": {srcFiles: []string{"cmd/x/main.go", "cmd/x/big.go", "cmd/x/**"}},
		"b002": {},
	}
	weights := map[string]int64{"b001": 9000, "b002": 50000}
	sizes, err := parseSizes("100 cmd/x/main.go\n2000000 cmd/x/big.go\n7 other/o.go\n")
	if err != nil {
		t.Fatal(err)
	}
	weighSource(blocks, weights, sizes)
	if want := int64(8<<10 + 100 + 2000000); weights["b001"] != want {
		t.Errorf("source package weight %d, want %d", weights["b001"], want)
	}
	if weights["b002"] != 50000 {
		t.Errorf("dependency weight %d, want 50000", weights["b002"])
	}
	if _, err := parseSizes("x cmd/x/main.go\n"); err == nil {
		t.Error("a malformed line parsed")
	}
}

// A dependencies-only archive compiles the packages of other modules and the
// standard library, and nothing of the module's own, nor what imports it.
func TestDependencyBlocks(t *testing.T) {
	blocks := map[string]*block{
		"b001": {id: "b001", importPath: "example.com/app", deps: []string{"b002", "b003"}},
		"b002": {id: "b002", importPath: "example.com/app/internal/dagger", deps: []string{"b003", "b004"}},
		"b003": {id: "b003", importPath: "github.com/dep/x", deps: []string{"b004"}},
		"b004": {id: "b004", importPath: "fmt"},
		"b005": {id: "b005", importPath: "example.com/app.test", deps: []string{"b001"}},
		"b006": {id: "b006", importPath: "github.com/dep/x/xtest", deps: []string{"b002"}},
	}
	own := map[string]bool{"example.com/app": true, "example.com/app/internal/dagger": true}
	got := dependencyBlocks(blocks, own)
	var ids []string
	for id := range got {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if want := []string{"b003", "b004"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("dependencyBlocks = %q, want %q", ids, want)
	}
}

// The listing Archives writes for the export driver holds the packages
// outside the module, with their imports, and nothing of the module's own,
// so that it changes only when the dependencies do.
func TestDependencyListing(t *testing.T) {
	list := `{"ImportPath":"example.com/m","Name":"main","Dir":"/src","Module":{"Path":"example.com/m","Main":true},"GoFiles":["main.go"],"Imports":["fmt","example.com/dep"]}
{"ImportPath":"example.com/dep","Name":"dep","Dir":"/gobuild/modcache/example.com/dep@v1.0.0","Module":{"Path":"example.com/dep","Version":"v1.0.0"},"GoFiles":["dep.go"],"Imports":["fmt","example.com/dep/vendored"],"ImportMap":{"example.com/dep/vendored":"vendored"}}
{"ImportPath":"fmt","Name":"fmt","Dir":"/usr/local/go/src/fmt","GoFiles":["print.go"],"Imports":["errors"]}
{"ImportPath":"example.com/m/internal/x","Name":"x","Dir":"/src/internal/x","Module":{"Path":"example.com/m","Main":true}}
`
	got, err := dependencyListing(list)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ImportPath":"example.com/dep","Name":"dep","Imports":["fmt","example.com/dep/vendored"],"ImportMap":{"example.com/dep/vendored":"vendored"}}
{"ImportPath":"fmt","Name":"fmt","Imports":["errors"]}
`
	if got != want {
		t.Errorf("dependencyListing =\n%s\nwant\n%s", got, want)
	}
}

// A package's test binary from a plan of several builds the block that links
// it and what that block depends on, and nothing of the other binaries.
func TestClosure(t *testing.T) {
	blocks := map[string]*block{
		"b001": {id: "b001", deps: []string{"b003", "b004"}},
		"b002": {id: "b002", deps: []string{"b004", "b005"}},
		"b003": {id: "b003", deps: []string{"b004"}},
		"b004": {id: "b004"},
		"b005": {id: "b005"},
	}
	got := closure(blocks, "b001")
	if !reflect.DeepEqual(got, map[string]bool{"b001": true, "b003": true, "b004": true}) {
		t.Errorf("closure of b001: %v", got)
	}
}

// The go command quotes for display, not for shell replay. In particular,
// the dev engine's RunnerHost URL has bare ampersands in go build -n.
func TestScriptLinkerValues(t *testing.T) {
	values := []string{
		"docker-image://localhost/dagger-engine.dev?container=dagger-engine.dev&volume=dagger-engine.dev&cleanup=false",
		"hello world",
		"it's literal",
		"$HOME `printf expanded` $(printf expanded)",
		"a;b|c>d<e*?[f]",
		"line one\nline two\tend",
		`C:\some\path`,
	}
	for _, value := range values {
		for _, joined := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/joined=%t", value, joined), func(t *testing.T) {
				arg := "main.RunnerHost=" + value
				flag := "-X " + goPlanArg(arg)
				want := []string{"-X", arg, "-X", "main.Tag=next"}
				if joined {
					flag = goPlanArg("-X=" + arg)
					want = []string{"-X=" + arg, "-X", "main.Tag=next"}
				}
				plan := strings.Replace(mainLink(), "-buildmode=exe ", "-buildmode=exe "+flag+" -X main.Tag=next ", 1)
				blocks, err := parsePlan(plan, testRoots)
				if err != nil {
					t.Fatal(err)
				}
				script := blocks["b001"].script(blocks, soloCompileC)
				at := strings.Index(script, "/link ")
				if at < 0 {
					t.Fatalf("no linker command:\n%s", script)
				}
				command := "capture " + script[at+len("/link "):]
				// Exercise the shell without executing the compiler or linker.
				cmd := exec.Command("sh", "-c", "capture() { printf '%s\\000' \"$@\"; }; "+command)
				cmd.Dir = t.TempDir()
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("replay: %v\n%s", err, command)
				}
				args := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
				// Five fixed arguments precede the values; the archive follows.
				if len(args) < 6 || !slices.Equal(args[5:len(args)-1], want) {
					t.Fatalf("linker arguments: %q; want values %q", args, want)
				}
			})
		}
	}
}

// Match cmd/go's joinUnambiguously, including its deliberately incomplete
// shell quoting, so regression inputs look like actual dry-run output.
func goPlanArg(s string) string {
	q := strconv.Quote(s)
	if s == "" || strings.ContainsAny(s, " ()>;") || len(q) > len(s)+2 {
		return q
	}
	return s
}
