package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"iter"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// roots are where a plan's files live: the workspace source at its mount
// path, module downloads at GOMODCACHE, and the build's working directory.
type roots struct {
	Src string `json:"src"`
	Mod string `json:"mod"`
	Cwd string `json:"cwd"`
}

// block is one package's commands from a go build -n plan.
type block struct {
	id         string // bNNN in the plan
	importPath string
	name       string // stable directory name under /work
	lines      []string
	deps       []string // other block ids
	srcFiles   []string // relative to roots.Src; may hold patterns ("<dir>/**")
	modFiles   []string // relative to roots.Mod; may hold "<dir>/**" patterns
	// srcNonGo marks a package in the source with C or assembly, which
	// also reads every file in the source that isn't Go.
	srcNonGo bool
	// isLink marks the main package's block (b001), which compiles and links.
	isLink bool
	// linkAt is 1 plus the index in lines of the command that runs the
	// linker, or 0: heredoc data that names the linker is no command.
	linkAt int
	// out is the main package's output under its work directory, from the
	// plan's last move of it, e.g. exe/a.out or exe/a.out.so.
	out string
	// cgo marks a package that runs the cgo tool and a C compiler; dir is
	// the package's directory, where the cgo tool runs.
	cgo bool
	dir string
	// isProfile marks the step that preprocesses a PGO profile; profile, on
	// a package's block, names that step when the package's compile reads it.
	isProfile bool
	profile   string
}

var (
	reMkdir       = regexp.MustCompile(`^mkdir -p \$WORK/(b\d+)/`)
	reWorkRef     = regexp.MustCompile(`\$WORK/(b\d+)`)
	reRelFile     = regexp.MustCompile(`(^|\s)\./([^\s"';]+)`)
	reDotSlash    = regexp.MustCompile(`(^|\s)\./`)
	reBuildID     = regexp.MustCompile(`\s-buildid[ =]\S+`)
	reBuildIDStep = regexp.MustCompile(`^(go tool buildid|\S+/buildid) -w `)
	reConc        = regexp.MustCompile(`\s-c=\d+`)
	// A compile's toolchain, from its -goversion: go1.N or go1.N.P, quoted
	// when the version carries experiments ("go1.26.1-x X:boringcrypto").
	reGoVersion = regexp.MustCompile(`\s-goversion ["']?go1\.(\d+)(?:\.(\d+))?`)
	// The Go compiler, run directly or through a -toolexec program.
	reCompile = regexp.MustCompile(`(/pkg/tool/[^/\s]+/compile) `)
	// The Go linker, run directly or through a -toolexec program. Only a
	// command runs it: parsePlan keeps heredoc data, which may name it, out.
	reLink = regexp.MustCompile(`/pkg/tool/[^/\s]+/link `)
	// reToolDir is the host part of the toolchain's tool directory as the
	// plan names it, by the machine's GOHOSTOS_GOHOSTARCH, e.g. the
	// "/pkg/tool/linux_amd64/" of /usr/local/go/pkg/tool/linux_amd64/compile.
	reToolDir    = regexp.MustCompile(`/pkg/tool/[^/\s]+/`)
	reDepArchive = regexp.MustCompile(`\$WORK/(b\d+)/_pkg_\.a`)
	// cat >TARGET << 'EOF' [# internal]
	reHeredoc = regexp.MustCompile(`^cat >(\S+) << 'EOF'( # internal)?$`)
	// mkdir -p DIR [&& REST]
	reMkdirLine = regexp.MustCompile(`^mkdir -p (\S+)(?: && (.*))?$`)
	// The link output's move to the go build -o path: exe/a.out, or
	// exe/a.out.so for a plugin, exe/a.out.exe for Windows...
	reLinkOut = regexp.MustCompile(`^mv \$WORK/(b\d+)/(exe/\S+) `)
	// A test link's output, which no move follows: $WORK/bNNN/<pkg>.test.
	reTestLinkOut = regexp.MustCompile(`/link -o \$WORK/(b\d+)/([^/\s]+) `)
	// A link's import config, the first of its steps.
	reLinkCfg = regexp.MustCompile(`^cat >\$WORK/(b\d+)/importcfg\.link << 'EOF'`)
	// The go command's build ID for a link, before any of the call's own
	// -ldflags, and the link's import config.
	reLinkBuildID = regexp.MustCompile(` -buildid=\S+`)
	reImportcfg   = regexp.MustCompile(` -importcfg (\S+)`)
	// A C compile's output and source, which end its command.
	reCOut = regexp.MustCompile(` -o \S+ -c \S+$`)
	reEnv  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

// planOut is where the plan's go build writes the binary. The plan's own
// mkdir and mv for it are dropped: the binary is read from the link's exec.
const planOut = "/gobuild/out"

// mainID is the block id of a binary's main package, compiled and linked in
// one exec. A test binary's main package is the one that links, b001 or,
// with -coverpkg, another.
const mainID = "b001"

// linkID is the id of the block that links: the main package's.
func linkID(blocks map[string]*block) string {
	for id, b := range blocks {
		if b.isLink {
			return id
		}
	}
	return mainID
}

func stableName(importPath string) string {
	sum := sha256.Sum256([]byte(importPath))
	return "p" + hex.EncodeToString(sum[:6])
}

// parsePlan splits a go build -n plan into per-package blocks and records
// each block's input files and dependencies.
func parsePlan(plan string, r roots) (map[string]*block, error) {
	return parseBlocks(plan, r, planBinary)
}

// parseTestsPlan is parsePlan for a go test -c plan of several packages'
// test binaries, written to -o /dev/null: each test main's block links.
func parseTestsPlan(plan string, r roots) (map[string]*block, error) {
	return parseBlocks(plan, r, planTests)
}

// parseArchivePlan is parsePlan for a plan of many packages whose archives
// are what's wanted: a main package's block is its compile, without the
// link that follows it, and no block links.
func parseArchivePlan(plan string, r roots) (map[string]*block, error) {
	return parseBlocks(plan, r, planArchives)
}

// planKind is what a plan builds: one binary or test binary, which links
// once, several test binaries, each linked, or archives, linked by none.
type planKind int

const (
	planBinary planKind = iota
	planTests
	planArchives
)

// identifyVariants names each block of a "go list -export -deps -test -n"
// plan by its package's ID in the listing, ids: "p" for a plain package,
// "p [p.test]" for one compiled with its test files, "p_test [p.test]" for
// an external test package, and "q [p.test]" for a package recompiled
// against p's test variant. The plan's headers name only the import path, so
// a block compiled with test files is a test package, and a block whose
// imports were compiled for a test is that test's too. A main package with
// tests (mains) is compiled for them a second time, as a library, even when
// only its external tests need it: of its two steps, the one that compiles
// it as main, or with -buildmode=plugin, which compiles both alike, the
// first by step, is the plain package. The test
// mains, which compile a _testmain.go no plan holds, are left out: nothing
// imports them. With testMains, as in a go test -c plan of several test
// binaries, they stay, each named by its own ID, "p.test". Each block's name
// follows its ID, so variants of a package don't share one.
func identifyVariants(blocks map[string]*block, ids, mains map[string]bool, testMains bool) error {
	for id, b := range blocks {
		if strings.HasSuffix(b.importPath, ".test") && !testMains {
			delete(blocks, id)
		}
	}
	for _, b := range blocks {
		b.deps = slices.DeleteFunc(b.deps, func(d string) bool { return blocks[d] == nil })
	}
	// The second step of each main package, its test variant.
	second := map[string]bool{}
	byMain := map[string][]*block{}
	for _, b := range blocks {
		if mains[b.importPath] {
			byMain[b.importPath] = append(byMain[b.importPath], b)
		}
	}
	for _, bs := range byMain {
		sort.Slice(bs, func(i, j int) bool {
			if mi, mj := bs[i].compiledAs() == "main", bs[j].compiledAs() == "main"; mi != mj {
				return mi
			}
			return stepNumber(bs[i].id) < stepNumber(bs[j].id)
		})
		if len(bs) > 1 {
			second[bs[1].id] = true
		}
	}
	resolved := map[string]string{}
	var resolve func(id string) (string, error)
	resolve = func(id string) (string, error) {
		if v, ok := resolved[id]; ok {
			return v, nil
		}
		b := blocks[id]
		if b.isProfile {
			return b.importPath, nil
		}
		if strings.HasSuffix(b.importPath, ".test") {
			// A test main, which only testMains keeps.
			if !ids[b.importPath] {
				return "", fmt.Errorf("plan step %s, %s, is no package the listing has", id, b.importPath)
			}
			resolved[id] = b.importPath
			return b.importPath, nil
		}
		forTest := ""
		for _, d := range b.deps {
			dv, err := resolve(d)
			if err != nil {
				return "", err
			}
			if _, t, ok := strings.Cut(dv, " ["); ok {
				if forTest != "" && forTest != t {
					return "", fmt.Errorf("%s imports packages compiled for two tests, [%s and [%s", b.importPath, forTest, t)
				}
				forTest = t
			}
		}
		v := b.importPath
		switch {
		case second[id]:
			v += " [" + v + ".test]"
		case b.compilesTests() && ids[v+" ["+v+".test]"]:
			v += " [" + v + ".test]"
		case b.compilesTests():
			v += " [" + strings.TrimSuffix(v, "_test") + ".test]"
		case forTest != "":
			v += " [" + forTest
		}
		if !ids[v] {
			return "", fmt.Errorf("plan step %s, %s, is no package the listing has", id, v)
		}
		resolved[id] = v
		return v, nil
	}
	for id, b := range blocks {
		v, err := resolve(id)
		if err != nil {
			return err
		}
		if !b.isProfile {
			b.importPath, b.name = v, stableName(v)
		}
	}
	return nil
}

// stepNumber is a plan step's number, from its id "bNNN": at least three
// digits, so "b1000" comes after "b999".
func stepNumber(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "b"))
	return n
}

