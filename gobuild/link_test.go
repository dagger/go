package main

import (
	"slices"
	"strings"
	"testing"
)

// go test keeps its binary's debug information when GOFLAGS ask for a profile
// or for the binary itself.
func TestNeedsBinary(t *testing.T) {
	for _, c := range []struct {
		goflags []string
		want    bool
	}{
		{nil, false},
		{[]string{"-tags=x", "-count=1", "-coverprofile=c.out"}, false},
		{[]string{"-cpuprofile=cpu.out"}, true},
		{[]string{"--test.memprofile=mem.out"}, true},
		{[]string{"-blockprofile=b.out"}, true},
		{[]string{"-mutexprofile=m.out"}, true},
		{[]string{"-o=/out/x.test"}, true},
		// The last one wins, under either of a profile's names, and an empty
		// one writes nothing.
		{[]string{"-cpuprofile=cpu.out", "-cpuprofile="}, false},
		{[]string{"-cpuprofile=cpu.out", "-test.cpuprofile="}, false},
		{[]string{"-test.cpuprofile=cpu.out", "-cpuprofile="}, false},
		{[]string{"-cpuprofile=", "-test.cpuprofile=cpu.out"}, true},
	} {
		if got := needsBinary(c.goflags); got != c.want {
			t.Errorf("needsBinary(%q) = %v, want %v", c.goflags, got, c.want)
		}
	}
}

// -dwarf=false and -s -w go ahead of the call's own flags, and not in package
// runtime's test binary.
func TestOmitDebug(t *testing.T) {
	const compile = "/p/pkg/tool/linux_amd64/compile -o /a.a -p main ./_testmain.go"
	link := func(importPath, line string) *block {
		return &block{importPath: importPath, lines: []string{compile, line}, linkAt: 2}
	}
	blocks := map[string]*block{
		"a": link("example.com/a.test", "/p/link -o /a.test -importcfg /a/cfg -buildmode=exe -buildid=x -s=false /a.a"),
		"b": link("example.com/b.test", `/p/link -o /b.test -importcfg /b/cfg -installsuffix "custom build" -buildmode=exe /b.a`),
		"r": link("runtime.test", "/p/link -o /r.test -importcfg /r/cfg -buildmode=exe /r.a"),
	}
	omitDebug(blocks, []string{"a", "b", "r"})
	for id, want := range map[string]string{
		"a": "/p/link -o /a.test -importcfg /a/cfg -s -w -buildmode=exe -buildid=x -s=false /a.a",
		"b": `/p/link -o /b.test -importcfg /b/cfg -s -w -installsuffix "custom build" -buildmode=exe /b.a`,
		"r": "/p/link -o /r.test -importcfg /r/cfg -buildmode=exe /r.a",
	} {
		compiled := strings.Replace(compile, "compile ", "compile -dwarf=false ", 1)
		if id == "r" {
			compiled = compile
		}
		if got := blocks[id].lines; !slices.Equal(got, []string{compiled, want}) {
			t.Errorf("%s: lines %q, want %q and the link %q", id, got, compiled, want)
		}
	}
}
