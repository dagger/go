package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/mod/modfile"
)

// runAll computes includes for every module in one local pass over a mounted
// workspace snapshot (default: the current directory), writing one file of
// include patterns per module. All reads are os.ReadFile.
func runAll(cliArgs []string) error {
	flags := flag.NewFlagSet("go-includes", flag.ExitOnError)
	test := flags.Bool("test", false, "collect test directives and follow //go:test:include")
	generate := flags.Bool("generate", false, "collect generator directives and follow //go:generate:include and go:generate go -C modules")
	root := flags.String("root", ".", "workspace root to scan")
	outputDir := flags.String("output-dir", "", "directory to write one file of include patterns per module to")
	goflags := flags.String("goflags", "", "GOFLAGS go test runs with, for the build tags discovery lists tests for")
	goVersion := flags.String("go-version", "", "Go toolchain go test runs with, when not each module's go.mod version")
	cgo := flags.Bool("cgo", false, "whether go test builds with cgo")
	headersOnly := flags.Bool("headers-only", false, "write only the header pack, of the tree at root")
	configs := flags.String("configs", "", "write only the patterns of this tree's Dagger configs that a test whose source is the tree at root can read")
	if err := flags.Parse(cliArgs); err != nil {
		return err
	}
	if *outputDir == "" {
		return fmt.Errorf("--output-dir is required")
	}
	if *configs != "" {
		return writeConfigPatterns(*root, *configs, *outputDir)
	}

	index, err := indexLocal(*root)
	if err != nil {
		return err
	}
	if *headersOnly {
		if err := os.MkdirAll(*outputDir, 0o755); err != nil {
			return err
		}
		return index.writeHeaderPack(filepath.Join(*outputDir, headerPackFile))
	}
	if index.testConfig, err = newTestConfig(*goflags, *goVersion, *cgo); err != nil {
		return err
	}
	return index.writeAllDir(*outputDir, *test, *generate)
}

// moduleIncludeFile returns the per-module output filename for a module root.
// The ".inc" suffix keeps a module's file distinct from a nested module's
// subdirectory (e.g. "sdk/go.inc" never collides with the "sdk/go/" tree).
func moduleIncludeFile(moduleRoot string) string {
	return moduleOutputFile(moduleRoot, ".inc")
}

// moduleTestDirectoriesFile returns the per-module test-directory output file.
func moduleTestDirectoriesFile(moduleRoot string) string {
	return moduleOutputFile(moduleRoot, ".testdirs")
}

func moduleOutputFile(moduleRoot, suffix string) string {
	name := moduleRoot
	if moduleRoot == "." {
		name = "_root_"
	}
	return filepath.FromSlash(name) + suffix
}