// compiledAs is the package name a block's compile gives its package with
// -p: "main" for a main package, its import path otherwise.
func (b *block) compiledAs() string {
	for _, l := range b.lines {
		if !reCompile.MatchString(l) {
			continue
		}
		w := shellWords(l)
		for i := 0; i+1 < len(w); i++ {
			if w[i] == "-p" {
				return w[i+1]
			}
		}
	}
	return ""
}

// compilesTests reports whether a block's compile reads _test.go files.
func (b *block) compilesTests() bool {
	for _, l := range b.lines {
		if !reCompile.MatchString(l) {
			continue
		}
		for _, w := range shellWords(l) {
			if strings.HasSuffix(w, "_test.go") {
				return true
			}
		}
	}
	return false
}

func parseBlocks(plan string, r roots, kind planKind) (map[string]*block, error) {
	blocks := map[string]*block{}
	var cur *block
	cwd := r.Cwd
	inEmbedcfg := false
	inHeredoc := false
	var embedcfg strings.Builder
	// A package's header ("#", "# importpath", "#") comes before the mkdir
	// of its work directory in some Go releases (1.24) and after it in
	// others, so a header waits for a block without one.
	pending := ""
	// The block whose link is being left out, from its import config to the
	// next block.
	linking := ""
	// enter makes b the block the next lines are, from where the plan is:
	// the go command prints "cd" only when the directory changes, so the
	// current directory is carried into the block explicitly, whenever its
	// lines start or, as with -cover, resume after another block's. A block
	// never works in another's work directory, which its exec doesn't have:
	// the plan left the previous block there, as -cover's runs of the cover
	// tool do, and the block's own commands change directory before they
	// need one. Carried in, it would make the block depend on the other.
	enter := func(b *block) {
		cur = b
		if ref := firstWorkRef(cwd); ref != "" && ref != b.id {
			cwd = r.Cwd
		}
		cur.lines = append(cur.lines, "mkdir -p "+shQuote(cwd)+" && cd "+shQuote(cwd))
	}
	lines := strings.Split(plan, "\n")
	for i := 0; i < len(lines); i++ {
		// go -n prints its work directory as "$WORK", which is not an
		// absolute path, so a work file it hands the cgo tool from a source
		// directory, such as the cover tool's output, comes out as
		// "./$WORK/...". It runs it as the absolute path it is.
		line := strings.ReplaceAll(lines[i], "./$WORK/", "$WORK/")
		if line == "#" && i+2 < len(lines) && strings.HasPrefix(lines[i+1], "# ") && lines[i+2] == "#" {
			// Go 1.26 prints a package's header after its work directory's
			// mkdir, and Go 1.25 before it. A header followed by a new
			// block's mkdir is that block's: before a test binary's first
			// package, the block still without a header is the test main's,
			// whose work directory is made first.
			if h := strings.TrimPrefix(lines[i+1], "# "); cur != nil && cur.importPath == "" && !mkdirsNewBlock(lines[i+3:], blocks) {
				cur.importPath = h
			} else {
				pending = h
			}
			// Not kept: it names the package, which script writes itself, and
			// kept in place it would land in the previous block's script.
			i += 2
			continue
		}
		// A heredoc's lines are data, not commands, up to its EOF, which
		// may end its last line.
		content := inHeredoc
		if inHeredoc {
			inHeredoc = !strings.HasSuffix(line, "EOF")
		} else if strings.HasPrefix(line, "cat >") && reHeredoc.MatchString(line) {
			inHeredoc = true
		}
		if linking != "" {
			if m := mkdirStep(line); m == nil || m[1] == linking {
				continue
			}
			linking = ""
		}
		if kind == planArchives && !content && strings.HasPrefix(line, "cat >$WORK/") {
			if m := reLinkCfg.FindStringSubmatch(line); m != nil {
				linking = m[1]
				continue
			}
		}
		// A test binary's main package has its work directory made before
		// any other's, and its steps (with -cover, a cover run before its
		// header) come long after: a line working in a block that has no
		// header yet is that block's, and a header waiting names it.
		if !content {
			if b, ok := blocks[firstWorkRef(line)]; ok && b.importPath == "" && b != cur {
				enter(b)
				if pending != "" {
					b.importPath, pending = pending, ""
				}
			}
		}
		if m := mkdirStep(line); m != nil {
			b, ok := blocks[m[1]]
			if !ok {
				b = &block{id: m[1], importPath: pending}
				blocks[m[1]] = b
				pending = ""
			}
			enter(b)
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(line, "mv $WORK/") {
			if m := reLinkOut.FindStringSubmatch(line); m != nil {
				if b, ok := blocks[m[1]]; ok {
					b.out = m[2]
				}
			}
		}
		switch {
		// The go command's build ID steps, printed as "go tool buildid" or
		// by the tool's path: nothing here carries an ID to fill in.
		case strings.Contains(line, "buildid -w ") && reBuildIDStep.MatchString(line),
			strings.HasPrefix(line, "mkdir -p "+planOut),
			strings.HasPrefix(line, "mv $WORK/"),
			strings.HasPrefix(line, "rm -rf $WORK/"),
			// A C compiler's flag probes: go build runs each once and keeps
			// the answer, so replaying them per C file only costs time.
			strings.HasSuffix(line, " || true") && strings.Contains(line, " -o /dev/null"):
			continue
		}
		if strings.HasPrefix(line, "cd ") {
			if w := shellWords(line); len(w) == 2 {
				cwd = w[1]
				if cwd == "." {
					cwd = r.Cwd
				}
			}
		} else if strings.HasPrefix(cwd, "$WORK/") && strings.Contains(line, "/cover ") {
			// The go command prints a path under the directory a command
			// runs in as "./", and runs it whole. The cover tool writes
			// the path it is given, a test main's _testmain.go, into the
			// line directives of what it generates, which -trimpath then
			// maps: it gets the whole path, as from the go command.
			line = reDotSlash.ReplaceAllString(line, "${1}"+strings.ReplaceAll(strings.TrimSuffix(cwd, "/"), "$", "$$")+"/")
		}
		// An embedcfg heredoc lists the files a package embeds, whatever
		// their extension, as JSON that may span lines; the go command
		// writes it without a trailing newline, so it can end in "}EOF".
		if strings.Contains(line, "/embedcfg << 'EOF'") {
			inEmbedcfg = true
			embedcfg.Reset()
			cur.lines = append(cur.lines, line)
			continue
		}
		if inEmbedcfg {
			if line == "EOF" || strings.HasSuffix(line, "}EOF") {
				inEmbedcfg = false
				embedcfg.WriteString(strings.TrimSuffix(line, "EOF"))
				if err := addEmbedded(cur, r, embedcfg.String()); err != nil {
					return nil, fmt.Errorf("%s: embedcfg: %w", cur.id, err)
				}
				if line != "EOF" {
					cur.lines = append(cur.lines, strings.TrimSuffix(line, "EOF"))
				}
				cur.lines = append(cur.lines, "EOF")
				continue
			}
			embedcfg.WriteString(line + "\n")
			cur.lines = append(cur.lines, line)
			continue
		}
		// The cgo tool runs in the package's directory, which its C
		// compiles read headers and sources from by bare names.
		if strings.Contains(line, "/cgo ") && strings.Contains(line, " -objdir ") {
			cur.cgo, cur.dir = true, cwd
			addDir(cur, r, cwd)
		}
		if strings.Contains(line, "/preprofile ") {
			cur.isProfile = true
		}
		cur.lines = append(cur.lines, line)
		if !content && strings.Contains(line, "/link ") && reLink.MatchString(line) {
			cur.linkAt = len(cur.lines)
		}
		// A directory change names where the next commands run, not an
		// input.
		if !strings.HasPrefix(line, "cd ") && mayNameInput(line, r) {
			addInputs(cur, r, cwd, line)
		}
	}
	for id, b := range blocks {
		switch {
		case b.isProfile:
			// A PGO profile's preprocessing is the one step without a
			// package header.
			b.importPath = "(pgo profile)"
		case b.importPath == "":
			return nil, fmt.Errorf("plan step %s has no package header", id)
		}
	}
	switch kind {
	case planBinary:
		if err := markLink(blocks); err != nil {
			return nil, err
		}
	case planTests:
		if err := markTestLinks(blocks); err != nil {
			return nil, err
		}
	}
	for id, b := range blocks {
		// Assembly and cgo's C compiles can #include files from anywhere in
		// their module, which the plan never names: a package in the module
		// cache that has either reads its whole module.
		withC := b.cgo
		for _, f := range b.modFiles {
			withC = withC || path.Ext(f) == ".s"
		}
		if withC {
			for _, f := range b.modFiles {
				if root := moduleRoot(f); root != "" {
					b.modFiles = appendUniq(b.modFiles, root+"/**")
				}
			}
		}
		// In the source, they include files by paths relative to their
		// directory ("../native/defs.inc"), of any name, including ones
		// the caller adds with includeExtraFiles: a package there that has
		// either reads every file in the source but the Go ones, which
		// leaves its key alone when Go code elsewhere changes.
		for _, f := range b.srcFiles {
			b.srcNonGo = b.srcNonGo || b.cgo || path.Ext(f) == ".s"
		}
		b.name = stableName(b.importPath)
		seen := map[string]bool{}
		for _, l := range b.lines {
			for ref := range workRefs(l) {
				if ref == id || seen[ref] {
					continue
				}
				seen[ref] = true
				// The profile isn't a dependency: every compile reads it,
				// and its output is mounted into every exec instead, so a
				// package's dependencies are the packages it imports.
				if blocks[ref].isProfile {
					b.profile = ref
					continue
				}
				b.deps = append(b.deps, ref)
			}
		}
		sort.Strings(b.deps)
		sort.Strings(b.srcFiles)
		sort.Strings(b.modFiles)
	}
	return blocks, nil
}

// workRefs are the work directories a plan line names, "bNNN" for each
// "$WORK/bNNN", in order: reWorkRef's matches, found without a regexp, as
// the plan's ~31,000 lines for dagger's CLI each need it.
func workRefs(l string) iter.Seq[string] {
	return func(yield func(string) bool) {
		const prefix = "$WORK/b"
		for {
			i := strings.Index(l, prefix)
			if i < 0 {
				return
			}
			start := i + len(prefix) - 1 // the "b"
			end := start + 1
			for end < len(l) && l[end] >= '0' && l[end] <= '9' {
				end++
			}
			if end > start+1 && !yield(l[start:end]) {
				return
			}
			l = l[end:]
		}
	}
}

// firstWorkRef is the first of a line's workRefs, or "".
func firstWorkRef(l string) string {
	for ref := range workRefs(l) {
		return ref
	}
	return ""
}

// mkdirStep is reMkdir's match of a line, checked first for the text every
// match starts with.
func mkdirStep(l string) []string {
	if !strings.HasPrefix(l, "mkdir -p $WORK/b") {
		return nil
	}
	return reMkdir.FindStringSubmatch(l)
}

// mayNameInput reports whether addInputs could find an input in a line: a
// path it records is under a root once cleaned, or relative ("./", "../").
// Without quotes or escapes, a line's words are its own text, and cleaning
// only drops "//", "./" and "../" parts, or a final "/." or "/.." that leaves
// a prefix of the path: so a line with none of those that names neither root
// names no input. Most lines, such as an import config's, are like that.
func mayNameInput(line string, r roots) bool {
	return strings.ContainsAny(line, `'"\`) || strings.Contains(line, "./") || strings.Contains(line, "//") ||
		strings.Contains(line, r.Src) || strings.Contains(line, r.Mod)
}

// moduleRoot is the module directory a path in the module cache is in,
// "<module>@<version>", or "" outside one.
func moduleRoot(f string) string {
	i := strings.Index(f, "@")
	if i < 0 {
		return ""
	}
	j := strings.Index(f[i:], "/")
	if j < 0 {
		return ""
	}
	return f[:i+j]
}

// errUnsupported marks what the per-package build doesn't do yet.
var errUnsupported = errors.New("unsupported for a per-package build")

// markLink marks the main package's block, which ends with the link.
func markLink(blocks map[string]*block) error {
	var links []string
	for id, b := range blocks {
		if b.linkAt > 0 {
			links = append(links, id)
		}
	}
	if len(links) > 1 {
		sort.Strings(links)
		return fmt.Errorf("%w: several links in the plan: %s", errUnsupported, strings.Join(links, ", "))
	}
	id := mainID
	if len(links) == 1 {
		id = links[0]
	}
	main, ok := blocks[id]
	if !ok {
		return fmt.Errorf("%w: no main package in the plan", errUnsupported)
	}
	main.isLink = true
	if main.linkLine() == "" {
		return fmt.Errorf("%w: no link step for %s", errUnsupported, main.importPath)
	}
	// A test link writes the test binary where it stays; go test copies it
	// to -o itself.
	if m := reTestLinkOut.FindStringSubmatch(main.linkLine()); main.out == "" && m != nil && m[1] == id {
		main.out = m[2]
	}
	if main.out == "" {
		return fmt.Errorf("%w: no link output for %s", errUnsupported, main.importPath)
	}
	return nil
}

// markTestLinks marks the blocks of a plan of several test binaries that
// link: each test main's, which links its binary where it stays, as with
// -o /dev/null nothing copies it out.
func markTestLinks(blocks map[string]*block) error {
	n := 0
	for id, b := range blocks {
		if b.linkAt == 0 {
			continue
		}
		b.isLink = true
		if m := reTestLinkOut.FindStringSubmatch(b.linkLine()); m != nil && m[1] == id {
			b.out = m[2]
		}
		if b.out == "" {
			return fmt.Errorf("%w: no link output for %s", errUnsupported, b.importPath)
		}
		n++
	}
	if n == 0 {
		return fmt.Errorf("%w: no test binary in the plan", errUnsupported)
	}
	return nil
}

// addInputs records the files and directories under the source and module
// roots that a plan line names: arguments, flag values after "=", and -I and
// -L directories, each relative to cwd when it starts with "./" or "../". A
// path in a -trimpath or prefix-map rewrite, or after -o, isn't an input.
func addInputs(b *block, r roots, cwd, line string) {
	words := shellWords(line)
	for i, w := range words {
		prev := ""
		if i > 0 {
			prev = words[i-1]
		}
		if prev == "-o" || prev == "-trimpath" || isRewriteFlag(w) {
			continue
		}
		p, dir := w, false
		switch {
		case prev == "-I" || prev == "-L" || prev == "-isystem" || prev == "-iquote":
			dir = true
		case len(w) > 2 && (strings.HasPrefix(w, "-I") || strings.HasPrefix(w, "-L")):
			p, dir = w[2:], true
		case strings.HasPrefix(w, "-"):
			_, v, ok := strings.Cut(w, "=")
			if !ok {
				continue
			}
			p = v
		}
		if strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") {
			p = path.Join(cwd, p)
		}
		if !path.IsAbs(p) {
			continue
		}
		if dir {
			addDir(b, r, path.Clean(p))
		} else {
			addFile(b, r, path.Clean(p))
		}
	}
}

// isRewriteFlag reports a flag whose value rewrites paths rather than naming
// files: -trimpath for Go's tools, the prefix maps for a C compiler.
func isRewriteFlag(w string) bool {
	return strings.HasPrefix(w, "-trimpath=") || strings.Contains(w, "-prefix-map=")
}

// addEmbedded records the files an embedcfg names, from its JSON.
func addEmbedded(b *block, r roots, cfg string) error {
	var c struct{ Files map[string]string }
	if err := json.Unmarshal([]byte(cfg), &c); err != nil {
		return err
	}
	for _, f := range c.Files {
		addFile(b, r, f)
	}
	return nil
}

// addDir records a directory under a root as an input, everything in it.
func addDir(b *block, r roots, p string) {
	if p == r.Src {
		b.srcFiles = appendUniq(b.srcFiles, "**")
	} else if rel, ok := strings.CutPrefix(p, r.Src+"/"); ok {
		b.srcFiles = appendUniq(b.srcFiles, rel+"/**")
	} else if rel, ok := strings.CutPrefix(p, r.Mod+"/"); ok {
		b.modFiles = appendUniq(b.modFiles, rel+"/**")
	}
}

// shellWords splits a plan line into the words a shell would: whitespace
// separates them, single quotes keep everything, and double quotes keep
// everything but a backslash escape.
func shellWords(line string) []string {
	// Most lines quote and escape nothing, and their words are what's
	// between the blanks.
	if !strings.ContainsAny(line, `'"\`) {
		return strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
	}
	var words []string
	var w strings.Builder
	inWord := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == ' ' || c == '\t':
			if inWord {
				words = append(words, w.String())
				w.Reset()
				inWord = false
			}
		case c == '\'':
			inWord = true
			for i++; i < len(line) && line[i] != '\''; i++ {
				w.WriteByte(line[i])
			}
		case c == '"':
			inWord = true
			for i++; i < len(line) && line[i] != '"'; i++ {
				if line[i] == '\\' && i+1 < len(line) {
					i++
				}
				w.WriteByte(line[i])
			}
		case c == '\\' && i+1 < len(line):
			inWord = true
			i++
			w.WriteByte(line[i])
		default:
			inWord = true
			w.WriteByte(c)
		}
	}
	if inWord {
		words = append(words, w.String())
	}
	return words
}

