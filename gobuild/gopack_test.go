package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The shells a base image may have as its sh, BusyBox's, dash and bash, as
// go-dev's gobuildCheck installs them. bash runs a script as sh in posix mode.
var gopackShells = [][]string{{"sh"}, {"dash"}, {"bash", "--posix"}}

// runGopack runs the step under each shell's gopack, in a UTF-8 locale, in
// which a shell may count characters where the header counts bytes. It skips
// the test of a shell the machine lacks: a Go image need not have dash or bash.
func runGopack(t *testing.T, shell []string, dir, script string, env ...string) {
	t.Helper()
	if _, err := exec.LookPath(shell[0]); err != nil {
		t.Skip(err)
	}
	cmd := exec.Command(shell[0], append(shell[1:], "-c", "set -e\n"+script)...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "LC_ALL=C.UTF-8"), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", shell[0], err, out)
	}
}

// The script's gopack appends what go build's own pack step appends, byte for
// byte: the plan's step is run by it on the archive go build packed, cut back
// to what the compiler wrote.
func TestGopackMatchesGoBuild(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{"go.mod": "module example.com/p\n\ngo 1.25\n", "p.go": "package p\n"}
	// Object names shorter and longer than the header's 16 bytes, and one
	// that isn't ASCII, cut inside a character.
	objects := []string{"a", "a_name_longer_than_the_header_holds", "abcdefghijklmnoé"}
	for i, name := range objects {
		n := strconv.Itoa(i)
		files[name+".s"] = "#include \"textflag.h\"\nGLOBL ·v" + n + "<>(SB), RODATA, $" + strconv.Itoa(i+1) + "\n"
	}
	// .syso files, which the go command packs as they are: a short name, one
	// of exactly 16 bytes, and longer ones, whose suffix newer releases keep,
	// one of them cut inside a character then. Newer releases also take only
	// object files, so each is an ELF header with nothing in it.
	var object bytes.Buffer
	if err := binary.Write(&object, binary.LittleEndian, elf.Header64{
		Ident:   [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Version: uint32(elf.EV_CURRENT),
		Ehsize:  64,
	}); err != nil {
		t.Fatal(err)
	}
	syso := []string{"s.syso", "abcdefghijk.syso", "abcdefghijklmnop.syso", "abcdefghijébcdefgh.syso"}
	for i, name := range syso {
		files[name] = object.String() + strings.Repeat("x", i)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.Command("go", "build", "-work", "-x", "-o", "p.a", ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOCACHE="+t.TempDir(), "GOTMPDIR="+t.TempDir(), "GOFLAGS=", "GOWORK=off", "CGO_ENABLED=0", "GOTOOLCHAIN=local")
	log, err := build.CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, log)
	}
	var work, compile, step string
	for _, l := range strings.Split(string(log), "\n") {
		if w, ok := strings.CutPrefix(l, "WORK="); ok {
			work = w
		}
		if reCompile.MatchString(l) {
			compile = l
		}
		if s, byGopack := packStep(l); byGopack {
			step = s
		}
	}
	if work == "" || compile == "" || step == "" {
		t.Fatalf("no work directory, compile or pack step in:\n%s", log)
	}
	want, err := os.ReadFile(filepath.Join(dir, "p.a"))
	if err != nil {
		t.Fatal(err)
	}
	// "gopack ARCHIVE OBJECT... # internal"
	args := strings.Fields(strings.ReplaceAll(strings.TrimSuffix(step, " # internal"), "$WORK", work))[1:]
	if len(args) != 1+len(objects)+len(syso) {
		t.Fatalf("pack step: %q, want an archive, %d objects and %d .syso files", step, len(objects), len(syso))
	}
	appended := 0
	for _, o := range args[1:] {
		if !filepath.IsAbs(o) {
			o = filepath.Join(dir, o)
		}
		info, err := os.Stat(o)
		if err != nil {
			t.Fatal(err)
		}
		appended += 60 + int(info.Size()+info.Size()%2)
	}
	compiled := want[:len(want)-appended]
	for _, shell := range gopackShells {
		t.Run(shell[0], func(t *testing.T) {
			if err := os.WriteFile(args[0], compiled, 0o644); err != nil {
				t.Fatal(err)
			}
			runGopack(t, shell, dir, gopack(!cutsSysoSuffix(compile))+step, "WORK="+work)
			got, err := os.ReadFile(args[0])
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("appended\n%q\nwant\n%q", got[len(compiled):], want[len(compiled):])
			}
		})
	}
}

// An object of an odd size is padded, one of an even size isn't, in every
// shell, whatever the sizes of the objects a Go release assembles.
func TestGopackPadsOddSizes(t *testing.T) {
	const archive = "!<arch>\n"
	objects := []struct{ name, data string }{{"odd.o", "abc"}, {"even.o", "de\x00f"}, {"empty.o", ""}, {"last_object_of_all.o", "g"}}
	want := archive
	step := "gopack out.a"
	for _, o := range objects {
		name := o.name + strings.Repeat(" ", 16)
		want += name[:16] + fmt.Sprintf("%-12d%-6d%-6d%-8o%-10d`\n", 0, 0, 0, 0o644, len(o.data)) + o.data + strings.Repeat("\x00", len(o.data)%2)
		step += " ./" + o.name
	}
	for _, shell := range gopackShells {
		t.Run(shell[0], func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "out.a"), []byte(archive), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, o := range objects {
				if err := os.WriteFile(filepath.Join(dir, o.name), []byte(o.data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			runGopack(t, shell, dir, gopack(true)+step)
			got, err := os.ReadFile(filepath.Join(dir, "out.a"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("%q, want %q", got, want)
			}
		})
	}
}