// writeAllDir writes one file of include patterns per module, so each consumer
// reads only its own slice instead of re-scanning a combined blob.
//
// A module whose inputs cannot be computed -- an unreadable go.mod, a Go file
// whose imports will not parse -- records the reason in its own .err file,
// and the scan carries on to the next module. One scan serves every tool in
// the workspace, so failing the whole pass here would let a single bad module
// stop every other module's checks. The tools read the reason back and raise
// it only when something actually asks for that module's sources.
func (index *localIndex) writeAllDir(dir string, test, generate bool) error {
	if err := writeModuleOutput(dir, "_modules_", linesWithTrailer(index.goModules())); err != nil {
		return err
	}
	if err := index.writeHeaderPack(filepath.Join(dir, headerPackFile)); err != nil {
		return err
	}
	if err := index.writeDiscovery(dir); err != nil {
		return err
	}
	for _, moduleRoot := range index.moduleRoots {
		scan := index.scanModule(moduleRoot, test, generate)
		files := map[string]string{
			moduleOutputFile(moduleRoot, ".err"):       scan.failure,
			moduleOutputFile(moduleRoot, ".goversion"): index.goVersion(moduleRoot),
			moduleIncludeFile(moduleRoot):              linesWithTrailer(scan.includes),
			moduleTestDirectoriesFile(moduleRoot):      linesWithTrailer(scan.testDirs),
		}
		if generate {
			files[moduleOutputFile(moduleRoot, ".generatedirs")] = strings.Join(scan.generateDirs, "\n")
		}
		// Only directories with directives appear in the index.
		for suffix, envs := range map[string]environments{
			".testenv.json":     scan.testEnvs,
			".generateenv.json": scan.generateEnvs,
		} {
			if envs == nil {
				continue
			}
			data, err := json.Marshal(envs)
			if err != nil {
				return err
			}
			files[moduleOutputFile(moduleRoot, suffix)] = string(data)
		}
		for name, contents := range files {
			if err := writeModuleOutput(dir, name, contents); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeModuleOutput(dir, name, contents string) error {
	outPath := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, []byte(contents), 0o644)
}

// goModules returns the discovered roots that are Go modules a tool can work
// on, in the order they were found.
//
// A directory holding a go.mod is not automatically one. The file may not
// parse, or may hold no module line, in which case no Go command will accept
// it; or the module may hold no Go files at all, in which case there is
// nothing for a tool to test, lint or generate. Handing either to a tool
// produces a failure about the tool rather than about the directory --
// golangci-lint reports an error on a module with no packages -- so discovery
// leaves them out and callers never see them.
func (index *localIndex) goModules() []string {
	modules := make([]string, 0, len(index.moduleRoots))
	for _, moduleRoot := range index.moduleRoots {
		if index.moduleSkipReason(moduleRoot) == "" {
			modules = append(modules, moduleRoot)
		}
	}
	return modules
}

func (index *localIndex) goVersion(moduleRoot string) string {
	goMod, err := index.goMod(moduleRoot)
	if err != nil || goMod.Go == nil {
		return ""
	}
	return goMod.Go.Version
}

// moduleSkipReason says why a directory holding a go.mod is not a Go module a
// tool can work on, or "" when it is one.
func (index *localIndex) moduleSkipReason(moduleRoot string) string {
	if _, err := index.goMod(moduleRoot); err != nil {
		return err.Error()
	}
	if len(index.packageFiles(moduleRoot)) == 0 {
		return path.Join(moduleRoot, "go.mod") + ": module holds no Go files"
	}
	return ""
}

// goMod returns a module root's go.mod, read and parsed the first time it is
// asked for: every module's go.mod is read for discovery, its Go version and
// its local replaces, and a module that many others replace into, such as a
// repository's root, is read for each of them.
func (index *localIndex) goMod(moduleRoot string) (*modfile.File, error) {
	if p, ok := index.goMods[moduleRoot]; ok {
		return p.file, p.err
	}
	goModPath := path.Join(moduleRoot, "go.mod")
	data, err := os.ReadFile(filepath.Join(index.root, filepath.FromSlash(goModPath)))
	var file *modfile.File
	if err == nil {
		file, err = parseGoMod(goModPath, data)
	}
	if index.goMods == nil {
		index.goMods = map[string]parsedGoMod{}
	}
	index.goMods[moduleRoot] = parsedGoMod{file, err}
	return file, err
}

// packageFiles returns the module's Go files that Go itself would look at.
func (index *localIndex) packageFiles(moduleRoot string) []string {
	var files []string
	for _, file := range index.goFilesByModule[moduleRoot] {
		if goIgnores(moduleRelative(moduleRoot, file)) {
			continue
		}
		files = append(files, file)
	}
	return files
}

// goIgnores reports whether Go skips a module-relative path when it looks for
// packages. The rules are Go's: a testdata directory, and any name starting
// with "." or "_", hold no packages. Wildcards also exclude packages below
// vendor/, while a directory named vendor containing its own Go files is valid.
func goIgnores(rel string) bool {
	segments := strings.Split(rel, "/")
	for i, segment := range segments {
		if segment == "testdata" || strings.HasPrefix(segment, ".") || strings.HasPrefix(segment, "_") {
			return true
		}
		if segment == "vendor" && i+2 < len(segments) {
			return true
		}
	}
	return false
}

// moduleRelative re-roots a workspace-relative path at its module, because
// Go's ignore rules apply below the module root: a module that itself lives
// under a testdata directory still holds packages.
func moduleRelative(moduleRoot, file string) string {
	if moduleRoot == "." {
		return file
	}
	return strings.TrimPrefix(file, moduleRoot+"/")
}

// linesWithTrailer joins lines, keeping the trailing newline an empty list
// does not get.
func linesWithTrailer(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// moduleScan is one module's slice of the workspace scan, or the reason there
// is none.
type moduleScan struct {
	includes               []string
	testDirs               []string
	generateDirs           []string
	testEnvs, generateEnvs environments
	failure                string
}

// scanModule computes one module's inputs, returning the failure as data
// rather than an error so that the modules after it are still scanned.
func (index *localIndex) scanModule(moduleRoot string, test, generate bool) moduleScan {
	includes, err := index.includesFor(moduleRoot, test, generate)
	if err != nil {
		return moduleScan{failure: err.Error() + "\n"}
	}
	scan := moduleScan{includes: includes, testDirs: index.testDirectoriesFor(moduleRoot)}
	// Use the directives cached by includesFor, without following its
	// imports. A dependency module cannot set the caller's environment.
	directives, err := index.directives(moduleRoot)
	if err != nil {
		return moduleScan{failure: err.Error() + "\n"}
	}
	if test {
		scan.testEnvs = executionEnvs(directives, "test")
	}
	if generate {
		scan.generateDirs, err = index.generateDirectoriesFor(moduleRoot)
		if err != nil {
			return moduleScan{failure: err.Error() + "\n"}
		}
		scan.generateEnvs = executionEnvs(directives, "generate")
		// Report a deterministic error if several directories have invalid directives.
		for _, dir := range slices.Sorted(maps.Keys(scan.generateEnvs)) {
			if failure := scan.generateEnvs[dir].Failure; failure != "" {
				return moduleScan{failure: failure + "\n"}
			}
		}
	}
	return scan
}

// localIndex holds a workspace snapshot indexed for local include computation.
type localIndex struct {
	root            string
	moduleRoots     []string
	moduleSet       map[string]bool
	goFilesByModule map[string][]string
	// goDirFilesByModule holds each module's other files in a directory
	// named like a Go file, such as templates/_dagger.gen.go/defs.go.tmpl.
	goDirFilesByModule map[string][]string
	// goLinksByModule holds each module's Go files that are symlinks, which
	// the go command opens as the files they lead to.
	goLinksByModule map[string][]string
	// parsed holds each module's directives once read: a module that several
	// others reach through local replaces is parsed once, not once for each.
	parsed map[string]parsedDirectives
	// testConfig is how go test builds the tests discovery lists.
	testConfig testConfig
	// goMods holds each module's go.mod once read, for the same reason.
	goMods map[string]parsedGoMod
	// goFiles holds what the scan needs of each Go file, keyed by
	// workspace-relative path; goFileFacts fills it on first use.
	goFiles map[string]*goFileFacts
	// works holds the go.work each directory holds, once read; workImported
	// what the modules reached import of the modules of their go.work, by
	// go.work directory and module.
	works        map[string]parsedWork
	workImported map[string][]string
	// pkgDirs holds the directories of each module that hold package files.
	pkgDirs map[string]map[string]bool
}

type parsedDirectives struct {
	directives []goDirective
	err        error
}

type parsedGoMod struct {
	file *modfile.File
	err  error
}

// goFileFacts is everything the scan needs of one Go file. Each file is read
// once, and parsed up to the end of its imports once, for the header pack,
// discovery and directives alike.
type goFileFacts struct {
	// readErr is why the file could not be read; nothing else is set then.
	readErr error
	// directives are the file's directive comments, or parseErr why it does
	// not parse up to the end of its imports.
	directives []goDirective
	parseErr   error
	// imports are the import paths the file names, in file order.
	imports []string
	// header is the file's entry in the header pack, with its mode, or
	// headerErr why it has none.
	header     []byte
	headerMode fs.FileMode
	headerErr  error
	// kinds and tests are what the file marks its directory as in discovery.
	kinds string
	tests []string
	// toolchain is which of the toolchain's own build tags the file's build
	// constraints name.
	toolchain toolchainTags
	// generates reports a go:generate command line, as go generate reads one.
	generates bool
}

// goFileFacts returns what the scan needs of every Go file of every module.
// The first call reads and parses them all at once, spread over the CPUs: one
// pass over the whole workspace keeps every CPU busy, where a pass per module
// would leave most of them idle on each of its many small modules.
func (index *localIndex) goFileFacts() map[string]*goFileFacts {
	if index.goFiles != nil {
		return index.goFiles
	}
	var files []string
	for _, root := range index.moduleRoots {
		files = append(files, index.goFilesByModule[root]...)
	}
	facts := make([]*goFileFacts, len(files))
	forEach(len(files), func(i int) {
		facts[i] = readGoFile(filepath.Join(index.root, filepath.FromSlash(files[i])), files[i])
	})
	index.goFiles = make(map[string]*goFileFacts, len(files))
	for i, file := range files {
		index.goFiles[file] = facts[i]
	}
	return index.goFiles
}

// readGoFile reads one Go file, at full path full and workspace-relative path
// rel.
func readGoFile(full, rel string) *goFileFacts {
	facts := &goFileFacts{headerMode: 0o644}
	// A symlinked test file is in the header pack only for a //go:embed, and
	// stays one, its target as its data, so the embed fails as go decides.
	symlink := false
	if strings.HasSuffix(rel, "_test.go") {
		if fi, err := os.Lstat(full); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			symlink = true
			target, err := os.Readlink(full)
			facts.header, facts.headerMode, facts.headerErr = []byte(target), fs.ModeSymlink|0o777, err
		}
	}
	data, err := os.ReadFile(full)
	if err != nil {
		facts.readErr = err
		if !symlink {
			facts.headerErr = err
		}
		return facts
	}

	// Only up to the end of the imports, as go/build reads a file: a syntax
	// error after them is the compiler's to report, and the rest of the file
	// is only searched, for directives and discovery's lines.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, data, parser.ImportsOnly|parser.SkipObjectResolution)
	if err != nil {
		facts.parseErr = err
	} else {
		facts.directives = directivesIn(rel, data)
		for _, spec := range file.Imports {
			if importPath, err := strconv.Unquote(spec.Path.Value); err == nil {
				facts.imports = append(facts.imports, importPath)
			}
		}
	}
	if !symlink {
		if err != nil {
			// Kept whole, as goHeader keeps a file whose imports don't parse.
			facts.header = data
		} else {
			facts.header = headerOf(fset, file, data)
		}
	}

	facts.kinds, facts.tests = fileKinds(rel, data, strings.HasSuffix(rel, "_test.go"))
	facts.toolchain = constraintToolchainTags(rel, data)
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "//go:generate ") || strings.HasPrefix(line, "//go:generate\t") {
			facts.generates = true
			break
		}
	}
	return facts
}