// addFile records an input file of the block, relative to its root.
func addFile(b *block, r roots, p string) {
	if rel, ok := strings.CutPrefix(p, r.Src+"/"); ok {
		b.srcFiles = appendUniq(b.srcFiles, rel)
	} else if rel, ok := strings.CutPrefix(p, r.Mod+"/"); ok {
		b.modFiles = appendUniq(b.modFiles, rel)
	}
}

func appendUniq(xs []string, x string) []string {
	for _, y := range xs {
		if y == x {
			return xs
		}
	}
	return append(xs, x)
}

// The -c a compile gets: a fixed value rather than the plan's, which is the
// planning machine's CPU count (and absent on one CPU), so a package's exec
// is the same on every engine; the compiler's output doesn't depend on it,
// and it uses 1 where its flags don't allow more. A package built in its
// own exec mostly compiles alone, as the big packages at the end of a build
// do, so it gets what go build passes on a 16-CPU machine. The standard
// library and dependencies build many at once, so each gets 4: in dagger's
// build, 16 there slowed them more than it sped their packages. A heavy one,
// with at least heavyWeight of Go source of its own, such as the runtime or
// a generated API client, gets 16 too: it is long, so its own compile holds
// up its dependents, and few compile at once.
const (
	soloCompileC = "16"
	depCompileC  = "4"
	heavyWeight  = 1 << 20
)

// startHeapMiB is the heap a compile grows to before it collects garbage at
// the normal rate (-d=gcstart, Go 1.26 and later; the compiler's own default
// is 128). In a cold build of dagger's CLI, 512 cut the compiles' CPU by
// about 7% while the largest compiles' peak memory barely moved: their live
// heaps are past 512 anyway. It's fixed, not scaled to the machine's memory,
// since it is part of every compile's script and so of its cache key.
const startHeapMiB = "512"

// gcStart is the -d=gcstart flag for a compile line whose toolchain has it,
// or nothing. It goes before the line's own flags, so a -d=gcstart in the
// call's -gcflags comes later and still wins.
func gcStart(l string) string {
	m := reGoVersion.FindStringSubmatch(l)
	if m == nil {
		return ""
	}
	if n, err := strconv.Atoi(m[1]); err != nil || n < 26 {
		return ""
	}
	return " -d=gcstart=" + startHeapMiB
}

// compileC is the -c of a package's compiles: outside is whether it is the
// standard library's or a dependency's, weight its weight in the plan.
func compileC(outside bool, weight int64) string {
	if outside && weight < heavyWeight {
		return depCompileC
	}
	return soloCompileC
}

// gopack is the shell function a script packs object files with, in place of
// "go tool pack r", which would build the pack tool from source in every
// fresh container. It appends what the go command appends (cmd/go's
// packInternal): each file behind a header of its name, cut to 16 bytes, a
// zero time and owner, mode 644 and its size, padded to an even length.
// keepSyso is for a toolchain whose cut keeps a .syso suffix, by which its
// linker knows an object it didn't compile. The C locale makes every shell
// count the name's bytes. Being part of the script, it adds no input to a
// package's cache key, as a tool would.
func gopack(keepSyso bool) string {
	syso := ""
	if keepSyso {
		syso = "case $m in *.syso) [ ${#m} -le 16 ] || m=$(printf %.11s \"$m\").syso ;; esac\n"
	}
	return "gopack() (\n" +
		"export LC_ALL=C\n" +
		"a=$1; shift\n" +
		"for f; do\n" +
		"m=${f##*/}\n" +
		syso +
		"n=$(wc -c <\"$f\")\n" +
		"printf '%-16.16s%-12d%-6d%-6d%-8s%-10d`\\n' \"$m\" 0 0 0 644 \"$n\" >>\"$a\"\n" +
		"cat \"$f\" >>\"$a\"\n" +
		"if [ $((n % 2)) = 1 ]; then printf '\\0' >>\"$a\"; fi\n" +
		"done\n" +
		")\n"
}