// indexLocal walks the snapshot once, recording modules and their Go files.
func indexLocal(root string) (*localIndex, error) {
	index := &localIndex{
		root:               root,
		moduleSet:          map[string]bool{},
		goFilesByModule:    map[string][]string{},
		goDirFilesByModule: map[string][]string{},
		goLinksByModule:    map[string][]string{},
	}
	var goMods, goFiles, goDirFiles, goLinks []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.Name() == "go.mod":
			goMods = append(goMods, rel)
		case strings.HasSuffix(d.Name(), ".go"):
			goFiles = append(goFiles, rel)
			if d.Type()&fs.ModeSymlink != 0 {
				goLinks = append(goLinks, rel)
			}
		case strings.HasSuffix(path.Dir(rel), ".go") || strings.Contains(path.Dir(rel), ".go/"):
			goDirFiles = append(goDirFiles, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Strings(goMods)
	for _, goModPath := range goMods {
		moduleRoot := strings.TrimSuffix(goModPath, "/go.mod")
		if goModPath == "go.mod" {
			moduleRoot = "."
		}
		index.moduleRoots = append(index.moduleRoots, moduleRoot)
		index.moduleSet[moduleRoot] = true
	}

	for _, goFile := range goFiles {
		moduleRoot, ok := containingModuleDir(index.moduleSet, path.Dir(goFile))
		if !ok {
			continue
		}
		index.goFilesByModule[moduleRoot] = append(index.goFilesByModule[moduleRoot], goFile)
	}
	for _, f := range goDirFiles {
		if moduleRoot, ok := containingModuleDir(index.moduleSet, path.Dir(f)); ok {
			index.goDirFilesByModule[moduleRoot] = append(index.goDirFilesByModule[moduleRoot], f)
		}
	}
	for _, f := range goLinks {
		if moduleRoot, ok := containingModuleDir(index.moduleSet, path.Dir(f)); ok {
			index.goLinksByModule[moduleRoot] = append(index.goLinksByModule[moduleRoot], f)
		}
	}
	return index, nil
}

// includesFor returns a module's include patterns, first seen first: its Go
// sources and directive patterns, then those of every module it reaches through
// a local replace or, when generating, a go:generate go -C directory, then
// those of every module of its go.work that the modules it has reached import
// (workImports), with the go.work files when there is one of those
// (workFiles), and last, the files that the symlinks among their Go files lead
// to (linkIncludes).
func (index *localIndex) includesFor(moduleRoot string, test, generate bool) ([]string, error) {
	queued := map[string]bool{moduleRoot: true}
	queue := []string{moduleRoot}
	var includes []string
	var reached []string
	work := index.workFor(moduleRoot)
	viaWork, imported := false, 0

	for len(queue) > 0 {
		module := queue[0]
		queue = queue[1:]
		reached = append(reached, module)

		directives, err := index.directives(module)
		if err != nil {
			return nil, err
		}

		includes = append(includes, includeBasePatterns(module)...)
		for _, directive := range directives {
			switch {
			case directive.isEmbed():
			case generate && directive.isGenerateInclude():
			case test && directive.isTestInclude():
			default:
				continue
			}
			patterns, err := directive.includePatterns()
			if err != nil {
				return nil, err
			}
			includes = append(includes, patterns...)
		}

		next, err := index.replaceModules(module)
		if err != nil {
			return nil, err
		}
		if generate {
			generateModules, err := index.generateModules(directives)
			if err != nil {
				return nil, err
			}
			next = append(next, generateModules...)
		}
		for _, nextModule := range next {
			if !queued[nextModule] {
				queued[nextModule] = true
				queue = append(queue, nextModule)
			}
		}

		// Once what replaces and go -C reach is in, the modules of the go.work
		// that the modules so far import. Each one added may replace or import
		// more, so this runs again when its own queue has been through.
		if len(queue) == 0 && work != nil {
			for ; imported < len(reached); imported++ {
				for _, used := range index.workImports(work, reached[imported]) {
					if !queued[used] {
						queued[used] = true
						queue = append(queue, used)
						viaWork = true
					}
				}
			}
		}
	}

	if viaWork {
		includes = append(includes, work.files(queued)...)
	}
	includes = append(includes, index.linkIncludes(reached)...)

	deduped := make([]string, 0, len(includes))
	seen := map[string]bool{}
	for _, include := range includes {
		if seen[include] {
			continue
		}
		seen[include] = true
		deduped = append(deduped, include)
	}
	return deduped, nil
}

// linkIncludes returns the patterns of the files that the symlinks among the
// Go files of modules lead to (linkTargets): each matches one path as written
// (literalPattern).
func (index *localIndex) linkIncludes(modules []string) []string {
	var includes []string
	for _, target := range index.linkTargets(modules) {
		includes = append(includes, literalPattern(target))
	}
	return includes
}

// linkTargets returns the paths of the files that the symlinks among the Go
// files of modules lead to, through chains of links, named like Go files,
// which the trees of modules don't hold: a link that leads out of every one
// of them, as etcd's client/v3 examples do into its tests module. The go
// command opens a package's every Go file, a test file's link in a build
// without tests too, and fails when the link leads to nothing. A link that
// is absolute, or leads out of the workspace, adds nothing. A link to a file
// that isn't named like a Go file isn't followed: the scan's input (gomod's
// goSourceInclude) leaves such a file out, so it fails reading the link first.
func (index *localIndex) linkTargets(modules []string) []string {
	var targets []string
	for _, module := range modules {
		for _, link := range index.goLinksByModule[module] {
			for cur, hops := link, 0; hops < maxLinks; hops++ {
				target, err := os.Readlink(filepath.Join(index.root, filepath.FromSlash(cur)))
				if err != nil || path.IsAbs(filepath.ToSlash(target)) {
					break
				}
				next := path.Join(path.Dir(cur), filepath.ToSlash(target))
				if next == ".." || strings.HasPrefix(next, "../") {
					break
				}
				if strings.HasSuffix(next, ".go") && !inModules(modules, next) {
					targets = append(targets, next)
				}
				cur = next
			}
		}
	}
	return targets
}

// maxLinks is how many symlinks in a chain the system follows to a file: Linux
// allows 40 and fails the 41st.
const maxLinks = 40

// inModules reports whether the file at rel is in the tree of any of the
// module roots.
func inModules(roots []string, rel string) bool {
	for _, root := range roots {
		if root == "." || strings.HasPrefix(rel, root+"/") {
			return true
		}
	}
	return false
}

// literalPattern is the include pattern that matches the path rel alone:
// the characters a pattern reads specially are escaped, as are a leading "!",
// which takes back what patterns before it selected.
func literalPattern(rel string) string {
	var b strings.Builder
	for i, c := range rel {
		if strings.ContainsRune(`*?[]^\`, c) || (i == 0 && c == '!') {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// directives returns the directives of every Go file belonging to a module
// root, parsing them the first time it is asked.
func (index *localIndex) directives(moduleRoot string) ([]goDirective, error) {
	if p, ok := index.parsed[moduleRoot]; ok {
		return p.directives, p.err
	}
	directives, err := index.parseDirectives(moduleRoot)
	if index.parsed == nil {
		index.parsed = map[string]parsedDirectives{}
	}
	index.parsed[moduleRoot] = parsedDirectives{directives, err}
	return directives, err
}

// parseDirectives collects the directives of every Go file belonging to a
// module root; the directives and the first error are in file order.
func (index *localIndex) parseDirectives(moduleRoot string) ([]goDirective, error) {
	files := index.goFilesByModule[moduleRoot]
	sort.Strings(files)

	facts := index.goFileFacts()
	var directives []goDirective
	for _, file := range files {
		if err := facts[file].readErr; err != nil {
			return nil, err
		}
		if err := facts[file].parseErr; err != nil {
			return nil, err
		}
		directives = append(directives, facts[file].directives...)
	}
	return directives, nil
}

// forEach calls f for each of 0 to n-1, on as many goroutines as there are
// CPUs.
func forEach(n int, f func(int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.NumCPU(), n) {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < n; i = int(next.Add(1) - 1) {
				f(i)
			}
		})
	}
	wg.Wait()
}

func (index *localIndex) testDirectoriesFor(moduleRoot string) []string {
	var testFiles []string
	for _, filePath := range index.goFilesByModule[moduleRoot] {
		if strings.HasSuffix(filePath, "_test.go") {
			testFiles = append(testFiles, filePath)
		}
	}
	return testDirectoriesFromFiles(testFiles)
}

// replaceModules resolves local go.mod replace targets to module roots. An
// absent target of a module go.mod doesn't require is left to go: go build
// reads a replacement only for a module the build needs, and reports a
// missing target itself if it does.
func (index *localIndex) replaceModules(moduleRoot string) ([]string, error) {
	goModPath := path.Join(moduleRoot, "go.mod")
	goMod, err := index.goMod(moduleRoot)
	if err != nil {
		return nil, err
	}

	required := make(map[string]bool, len(goMod.Require))
	for _, require := range goMod.Require {
		required[require.Mod.Path] = true
	}
	var roots []string
	for _, replace := range goMod.Replace {
		if !isLocalReplace(replace) {
			continue
		}
		target := strings.TrimSuffix(replace.New.Path, "/")
		root, ok := containingModuleDir(index.moduleSet, path.Join(path.Dir(goModPath), target))
		if !ok {
			// go build reads a replacement only for a module the build needs.
			// When go.mod doesn't list the module, the replace is usually
			// unused, and go build never looks for its target; when a
			// dependency's go.mod does need it, go reports the missing target
			// at build time, as it does without dagger/go.
			if !required[replace.Old.Path] {
				continue
			}
			return nil, fmt.Errorf("%s: no Go module found for local replace target: %s", replacePosition(goModPath, replace), replace.New.Path)
		}
		roots = append(roots, root)
	}
	return roots, nil
}

// generateModules resolves go:generate go -C targets to module roots.
func (index *localIndex) generateModules(directives []goDirective) ([]string, error) {
	var roots []string
	for _, directive := range directives {
		workdir, ok, err := directive.generateGoDashC()
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		root, ok := containingModuleDir(index.moduleSet, path.Join(directive.dir(), workdir))
		if !ok {
			return nil, fmt.Errorf("%s: no Go module found for go -C directory: %s", directive.position, workdir)
		}
		roots = append(roots, root)
	}
	return roots, nil
}