// cutsSysoSuffix reports whether the toolchain of a compile line cuts a long
// name to 16 bytes even when it ends in .syso, as Go did before 1.26.11 and
// 1.27.4. A line that names no release is taken for a newer one.
func cutsSysoSuffix(compile string) bool {
	m := reGoVersion.FindStringSubmatch(compile)
	if m == nil {
		return false
	}
	minor, _ := strconv.Atoi(m[1])
	patch, _ := strconv.Atoi(m[2])
	return minor < 26 || minor == 26 && patch < 11 || minor == 27 && patch < 4
}

// packStep is a plan line that packs, with the pack step the go command does
// in-process run by the script's gopack instead. Before Go 1.25 the plan runs
// the toolchain's own pack, which stays.
func packStep(l string) (_ string, byGopack bool) {
	if args, ok := strings.CutPrefix(l, "go tool pack r "); ok {
		return "gopack " + args, true
	}
	return l, false
}

// script renders a block as one shell script for its exec. A dependency's
// archive is read from /work/lib. Archives get no Go build ID: the plan's are
// temporary, and leaving them out lets early cutoff compare archives by
// their bytes. The link gets one made from what it reads (gohdr linkid).
//
// A package that splits (splits) compiles its export data, all its
// importers' compiles read, to its output and its object code, which only a
// link reads, to linkOutput, where its pack steps add assembly and C
// objects too. The link reads its dependencies' object code from
// /work/linklib.
func (b *block) script(blocks map[string]*block, conc string) string {
	dirs := []string{"/work/" + b.name}
	var body strings.Builder
	var heredoc []string
	heredocTarget := ""
	linkCfg := false
	toolDir, packs, cutSyso := false, false, false
	needed := cdNeeded(b.lines)
	for i, l := range b.lines {
		// The link's import config names the archives it reads.
		if m := reHeredoc.FindStringSubmatch(l); m != nil {
			linkCfg = strings.HasSuffix(m[1], "/importcfg.link")
		} else if l == "EOF" {
			linkCfg = false
		}
		// A cgo package's C compiles name its files by bare names in its
		// directory, so it keeps every change the plan prints to it; any
		// other change stays only when needed, as elsewhere, such as the
		// one carried in from the previous step or one back to the build's
		// directory, so it doesn't tie the step to the project.
		if isCd(l) && !needed[i] && (!b.cgo || !cdTo(l, b.dir)) {
			continue
		}
		// The tools run from the plan's toolchain's tool directory for the
		// machine the exec runs on, which the exec asks that toolchain for:
		// the plan names the machine that made the plan, and a script that
		// names no machine is the same, and finds the same package build,
		// on every machine.
		toolAt := -1
		if heredocTarget == "" {
			if dir := planToolDir(l); dir != nil {
				l = l[:dir[0]] + "/pkg/tool/$gohost/" + l[dir[1]:]
				toolDir = true
				toolAt = dir[0]
			}
		}
		link := b.isLink && i == b.linkAt-1
		if !link && strings.Contains(l, "-buildid") {
			l = reBuildID.ReplaceAllString(l, "")
		}
		// The go command leaves -c out when it would be 1, so the value is
		// put in one place on every compile rather than replaced.
		const compile = "/pkg/tool/$gohost/compile "
		if toolAt >= 0 && strings.HasPrefix(l[toolAt:], compile) {
			cutSyso = cutsSysoSuffix(l)
			l = l[:toolAt] + reConc.ReplaceAllString(l[toolAt:], "")
			flags := " -c=" + conc + gcStart(l) + " "
			if b.splits() {
				flags += "-linkobj /work/" + b.name + "/" + b.linkOutput() + " "
			}
			l = l[:toolAt+len(compile)-1] + flags + l[toolAt+len(compile):]
		}
		l, byGopack := packStep(l)
		packs = packs || byGopack
		pack := byGopack || strings.Contains(l, "/pack r ")
		l = reDepArchive.ReplaceAllStringFunc(l, func(s string) string {
			id := reDepArchive.FindStringSubmatch(s)[1]
			dep := blocks[id]
			// A package's own archive, even in the exec that links it, where
			// output is the binary.
			switch {
			case id == b.id && pack && b.splits():
				return "/work/" + dep.name + "/" + dep.linkOutput()
			case id == b.id:
				return "/work/" + dep.name + "/" + dep.name + ".a"
			case linkCfg:
				return "/work/linklib/" + dep.linkOutput()
			}
			return "/work/lib/" + dep.output()
		})
		l = reWorkRef.ReplaceAllStringFunc(l, func(s string) string {
			return "/work/" + blocks[strings.TrimPrefix(s, "$WORK/")].name
		})
		// What's left is $WORK itself, as in cgo's "cd $WORK".
		l = strings.ReplaceAll(l, "$WORK", "/work")
		if link {
			l = quoteLinkerValues(l)
		}
		// The link's build ID, from which the linker also makes the
		// binary's GNU build ID, is made in the exec from what the link
		// reads, as go build makes it: the plan's is made from headers, so
		// it would stay the same across edits inside function bodies. A
		// -buildid in the call's -ldflags comes later and still wins.
		if loc := reLinkBuildID.FindStringIndex(l); link && loc != nil {
			if m := reImportcfg.FindStringSubmatch(l); m != nil {
				sum := sha256.Sum256([]byte(l[:loc[0]] + l[loc[1]:]))
				body.WriteString("id=$(" + hdrBin + " linkid " + m[1] + " " + hex.EncodeToString(sum[:8]) + ")\n")
				l = l[:loc[0]] + " -buildid=$id" + l[loc[1]:]
			}
		}
		if heredocTarget != "" {
			if l == "EOF" {
				body.WriteString("printf '%s\\n'")
				for _, h := range heredoc {
					body.WriteString(" " + shQuote(h))
				}
				body.WriteString(" > " + heredocTarget + "\n")
				heredoc, heredocTarget = nil, ""
				continue
			}
			heredoc = append(heredoc, l)
			continue
		}
		if m := reHeredoc.FindStringSubmatch(l); m != nil {
			heredocTarget = m[1]
			continue
		}
		if m := reMkdirLine.FindStringSubmatch(l); m != nil {
			dirs = append(dirs, m[1])
			if m[2] != "" {
				body.WriteString(m[2] + "\n")
			}
			continue
		}
		body.WriteString(l + "\n")
	}
	prelude := ""
	if toolDir {
		// The machine's, which any toolchain reports, without switching.
		prelude = "gohost=$(GOTOOLCHAIN=local go env GOHOSTOS GOHOSTARCH | paste -sd_ -)\n"
	}
	if packs {
		prelude += gopack(!cutSyso)
	}
	return "set -e\n# " + b.importPath + "\n" + prelude + "mkdir -p " + strings.Join(dirs, " ") + "\n" + body.String()
}

// planToolDir finds the host directory of a Go tool in the command's
// executable position. A module's own pkg/tool path in an argument or cd
// is not a tool, even if its last component happens to be a tool's name.
func planToolDir(line string) []int {
	if isCd(line) {
		return nil
	}
	words := shellWords(line)
	i := 0
	for i < len(words) && reEnv.MatchString(words[i]) {
		i++
	}
	if i == len(words) {
		return nil
	}
	tool := words[i]
	if !reToolDir.MatchString(tool) {
		// -toolexec can prefix the Go tool with a wrapper and its flags.
		if !strings.HasPrefix(tool, "/") && !strings.HasPrefix(tool, "./") {
			return nil
		}
		tool = ""
		for i++; i < len(words); i++ {
			// Module sources can contain pkg/tool too, including a directory
			// named like the host and a file named like a Go tool.
			if reToolDir.MatchString(words[i]) && !strings.Contains(words[i], "/pkg/mod/") {
				tool = words[i]
				break
			}
			if !strings.HasPrefix(words[i], "-") {
				return nil
			}
		}
	}
	if tool == "" || strings.Contains(tool, "/pkg/mod/") {
		return nil
	}
	dir := reToolDir.FindStringIndex(tool)
	// Match the selected shell word, not an earlier environment assignment
	// containing the same path. Include one byte of the directory so the
	// prefix counts the word even when the tool path starts at column zero.
	for _, raw := range reToolDir.FindAllStringIndex(line, -1) {
		if line[raw[0]:raw[1]] == tool[dir[0]:dir[1]] && len(shellWords(line[:raw[0]+1])) == i+1 {
			return raw
		}
	}
	return nil
}

// isCd reports whether a plan line changes directory: the go command's own
// "cd", or the "mkdir -p DIR && cd DIR" parsePlan starts each block with.
func isCd(l string) bool {
	return strings.HasPrefix(l, "cd ") || (strings.HasPrefix(l, "mkdir -p ") && strings.Contains(l, " && cd "))
}

// cdTo reports whether a plan line is the go command's own change to dir.
func cdTo(l, dir string) bool {
	w := shellWords(l)
	return len(w) == 2 && w[0] == "cd" && w[1] == dir
}

// cdNeeded reports, by line index, which directory changes matter: the
// plan's own changes into the work directory, where the go command runs
// tools on bare names (a plugin's or c-shared library's link writes
// "-o a.out.so" there), and which every project's exec has at the same
// /work path; and those a later line uses through a relative path before
// the next change. The others are left out, so a package's exec doesn't
// carry the directory the build happened to be in (the project's mount
// path, or the previous package's directory) and two projects can share it.
func cdNeeded(lines []string) map[int]bool {
	needed := map[int]bool{}
	last := -1
	for i, l := range lines {
		switch {
		case l == "cd $WORK" || strings.HasPrefix(l, "cd $WORK/"):
			needed[i] = true
			last = -1
		case isCd(l):
			last = i
		case last >= 0 && usesDir(l):
			needed[last] = true
			last = -1
		}
	}
	return needed
}

// usesDir reports whether a plan line names a path relative to the
// directory it runs in: "./x" or "../x", or a relative -o output.
func usesDir(l string) bool {
	// Each case needs "./" or "-o" in the line, which most lines, such as
	// an import config's, have neither of.
	if strings.Contains(l, "./") && reRelFile.MatchString(l) {
		return true
	}
	if !strings.Contains(l, "../") && !strings.Contains(l, "-o") {
		return false
	}
	words := shellWords(l)
	for i, w := range words {
		if strings.HasPrefix(w, "../") {
			return true
		}
		if i > 0 && words[i-1] == "-o" && !path.IsAbs(w) && !strings.HasPrefix(w, "$WORK") {
			return true
		}
	}
	return false
}

// ccInfo is what the plan exec learns for the C compiler flags go build -n
// leaves out (gohdr cc).
type ccInfo struct {
	// probes holds the answer to each probe, by compiler and flag.
	probes map[[2]string]bool
	// modRoots maps a cgo package's directory to its module's root.
	modRoots map[string]string
	// goos is the target's GOOS.
	goos string
}

func parseCC(out string) ccInfo {
	cc := ccInfo{probes: map[[2]string]bool{}, modRoots: map[string]string{}}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		switch {
		case len(f) == 4 && f[0] == "probe":
			cc.probes[[2]string{f[1], f[2]}] = f[3] == "yes"
		case len(f) == 3 && f[0] == "modroot":
			cc.modRoots[f[1]] = f[2]
		case len(f) == 2 && f[0] == "goos":
			cc.goos = f[1]
		}
	}
	return cc
}

// addCFlags puts back into a cgo package's C compiler commands the flags the
// go command adds when a probe of the compiler says they work, which go
// build -n answers no without asking. As in Go 1.24 to 1.26: around
// -fmessage-length=0, those of every compiler command (compilerCmd), which
// map the package's work directory to /tmp/go-build in debug information
// and leave the command out of it; and before a C compile's output, those
// of a compile (ccompile), which map the package's sources and seed the
// compiler.
func (b *block) addCFlags(cc ccInfo) {
	if !b.cgo {
		return
	}
	var compile []string
	for _, l := range b.lines {
		if reCompile.MatchString(l) {
			compile = shellWords(l)
			break
		}
	}
	from, to := b.sourceMap(cc, compile)
	seed := ""
	for i, w := range compile {
		if w == "-buildid" && i+1 < len(compile) {
			seed, _, _ = strings.Cut(compile[i+1], "/")
		}
	}
	const msgLen = " -fmessage-length=0"
	for i, l := range b.lines {
		at := strings.Index(l, msgLen)
		if at < 0 {
			continue
		}
		words := shellWords(l[:at])
		k := 0
		for k < len(words) && reEnv.MatchString(words[k]) {
			k++
		}
		if k == len(words) {
			continue
		}
		works := func(flag string) bool { return cc.probes[[2]string{words[k], flag}] }
		var before, after, end []string
		for _, f := range []string{"-fno-caret-diagnostics", "-Qunused-arguments", "-Wl,--no-gc-sections"} {
			if works(f) {
				before = append(before, f)
			}
		}
		mapFlag := ""
		if works("-fdebug-prefix-map=a=b") {
			mapFlag = "-fdebug-prefix-map"
			if works("-ffile-prefix-map=a=b") {
				mapFlag = "-ffile-prefix-map"
			}
			after = append(after, mapFlag+"=$WORK/"+b.id+"=/tmp/go-build")
		}
		if works("-gno-record-gcc-switches") {
			after = append(after, "-gno-record-gcc-switches")
		}
		l = l[:at] + flagList(before) + msgLen + flagList(after) + l[at+len(msgLen):]
		if loc := reCOut.FindStringIndex(l); loc != nil {
			if mapFlag != "" && from != "" {
				end = append(end, quoteArg(mapFlag+"="+from+"="+to))
			}
			if seed != "" && works("-frandom-seed=1") {
				end = append(end, "-frandom-seed="+seed)
			}
			l = l[:loc[0]] + flagList(end) + l[loc[0]:]
		}
		b.lines[i] = l
	}
}

// sourceMap is the rewrite of a cgo package's sources in its C compiles'
// debug information, from the package's Go compile: GOROOT for the
// standard library, and with -trimpath, the module's root (its vendor
// directory when vendored) to its path and version, both as the Go
// compile's rewrite of the package's directory has them. Each goes under
// /_, or \\_\_ for a Windows target.
func (b *block) sourceMap(cc ccInfo, compile []string) (from, to string) {
	under := "/_/"
	if cc.goos == "windows" {
		under = `\\_\_/`
	}
	if slices.Contains(compile, "-std") {
		if root, ok := strings.CutSuffix(b.dir, "/src/"+b.importPath); ok {
			return root, under + "GOROOT"
		}
		return "", ""
	}
	// -trimpath rewrites the package's directory in the Go compile.
	rewrite := ""
	for i, w := range compile {
		if w == "-trimpath" && i+1 < len(compile) {
			for _, r := range strings.Split(compile[i+1], ";") {
				if f, t, ok := strings.Cut(r, "=>"); ok && f == b.dir {
					rewrite = t
				}
			}
		}
	}
	switch {
	case rewrite == "":
		return "", ""
	case strings.HasSuffix(b.dir, "/vendor/"+b.importPath):
		return strings.TrimSuffix(b.dir, "/"+b.importPath), under + "vendor"
	case strings.Contains(rewrite, "@"):
		// path@version, then the package's directory in the module.
		mod, sub := rewrite, ""
		if i := strings.Index(rewrite, "@"); strings.Contains(rewrite[i:], "/") {
			j := i + strings.Index(rewrite[i:], "/")
			mod, sub = rewrite[:j], rewrite[j:]
		}
		if root, ok := strings.CutSuffix(b.dir, sub); ok {
			return root, under + mod
		}
	default:
		// The import path: the module's path (from whichever go.mod the
		// build reads, -modfile's included), then the package's directory
		// under the module's root.
		root, ok := cc.modRoots[b.dir]
		if !ok {
			break
		}
		sub, ok := strings.CutPrefix(b.dir, root)
		if !ok {
			break
		}
		if mod, ok := strings.CutSuffix(rewrite, sub); ok && mod != "" {
			return root, under + mod
		}
	}
	return "", ""
}

func flagList(flags []string) string {
	if len(flags) == 0 {
		return ""
	}
	return " " + strings.Join(flags, " ")
}

// The go command's joinUnambiguously prints each argument either bare or
// as a Go double-quoted string. It does not quote all shell metacharacters.
var rePlanArg = regexp.MustCompile(`"(?:\\.|[^"\\])*"|[^ \t]+`)

// omitDebug builds the test binaries' main packages, the blocks named by
// links, as go test does when it only runs the binary: compiled with
// -dwarf=false and linked with -s -w. The flags go ahead of the call's and
// GOFLAGS' -gcflags and -ldflags, as go test's do, so those still win.
// Package runtime's tests read their binary's symbols, so go test keeps them
// for it (cmd/go/internal/test).
func omitDebug(blocks map[string]*block, links []string) {
	for _, id := range links {
		b := blocks[id]
		if b.importPath == "runtime.test" {
			continue
		}
		for i, l := range b.lines[:b.linkAt-1] {
			b.lines[i] = reCompile.ReplaceAllString(l, "${1} -dwarf=false ")
		}
		l := b.lines[b.linkAt-1]
		if loc := reImportcfg.FindStringIndex(l); loc != nil {
			b.lines[b.linkAt-1] = l[:loc[1]] + " -s -w" + l[loc[1]:]
		}
	}
}

// quoteLinkerValues makes -X definitions literal shell arguments. Preserve
// the rest of the command: it includes the script's own $gohost expansion,
// and its build ID is replaced with $id after this step.
func quoteLinkerValues(line string) string {
	var out strings.Builder
	last := 0
	valueNext := false
	for _, loc := range rePlanArg.FindAllStringIndex(line, -1) {
		word := line[loc[0]:loc[1]]
		if strings.HasPrefix(word, `"`) {
			decoded, err := strconv.Unquote(word)
			if err == nil {
				word = decoded
			}
		}
		value := valueNext || strings.HasPrefix(word, "-X=")
		valueNext = !valueNext && word == "-X"
		if value {
			out.WriteString(line[last:loc[0]])
			out.WriteString(quoteArg(word))
			last = loc[1]
		}
	}
	out.WriteString(line[last:])
	return out.String()
}

// quoteArg quotes a word for the shell when it needs it.
func quoteArg(s string) string {
	if strings.ContainsAny(s, " \t\n'\"\\$`;&|<>()*?[]#~") {
		return shQuote(s)
	}
	return s
}

// mkdirsNewBlock reports whether the first of lines that isn't blank makes
// the work directory of a block not in blocks yet.
func mkdirsNewBlock(lines []string, blocks map[string]*block) bool {
	for _, l := range lines {
		if l == "" {
			continue
		}
		m := mkdirStep(l)
		if m == nil {
			return false
		}
		_, ok := blocks[m[1]]
		return !ok
	}
	return false
}

// linkLine is the plan's link command, or "" for a block that doesn't link.
func (b *block) linkLine() string {
	if !b.isLink || b.linkAt == 0 {
		return ""
	}
	return b.lines[b.linkAt-1]
}

// cgoOutputs are the Go files cgo writes that a cgo package's compile reads,
// by their names in its work directory, in the compile's order.
func (b *block) cgoOutputs() []string {
	var out []string
	for _, l := range b.lines {
		if !reCompile.MatchString(l) {
			continue
		}
		for _, w := range shellWords(l) {
			if f, ok := strings.CutPrefix(w, "$WORK/"+b.id+"/"); ok && strings.HasSuffix(f, ".go") {
				out = append(out, f)
			}
		}
	}
	return out
}

func shJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shQuote(a)
	}
	return strings.Join(quoted, " ")
}

// cgoHeader is the C header cgo writes for a package's exported functions.
const cgoHeader = "_cgo_install.h"

// exportsHeader reports a c-archive or c-shared build whose cgo step is
// asked for the header of its exported functions, which go build installs
// next to the library. cgo writes it only for a package that exports one.
func (b *block) exportsHeader() bool {
	link := b.linkLine()
	if !strings.Contains(link, "-buildmode=c-archive") && !strings.Contains(link, "-buildmode=c-shared") {
		return false
	}
	for _, l := range b.lines {
		if strings.Contains(l, "-exportheader=$WORK/"+b.id+"/"+cgoHeader) {
			return true
		}
	}
	return false
}

// output is the file a block's exec produces, under /work/<name>: for a
// package, the archive its importers' compiles read.
func (b *block) output() string {
	switch {
	case b.isLink:
		return b.out
	case b.isProfile:
		return "pgo.preprofile"
	}
	return b.name + ".a"
}

// compileDeps are the dependencies a block reads outside its link's import
// config: for the main package that links, those its own compile imports.
func (b *block) compileDeps() []string {
	seen := map[string]bool{}
	var deps []string
	linkCfg := false
	for i, l := range b.lines {
		if m := reHeredoc.FindStringSubmatch(l); m != nil {
			linkCfg = strings.HasSuffix(m[1], "/importcfg.link")
			continue
		}
		if l == "EOF" {
			linkCfg = false
			continue
		}
		if linkCfg || i == b.linkAt-1 {
			continue
		}
		for _, m := range reDepArchive.FindAllStringSubmatch(l, -1) {
			if m[1] != b.id && !seen[m[1]] {
				seen[m[1]] = true
				deps = append(deps, m[1])
			}
		}
	}
	sort.Strings(deps)
	return deps
}

// splits reports whether a package's compile writes its export data and its
// object code to two archives, output and linkOutput, as gc's -linkobj does:
// an edit that changes only object code, such as a line number, then leaves
// its importers' compiles cached. A main package that links in its own exec,
// and a gccgo compile, which has no such flag, write one archive.
func (b *block) splits() bool {
	if b.isLink || b.isProfile {
		return false
	}
	for _, l := range b.lines {
		if reCompile.MatchString(l) {
			return true
		}
	}
	return false
}

// linkOutput is the archive of a package's object code under /work/<name>,
// which the link reads: output, unless the package splits.
func (b *block) linkOutput() string {
	if b.splits() {
		return b.name + ".link.a"
	}
	return b.output()
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// rePosition is a go command message about a position in a Go file:
// "file.go:line:col: message".
var rePosition = regexp.MustCompile(`^(.+\.go):(\d+):(\d+)(:.*)$`)

// sourcePosition is the position in src of line and col in its header, as
// the scan's header pack holds it (goHeader, in go-includes): the source up
// to the end of its imports, then each go:embed line after them, trimmed,
// one per line, then a line that ends the header. It reports false for a
// line past the header's go:embed lines.
func sourcePosition(src []byte, line, col int) (int, int, bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ImportsOnly|parser.ParseComments|parser.SkipObjectResolution)
	if err != nil || f == nil {
		// A file that does not parse is in the pack whole.
		return line, col, true
	}
	end := f.Name.End()
	for _, d := range f.Decls {
		if d.End() > end {
			end = d.End()
		}
	}
	off := min(fset.Position(end).Offset, len(src))
	shared := bytes.Count(src[:off], []byte("\n")) + 1
	if line <= shared {
		return line, col, true
	}
	k := line - shared
	for i, l := range strings.Split(string(src[off:]), "\n") {
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(t, "//go:embed") {
			continue
		}
		if k--; k == 0 {
			return shared + i, col + strings.Index(l, t), true
		}
	}
	return line, col, false
}
