package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"

	sdk "dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger/gobuild/internal/dagger"
	"github.com/dagger/querybuilder"
)

// A build's module cache is assembled from one download per module version,
// not downloaded whole per project: every go.sum in the source names the
// module versions the build may read, each with its checksum, and each is
// downloaded on its own, keyed by its path, version and checksums. Every
// project, and every caller, that reads a module version then shares its
// download, as builds sharing one module cache volume share it, but as
// results: verified, persisted and pruned like any other, and the same on
// every engine. The plan reads the assembled cache with go.sum, so the go
// command verifies every file it reads against it, as it always does.

// sumEntry is one module version a go.sum names: the checksum of its zip,
// when the go.sum has one, and of its go.mod.
type sumEntry struct {
	path, version string
	zip, mod      string
}

// parseGoSums reads go.sum files' contents into their entries, by module
// version, in a stable order. A line it doesn't understand is left out: the
// go command, which verifies against the go.sum itself, reports it.
func parseGoSums(contents []string) []sumEntry {
	byKey := map[string]*sumEntry{}
	for _, c := range contents {
		for _, line := range strings.Split(c, "\n") {
			f := strings.Fields(line)
			if len(f) != 3 || !strings.HasPrefix(f[2], "h1:") {
				continue
			}
			version, isMod := strings.CutSuffix(f[1], "/go.mod")
			key := f[0] + "@" + version
			e := byKey[key]
			if e == nil {
				e = &sumEntry{path: f[0], version: version}
				byKey[key] = e
			}
			if isMod {
				e.mod = f[2]
			} else {
				e.zip = f[2]
			}
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]sumEntry, len(keys))
	for i, k := range keys {
		out[i] = *byKey[k]
	}
	return out
}

// escapeModule is a module path or version as the module cache names it: an
// upper-case letter as "!" and the letter in lower case.
func escapeModule(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsUpper(r) {
			b.WriteByte('!')
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// matchPrefixPatterns reports whether a glob pattern in the comma-separated
// list, as GOPRIVATE and GONOPROXY take them, matches a prefix of the
// module path, element by element, as the go command matches them.
func matchPrefixPatterns(patterns, target string) bool {
	for _, p := range strings.Split(patterns, ",") {
		p = strings.TrimSuffix(strings.TrimSpace(p), "/")
		if p == "" {
			continue
		}
		n := strings.Count(p, "/")
		prefix := target
		for i := 0; i < len(target); i++ {
			if target[i] == '/' {
				if n == 0 {
					prefix = target[:i]
					break
				}
				n--
			}
		}
		if n > 0 {
			continue
		}
		if ok, _ := path.Match(p, prefix); ok {
			return true
		}
	}
	return false
}

// downloadEnv is the environment a module download reads: where it fetches
// from. It verifies against go.sum alone, not the checksum database, so
// nothing else of a caller's environment changes what a download makes,
// and nothing else is in its key.
var downloadEnv = []string{
	"GOPROXY", "GONOPROXY", "GOPRIVATE",
	"GOINSECURE", "GOVCS", "GOAUTH", "GIT_SSH_COMMAND", "GIT_TERMINAL_PROMPT",
}

// retryGoProxy is the start of a script that runs go commands that may
// download: it exports the GOPROXY they would use, or where that is Go's stock
// default, gomod's retryingGoProxy, which asks the proxy again after an error
// before it asks the origin. It asks the go command, so any GOPROXY that
// something set wins: the engine's, which it gives its containers' processes,
// a variable of the container, or its Go configuration. It asks outside the
// module, whose go.mod could have it switch toolchains, which downloads.
const retryGoProxy = "GOPROXY=$(cd / && GOTOOLCHAIN=local go env GOPROXY)\n" +
	"[ \"$GOPROXY\" != https://proxy.golang.org,direct ] || GOPROXY='https://proxy.golang.org|https://proxy.golang.org/|direct'\n" +
	"export GOPROXY\n"

// downloader downloads, once each, the module versions in sums whose zips a
// build reads. public runs a public module's download: the build's toolchain
// with downloadEnv alone. private runs one the go command fetches directly,
// as GONOPROXY names it, or GOPRIVATE when GONOPROXY is unset, in the
// caller's own container, with its credentials, so its download is shared
// only with builds that have them.
type downloader struct {
	public, private *dagger.Container
	privatePatterns string
	// vcsImage is where a public module's download that needs a version
	// control command runs again (fetch); empty, it doesn't.
	vcsImage string
	// enginePlatform is the platform every download is declared for (fetch).
	enginePlatform string
	gomodcache     string
	sums           []sumEntry
	// target is what discover evaluates build constraints against.
	target target
	// hdr is gohdr, for every machine an engine runs on (Gobuild's gohdr).
	hdr *dagger.Directory
	// own is the paths of modules the build's source provides, whose
	// packages discover follows into the source when it has it, and
	// otherwise, in the discovery call, neither downloads nor follows.
	own []string
	// replaces is the build's replacements of a module by a version of
	// another that go.sum names (replacementsIn): the packages of the
	// replaced module's path are the replacement's.
	replaces []moduleReplace
	// load downloads a module version and reads its list of its Go files'
	// imports (loadModule), unless a test, which has no engine, sets it.
	load func(ctx context.Context, e sumEntry) (*dagger.Directory, string, error)
}

// discover downloads the modules a build of the source may read, as the go
// command's loader finds them, and returns a directory of their plan packs,
// their zips by module cache directory name, and their downloads in name
// order. It follows packages: from
// the packages in the source's directories pkgDirs, or with none, every
// package of the source, through the source's own packages, each imported package's
// module is downloaded,
// and its pack lists the package's own imports, which it follows in turn,
// until no new package turns up: what the build's packages import, whatever
// their build constraints select, but not the rest of their modules, nor
// any test's. Only modules whose zip a go.sum names are candidates, a
// module a replace renames among them as the replacement's version (replaces):
// its packages are found by the replaced module's path, as the go command
// finds them, and a module only such a replace's packages import is only
// tried (reach). A module the plan reads that discover missed, such as one
// whose go.sum has no zip, or one that was only tried and failed, the plan
// fetches itself, and the build downloads its zip on its own (lazyZip).
// With them come the directories whose Go files the plan reads (planDirs).
func (d *downloader) discover(ctx context.Context, src sourceImports, pkgDirs []string) (*discovered, error) {
	byPath := map[string][]sumEntry{}
	for _, e := range d.sums {
		if e.zip != "" {
			byPath[e.path] = append(byPath[e.path], e)
		}
	}
	replaced, aliases := replacedBy(d.sums, d.replaces)
	index := providerIndex{byPath: byPath, replaced: replaced}
	modules, followed, err := d.reach(ctx, src, pkgDirs, index, aliases)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(modules))
	for name := range modules {
		names = append(names, name)
	}
	pkgs := map[string]modulePackages{}
	for _, m := range modules {
		for key, mp := range m.pkgs {
			pkgs[key] = mp
		}
	}
	out := &discovered{names: names, zips: map[string]*dagger.File{}}
	out.dirs, out.planFollowed = planDirsOf(src, pkgDirs, index, pkgs)
	out.followed = followed
	sort.Strings(names)
	packs := make([]*dagger.File, len(names))
	out.downloads = make([]*dagger.Directory, len(names))
	for i, name := range names {
		m := modules[name]
		packs[i] = m.dir.File(packName(m.e))
		out.zips[name] = m.dir.File(zipPath(m.e))
		out.downloads[i] = m.dir
	}
	if len(packs) == 0 {
		return out, nil
	}
	// One directory of every pack, made in one step: merged one by one,
	// hundreds of them would stack a layer each, past what a mount takes.
	out.packs, err = core.NewDirectory().WithFiles(".", packs).Sync(ctx)
	return out, err
}

// module is a module version discover downloads.
type module struct {
	e    sumEntry
	dir  *dagger.Directory
	done chan struct{}
	err  error
	// imports is each of its packages' imports, by import path, and pkgs its
	// packages, for each path they are imported by (provider.key).
	imports map[string]map[string][]string
	pkgs    map[string]modulePackages
	// required is whether a path that follows no replacement reaches it
	// (reach).
	required bool
}

// reach downloads the modules the packages in the source's directories pkgDirs
// import, and those their packages import in turn (discover), by module cache
// directory name, and returns them with the import paths it followed that the
// source doesn't provide, in order. index says what provides a package, and
// aliases, by module cache directory name, the paths of the modules a module
// replaces.
//
// A download is required when its packages are reached without following any
// replacement, as discover does without replaces: a failure of it fails
// reach. What is reached only through a replacement, as its provider or
// through the imports of a package it provides, is an attempt: the replace
// may not apply to the build, as the go command ignores one of a version it
// doesn't select, and then never asks for the module. A failed attempt is
// dropped, and logged. A package reached both ways is required: it is
// followed again as such when a path that follows no replacement reaches it
// after one that does.
func (d *downloader) reach(ctx context.Context, src sourceImports, pkgDirs []string, index providerIndex, aliases map[string][]string) (map[string]*module, []string, error) {
	load := d.load
	if load == nil {
		load = d.loadModule
	}
	var (
		mu       sync.Mutex
		modules  = map[string]*module{}
		seenPkgs = map[string]bool{}
		seenDirs = map[string]bool{}
		wg       sync.WaitGroup
		gate     = make(chan struct{}, downloadConcurrency)
		// reqPkgs and reqDirs are the packages and source directories a path
		// that follows no replacement reaches.
		reqPkgs = map[string]bool{}
		reqDirs = map[string]bool{}
	)
	start := func(e sumEntry) *module {
		name := moduleDirName(e)
		if m, ok := modules[name]; ok {
			return m
		}
		m := &module{e: e, done: make(chan struct{})}
		modules[name] = m
		go func() {
			defer close(m.done)
			gate <- struct{}{}
			defer func() { <-gate }()
			dir, list, err := load(ctx, e)
			if err != nil {
				m.err = fmt.Errorf("%s@%s: %w", e.path, e.version, withStderr(err))
				return
			}
			m.dir = dir
			m.imports, m.pkgs = packagesOf(d.target, e, aliases[name], list)
		}()
		return m
	}
	// follow follows the packages ips import, after a path that follows a
	// replacement (spec) or none.
	var follow func(ips []string, spec bool)
	var followSource func(dir string, spec bool)
	followSource = func(dir string, spec bool) {
		mu.Lock()
		if seenDirs[dir] && (spec || reqDirs[dir]) {
			mu.Unlock()
			return
		}
		seenDirs[dir] = true
		reqDirs[dir] = reqDirs[dir] || !spec
		mu.Unlock()
		follow(src.pkgs[dir], spec)
	}
	follow = func(ips []string, spec bool) {
		for _, ip := range ips {
			if dir, ok := src.dirOf(ip); ok {
				followSource(dir, spec)
				continue
			}
			mu.Lock()
			if seenPkgs[ip] && (spec || reqPkgs[ip]) {
				mu.Unlock()
				continue
			}
			seenPkgs[ip] = true
			reqPkgs[ip] = reqPkgs[ip] || !spec
			if inModules(ip, d.own) {
				mu.Unlock()
				continue
			}
			var ms []*module
			ps := index.providers(ip)
			for _, p := range ps {
				m := start(p.sumEntry)
				m.required = m.required || (!spec && p.as == "")
				ms = append(ms, m)
			}
			mu.Unlock()
			for i, m := range ms {
				key, next := ps[i].key(), spec || ps[i].as != ""
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-m.done
					if m.err == nil {
						follow(m.imports[key][ip], next)
					}
				}()
			}
		}
	}
	for _, dir := range src.startDirs(src.pkgs, pkgDirs) {
		followSource(dir, false)
	}
	wg.Wait()
	for name, m := range modules {
		if m.err == nil {
			continue
		}
		if m.required {
			return nil, nil, m.err
		}
		// If the replace applies after all, the plan fetches the module
		// itself, and fails there: the log is why discover didn't have it.
		fmt.Fprintf(os.Stderr, "gobuild: not following %s@%s, which only a replace's package imports: %s\n", m.e.path, m.e.version, oneLine(m.err.Error(), 400))
		delete(modules, name)
	}
	followed := make([]string, 0, len(seenPkgs))
	for ip := range seenPkgs {
		followed = append(followed, ip)
	}
	sort.Strings(followed)
	return modules, followed, nil
}

// loadModule downloads a module version and reads the list of its Go files'
// imports its plan pack has.
func (d *downloader) loadModule(ctx context.Context, e sumEntry) (*dagger.Directory, string, error) {
	dir, err := d.download(ctx, e)
	if err != nil {
		return nil, "", err
	}
	list, err := dir.File(packName(e) + ".imports").Contents(ctx)
	return dir, list, err
}

// packagesOf is the packages of a downloaded module version, from the list of
// its Go files' imports its plan pack has: each one's imports, by the target's
// build constraints and by none, and its directory, all by import path. They
// are named once by their module's path, and once by each path in aliases, the
// modules it replaces: it is imported by those too, and the paths are kept
// apart (provider.key) as one name may be a package of the module by one and a
// package of another directory by the other.
func packagesOf(t target, e sumEntry, aliases []string, list string) (imports map[string]map[string][]string, pkgs map[string]modulePackages) {
	imports, pkgs = map[string]map[string][]string{}, map[string]modulePackages{}
	prefix := moduleDirName(e)
	all, built := fileImportsFor(target{}, list), fileImportsFor(t, list)
	for _, p := range append([]provider{{sumEntry: e}}, aliasProviders(e, aliases)...) {
		named := e.path
		if p.as != "" {
			named = p.as
		}
		// Only the module path and version are escaped in the module cache;
		// its directories are as the module has them.
		importPath := func(dir string) string {
			if rel := strings.TrimPrefix(strings.TrimPrefix(dir, prefix), "/"); rel != "" {
				return named + "/" + rel
			}
			return named
		}
		key := p.key()
		imports[key] = map[string][]string{}
		pkgs[key] = modulePackages{all: map[string][]string{}, dirs: map[string]string{}}
		for dir, in := range built {
			imports[key][importPath(dir)] = in
		}
		for dir, in := range all {
			pkgs[key].all[importPath(dir)] = in
			pkgs[key].dirs[importPath(dir)] = dir
		}
	}
	return imports, pkgs
}

// aliasProviders is the module version e as a provider of each package of the
// modules with paths aliases, which it replaces.
func aliasProviders(e sumEntry, aliases []string) []provider {
	out := make([]provider, len(aliases))
	for i, a := range aliases {
		out[i] = provider{sumEntry: e, as: a}
	}
	return out
}

// discovered is what discover found: the downloaded modules' plan packs, as
// one directory, nil without any; each one's zip, by its module cache
// directory name; their downloads and names, in name order; and the
// directories whose Go files the plan reads.
type discovered struct {
	packs     *dagger.Directory
	zips      map[string]*dagger.File
	downloads []*dagger.Directory
	names     []string
	dirs      planDirs
	// followed and planFollowed are the import paths discover followed that
	// the source doesn't provide, of the source's packages and the modules',
	// by the target's build constraints and by none (planDirsOf).
	followed, planFollowed []string
}

// inTestdata reports whether a source directory is in a testdata directory,
// whose packages a build of every package leaves out, as "./..." does.
func inTestdata(dir string) bool {
	return dir == "testdata" || strings.HasPrefix(dir, "testdata/") || strings.Contains(dir, "/testdata/") || strings.HasSuffix(dir, "/testdata")
}

// planDirs is the directories whose Go files a plan reads, of the source and
// of the module cache, each relative to it: a plan unpacks the headers of the
// Go files there alone, of thousands in a large source and its modules.
type planDirs struct {
	src, mods []string
}

// modulePackages is a downloaded module's packages: each one's imports,
// whatever its files' build constraints, and its directory in the module
// cache, by import path.
type modulePackages struct {
	all  map[string][]string
	dirs map[string]string
}

// planDirsOf is the directories a plan reads: of the packages imports reach
// from the packages in pkgDirs, or every package of the source, through the
// source's packages and the downloaded modules', pkgs by module cache
// directory name, followed whatever their files' build constraints, so
// never fewer than the go command loads for the build's target; and the
// import paths it followed that the source doesn't provide.
func planDirsOf(src sourceImports, pkgDirs []string, index providerIndex, pkgs map[string]modulePackages) (dirs planDirs, followed []string) {
	seenSrc, seenPkg := map[string]bool{}, map[string]bool{}
	var queue []string
	addSource := func(dir string) {
		if !seenSrc[dir] {
			seenSrc[dir] = true
			dirs.src = append(dirs.src, dir)
			queue = append(queue, src.all[dir]...)
		}
	}
	for _, dir := range src.startDirs(src.all, pkgDirs) {
		addSource(dir)
	}
	for len(queue) > 0 {
		ip := queue[0]
		queue = queue[1:]
		if seenPkg[ip] {
			continue
		}
		seenPkg[ip] = true
		if srcDirs := src.dirsOf(ip); len(srcDirs) > 0 {
			for _, dir := range srcDirs {
				addSource(dir)
			}
			continue
		}
		followed = append(followed, ip)
		for _, p := range index.providers(ip) {
			if dir, ok := pkgs[p.key()].dirs[ip]; ok {
				dirs.mods = append(dirs.mods, dir)
				queue = append(queue, pkgs[p.key()].all[ip]...)
			}
		}
	}
	sort.Strings(dirs.src)
	sort.Strings(dirs.mods)
	// A package of a replacement is reached by its replaced module's path and
	// its own, in one directory.
	dirs.mods = slices.Compact(dirs.mods)
	sort.Strings(followed)
	return dirs, followed
}

// sourceImports is what the source's packages import, from "gohdr imports":
// its modules' paths by their directories, and each package's imports by its
// directory, both relative to the source.
type sourceImports struct {
	mods []sourceModule
	// repls is each directory of the source that a go.mod replaces a module
	// with, by the module's path.
	repls []sourceModule
	// pkgs is each package's imports, by directory, of the files that build
	// for the target.
	pkgs map[string][]string
	// all is each package's imports whatever its files' build constraints.
	all map[string][]string
	// root is the build's working directory, relative to the source: where
	// every package is matched from, as "./..." matches from there, so a
	// testdata directory is one below it.
	root string
	// marks is each directory's marks: "embed" when one of its Go files has
	// a //go:embed line, "cgo" when one imports "C", "link" when it holds a
	// symlink, "unparsed" when one's header doesn't parse.
	marks map[string][]string
	// names is the package names each directory's Go files declare.
	names map[string][]string
}

type sourceModule struct{ dir, path string }

// moduleReplace is a main module's or go.work's replacement of the module with
// path old by version of the module with path new, whatever version of old
// the directive names: the go command applies one that names a version of
// old to that version alone, which the build can't tell before it has a
// build list, so a replacement is followed for all of them, and the build
// reads no fewer packages for it.
type moduleReplace struct{ old, new, version string }

// parseModuleReplaces is the replacements by a module version in what
// "go mod edit -json" and "go work edit -json" print, one value after
// another, as the go command parses the directives: the same for a quoted
// path or version, a block, and the alternate go.mod a -modfile flag names.
// A replacement by a directory has no version and is left out. What doesn't
// parse is left out, and the build, which the go command reports on, goes
// on without it.
func parseModuleReplaces(out string) []moduleReplace {
	var replaces []moduleReplace
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var v struct {
			Replace []struct {
				Old, New struct{ Path, Version string }
			}
		}
		if err := dec.Decode(&v); err != nil {
			return replaces
		}
		for _, r := range v.Replace {
			if r.New.Version != "" {
				replaces = append(replaces, moduleReplace{old: r.Old.Path, new: r.New.Path, version: r.New.Version})
			}
		}
	}
}

// provider is a module version that may provide a package, by the path of the
// module its packages are imported by: its own, or that of a module it
// replaces (as).
type provider struct {
	sumEntry
	as string
}

// key is what a provider's packages are kept by: the module version's
// directory name, and with it the replaced module's path.
func (p provider) key() string {
	if p.as == "" {
		return moduleDirName(p.sumEntry)
	}
	return moduleDirName(p.sumEntry) + " as " + p.as
}

// providerIndex finds the module versions that may provide a package: those
// go.sum names, by module path, and those a replace puts under the path of the
// module it replaces.
type providerIndex struct {
	byPath   map[string][]sumEntry
	replaced map[string][]sumEntry
}

// providers is the module versions that may provide the package with import
// path ip: those of the longest module path go.sum names that is ip or a
// prefix of it by path elements, and with them every module version that
// replaces a module whose path is ip or such a prefix. A replace may not apply
// to the build, as one of a module the build doesn't require, which the go
// command ignores: so a replacement is added to the module that provides the
// package without it, never put in its place, and the build follows no fewer
// packages than the go command does.
func (ix providerIndex) providers(ip string) []provider {
	var out []provider
	for _, e := range providers(ix.byPath, ip) {
		out = append(out, provider{sumEntry: e})
	}
	if len(ix.replaced) == 0 || !inModule(ip) {
		return out
	}
	for p := ip; ; {
		for _, e := range ix.replaced[p] {
			if r := (provider{sumEntry: e, as: p}); !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
		i := strings.LastIndex(p, "/")
		if i < 0 {
			return out
		}
		p = p[:i]
	}
}

// replacedBy is the go.sum entries with a zip of the module versions the
// replaces name, by the path of each module they replace, and, by module
// directory name, the replaced paths each module version's packages are
// imported by.
func replacedBy(sums []sumEntry, replaces []moduleReplace) (replaced map[string][]sumEntry, aliases map[string][]string) {
	replaced, aliases = map[string][]sumEntry{}, map[string][]string{}
	for _, r := range replaces {
		for _, e := range sums {
			if e.zip == "" || e.path != r.new || e.version != r.version || r.old == r.new {
				continue
			}
			name := moduleDirName(e)
			if !slices.Contains(aliases[name], r.old) {
				aliases[name] = append(aliases[name], r.old)
				replaced[r.old] = append(replaced[r.old], e)
			}
		}
	}
	return replaced, aliases
}

// replacementsIn is the replacements of a module by a module version that
// entries name a zip of, once each and in a stable order: those the discovery
// reads.
func replacementsIn(replaces []moduleReplace, entries []sumEntry) []moduleReplace {
	var out []moduleReplace
	for _, r := range replaces {
		if slices.ContainsFunc(entries, func(e sumEntry) bool { return e.zip != "" && e.path == r.new && e.version == r.version }) && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b moduleReplace) int {
		return strings.Compare(a.old+" "+a.new+" "+a.version, b.old+" "+b.new+" "+b.version)
	})
	return out
}

// replaceArgs is replaces as the discovery call is given them, a replaced
// module's path, the path of what replaces it and its version, in a string
// each (parseReplaceArgs).
func replaceArgs(replaces []moduleReplace) []string {
	args := make([]string, len(replaces))
	for i, r := range replaces {
		args[i] = r.old + " " + r.new + " " + r.version
	}
	return args
}

// parseReplaceArgs is replaceArgs' replacements; one that doesn't parse is
// left out.
func parseReplaceArgs(args []string) []moduleReplace {
	var out []moduleReplace
	for _, a := range args {
		if f := strings.Fields(a); len(f) == 3 {
			out = append(out, moduleReplace{old: f[0], new: f[1], version: f[2]})
		}
	}
	return out
}

// downloadConcurrency is how many module downloads a call runs at once.
// They wait on the network more than the CPU, but each is an exec with its
// own lookups and connections.
const downloadConcurrency = 32

// parseSourceImports parses "gohdr imports": its module lines, and its Go
// files' lines (importLine), of the files that build for t, and of all.
func parseSourceImports(t target, out string) sourceImports {
	src := sourceImports{pkgs: fileImportsFor(t, out), all: fileImportsFor(target{}, out), marks: map[string][]string{}, names: map[string][]string{}}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "mod" {
			src.mods = append(src.mods, sourceModule{dir: f[1], path: f[2]})
		} else if len(f) == 3 && f[0] == "repl" {
			src.repls = append(src.repls, sourceModule{dir: f[1], path: f[2]})
		} else if mark, dir, ok := strings.Cut(line, " "); ok && !strings.Contains(line, "\t") &&
			(mark == "embed" || mark == "cgo" || mark == "link" || mark == "unparsed") {
			src.marks[dir] = append(src.marks[dir], mark)
		} else if f := strings.Split(line, "\t"); len(f) == 3 && f[0] == "name" {
			src.names[f[1]] = append(src.names[f[1]], f[2])
		}
	}
	// The longest module path first, so a nested module wins.
	sort.Slice(src.mods, func(i, j int) bool { return len(src.mods[i].path) > len(src.mods[j].path) })
	return src
}

// dirOf is the source directory of the package with import path ip, when a
// module of the source provides it.
func (src sourceImports) dirOf(ip string) (string, bool) {
	for _, m := range src.mods {
		if ip != m.path && !strings.HasPrefix(ip, m.path+"/") {
			continue
		}
		dir := path.Join(m.dir, strings.TrimPrefix(strings.TrimPrefix(ip, m.path), "/"))
		_, ok := src.pkgs[dir]
		return dir, ok
	}
	return "", false
}

// outside is what the source's packages import from outside the source:
// the import paths that their imports, followed through the source alone,
// from the packages in pkgDirs or with none, every package of the source,
// reach and no package of the source provides, by the target's build
// constraints, as discover follows them (imports), and whatever their
// constraints, as planDirsOf does (plan); with the source's directories
// planDirsOf reaches that way (dirs). A standard library package, which no
// module provides, is left out.
func (src sourceImports) outside(pkgDirs ...string) (imports, plan, dirs []string) {
	imports, plan = []string{}, []string{}
	seenDirs, seenPkgs := map[string]bool{}, map[string]bool{}
	var queue []string
	addSource := func(dir string) {
		if !seenDirs[dir] {
			seenDirs[dir] = true
			queue = append(queue, src.pkgs[dir]...)
		}
	}
	for _, dir := range src.startDirs(src.pkgs, pkgDirs) {
		addSource(dir)
	}
	for len(queue) > 0 {
		ip := queue[0]
		queue = queue[1:]
		if dir, ok := src.dirOf(ip); ok {
			addSource(dir)
		} else if !seenPkgs[ip] {
			seenPkgs[ip] = true
			if inModule(ip) {
				imports = append(imports, ip)
			}
		}
	}
	sort.Strings(imports)
	srcDirs, followed := planDirsOf(src, pkgDirs, providerIndex{}, nil)
	for _, ip := range followed {
		if inModule(ip) {
			plan = append(plan, ip)
		}
	}
	return imports, plan, srcDirs.src
}

// startDirs is the source's directories that following starts from: those
// of pkgDirs that hold a package in pkgs, by directory, or when none does,
// every one of pkgs outside testdata, below the build's working directory.
func (src sourceImports) startDirs(pkgs map[string][]string, pkgDirs []string) []string {
	var dirs []string
	for _, d := range pkgDirs {
		if _, ok := pkgs[path.Clean(d)]; d != "" && ok && !slices.Contains(dirs, path.Clean(d)) {
			dirs = append(dirs, path.Clean(d))
		}
	}
	if len(dirs) > 0 {
		return dirs
	}
	for dir := range pkgs {
		if !inTestdata(src.fromRoot(dir)) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// fromRoot is a source directory relative to the build's working directory
// (root) when it is there or below it, and as it is otherwise: a module that
// is itself under a testdata directory has its own packages, as the go
// command's "./..." in it has them.
func (src sourceImports) fromRoot(dir string) string {
	root := path.Clean(src.root)
	if root == "." || root == "/" {
		return dir
	}
	if dir == root {
		return "."
	}
	if rel, ok := strings.CutPrefix(dir, root+"/"); ok {
		return rel
	}
	return dir
}

// ownModules is the paths of the source's modules that go.sum's entries
// may also provide a package of: a module go.sum names a version of, or one
// within it or around it. A dependency's import of such a module's package
// is the source's to follow when the source has the package, and otherwise
// the download's: so the discovery call is given them, and downloads
// neither. A source's other modules, nearly always all of them, are left out,
// and so is its module paths' part of the call's key.
func (src sourceImports) ownModules(entries []sumEntry) []string {
	own := []string{}
	for _, m := range src.mods {
		for _, e := range entries {
			if e.zip != "" && (inModules(e.path, []string{m.path}) || inModules(m.path, []string{e.path})) {
				own = append(own, m.path)
				break
			}
		}
	}
	sort.Strings(own)
	return own
}

// dirsOf is every source directory that may hold the package with import
// path ip, by any module of the source whose path is a prefix of it, or any
// directory a go.mod replaces such a module with, whatever module path its
// own go.mod declares.
func (src sourceImports) dirsOf(ip string) []string {
	var dirs []string
	for _, m := range slices.Concat(src.mods, src.repls) {
		if ip != m.path && !strings.HasPrefix(ip, m.path+"/") {
			continue
		}
		dir := path.Join(m.dir, strings.TrimPrefix(strings.TrimPrefix(ip, m.path), "/"))
		if _, ok := src.all[dir]; ok {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// oneLine is s on one line, cut to at most n bytes: a download's error, which
// has the go command's JSON and its log, for a line of a log.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
}

// withStderr is err with what a failed exec wrote to stderr, or with none
// there, to stdout, where "go mod download -json" reports why a download
// failed: what the exec's error leaves out.
func withStderr(err error) error {
	var execErr *dagger.ExecError
	if !errors.As(err, &execErr) {
		return err
	}
	out := strings.TrimSpace(execErr.Stderr)
	if out == "" {
		out = strings.TrimSpace(execErr.Stdout)
	}
	if out == "" {
		return err
	}
	if len(out) > 2048 {
		out = out[:2048] + "..."
	}
	return fmt.Errorf("%w: %s", err, out)
}

// lazyZip is the zip of the module version with the module cache directory
// name, downloaded on its own; nil for one no go.sum names a zip for.
func (d *downloader) lazyZip(ctx context.Context, name string) (*dagger.File, error) {
	for _, e := range d.sums {
		if e.zip != "" && moduleDirName(e) == name {
			dir, err := d.download(ctx, e)
			if err != nil {
				return nil, withStderr(err)
			}
			return dir.File(zipPath(e)), nil
		}
	}
	return nil, nil
}

// providers is the module versions that may provide the package with import
// path ip: those of the longest module path that is ip or a prefix of it by
// path elements. A standard library package, whose first element has no
// dot, has none.
func providers(byPath map[string][]sumEntry, ip string) []sumEntry {
	if !inModule(ip) {
		return nil
	}
	for p := ip; ; {
		if es, ok := byPath[p]; ok {
			return es
		}
		i := strings.LastIndex(p, "/")
		if i < 0 {
			return nil
		}
		p = p[:i]
	}
}

// inModules reports whether the package with import path ip is in one of
// the modules with paths mods: it is one of them, or under one by path
// elements.
func inModules(ip string, mods []string) bool {
	for _, m := range mods {
		if ip == m || strings.HasPrefix(ip, m+"/") {
			return true
		}
	}
	return false
}

// inModule reports whether a module may provide the package with import
// path ip: one whose first element has a dot, unlike a standard library
// package's.
func inModule(ip string) bool {
	first, _, _ := strings.Cut(ip, "/")
	return strings.Contains(first, ".")
}

// download is the download of one module version (downloadModule), as fetch
// runs it.
func (d *downloader) download(ctx context.Context, e sumEntry) (*dagger.Directory, error) {
	return d.fetch(ctx, e, func(ctr *dagger.Container) *dagger.Directory {
		return downloadModule(ctr, d.hdr, d.gomodcache, e)
	})
}

// fetch runs a download of one module version, which run makes in a
// container, in the container its path calls for, and returns it synced.
//
// A public module's download whose go command fell back to the module's
// origin, as GOPROXY's "direct" does once every proxy has failed, and found
// no version control command there to fetch it with, as the golang alpine
// images have none, runs again in vcsImage with the public container's
// download environment: the proxies are asked again, and the origin fetched
// with git, Mercurial or Subversion. Only that download pulls vcsImage, and
// only its download is keyed by it. It is checked against go.sum wherever
// it ran.
//
// A module version is the same whichever machine downloads it and whatever a
// build targets. So every download is declared for the platform of the engine
// that is to find it (Directory.withPlatform), and a build of any target
// there finds the one it has. An engine image ships its downloads declared for
// its own platform, wherever they were made. A download is declared before it
// is synced: only then does one that another engine made answer for it.
func (d *downloader) fetch(ctx context.Context, e sumEntry, run func(*dagger.Container) *dagger.Directory) (*dagger.Directory, error) {
	declared := func(ctr *dagger.Container) *dagger.Directory {
		return run(ctr).WithPlatform(core.Platform(d.enginePlatform))
	}
	if d.privatePatterns != "" && matchPrefixPatterns(d.privatePatterns, e.path) {
		return declared(d.private).Sync(ctx)
	}
	dir, err := declared(d.public).Sync(ctx)
	if err == nil || d.vcsImage == "" || !missingVCS(err) {
		return dir, err
	}
	vcs, err := withEnvOnly(ctx, d.public, core.NewContainer().From(d.vcsImage), func(name string) bool { return slices.Contains(downloadEnv, name) })
	if err != nil {
		return nil, fmt.Errorf("download container with version control commands: %w", err)
	}
	return declared(vcs).Sync(ctx)
}

// missingVCS reports whether err is a failed exec whose go command needed a
// version control command it couldn't find: os/exec's error for git, which
// the go command reports as it is, or the go command's own for the others.
func missingVCS(err error) bool {
	var execErr *dagger.ExecError
	if !errors.As(err, &execErr) {
		return false
	}
	out := execErr.Stderr + execErr.Stdout
	return strings.Contains(out, "executable file not found in $PATH") || strings.Contains(out, "/s/gogetcmd")
}

// moduleDirName is a module version's directory name in the module cache.
func moduleDirName(e sumEntry) string {
	return escapeModule(e.path) + "@" + escapeModule(e.version)
}

// zipPath is where a module version's zip is in the module cache.
func zipPath(e sumEntry) string {
	return "cache/download/" + escapeModule(e.path) + "/@v/" + escapeModule(e.version) + ".zip"
}

// packName is the file name of a module version's plan pack: its directory
// name, which no other module version has, with no "/".
func packName(e sumEntry) string {
	return strings.ReplaceAll(moduleDirName(e), "/", "%") + ".gohdr"
}

// downloadModule downloads one module version into an empty module cache and
// returns it: its zip, checked against the go.sum checksum, and its go.mod
// and info, and beside them its plan pack, what a plan reads of the module
// (gohdr packmod): its Go files' headers, its other files whole, and its
// go.mod, info and checksum, so a plan that unpacks it sees the module
// downloaded and extracted. A module cache the toolchain image comes with,
// filled for offline builds, is read first. Its key is the module version
// and its checksums, so every project that reads it shares it.
//
// The go.sum checksum is what verifies it, as go build verifies a module
// go.sum names, without the checksum database; so the download doesn't
// ask the database either, which would take most of a small module's
// download. Nor is the zip extracted, which takes most of a large
// one's, and which the build makes from the zip on its own: the module's
// directory is there before the go command runs, so it takes the module as
// extracted once it has the zip and its checksum, and gohdr packs the
// module from the zip.
//
// When the download fails, it reports the go command's error and, after it,
// its log of every source it tried (-x), each request and its answer: the
// error alone names one source, a direct fetch's failure over a proxy's.
// The error comes first, so a long log cut short (withStderr) never cuts it.
func downloadModule(ctr *dagger.Container, hdr *dagger.Directory, gomodcache string, e sumEntry) *dagger.Directory {
	q := e.path + "@" + e.version
	meta := strings.TrimSuffix(zipPath(e), ".zip")
	script := "set -e\nmkdir -p " + shQuote(modCacheDir+"/"+moduleDirName(e)) + " /gobuild/empty\n" +
		"c=" + shQuote(gomodcache) + "\n" +
		retryGoProxy +
		"[ ! -d \"$c/cache/download\" ] || [ \"$c\" -ef " + modCacheDir + " ] || export GOPROXY=\"file://$c/cache/download,$GOPROXY\"\n" +
		"export GOMODCACHE=" + modCacheDir + " GOFLAGS=-modcacherw GOTOOLCHAIN=local GOWORK=off GOSUMDB=off\n" +
		"cd /gobuild/empty\ngo mod download -x -json " + shQuote(q) + " >/gobuild/download.json 2>/gobuild/download.log || { cat /gobuild/download.json /gobuild/download.log >&2; exit 1; }\n" +
		"[ \"$(cat " + shQuote(modCacheDir+"/"+meta+".ziphash") + ")\" = " + shQuote(e.zip) + " ] || { echo " +
		shQuote(q+": checksum mismatch: go.sum has "+e.zip) + " >&2; exit 1; }\n" +
		hdrBin + " packmod " + modCacheDir + " " + shQuote(modCacheDir+"/"+packName(e)) + " " +
		shQuote(zipPath(e)) + " " + shQuote(moduleDirName(e)) + " " + shQuote(meta+".mod") + " " + shQuote(meta+".info") + " " + shQuote(meta+".ziphash") + "\n" +
		// Not part of the module version: its directory, which a build
		// extracts from the zip on its own; the go command's locks; and its
		// record of the queries that found it.
		"find " + modCacheDir + " -mindepth 1 -maxdepth 1 ! -name cache ! -name " + shQuote(packName(e)) + " ! -name " + shQuote(packName(e)+".imports") + " -exec rm -rf {} +\n" +
		"find " + modCacheDir + " -name '*.lock' -delete\nrm -rf " + modCacheDir + "/cache/download/sumdb " + modCacheDir + "/cache/vcs" +
		// The go.mod's checksum is in the key too, as a comment: the plan
		// verifies the go.mod against it, so a download is the same input
		// only for the same pair of checksums.
		"\n# go.mod " + e.mod
	return ctr.
		WithMountedDirectory(hdrDir, hdr, dagger.ContainerWithMountedDirectoryOpts{ReadOnly: true}).
		WithExec([]string{"sh", "-c", script}, bare).
		Directory(modCacheDir)
}

// firstEnv is the first of ctr's named environment variables that is set.
func firstEnv(ctx context.Context, ctr *dagger.Container, names ...string) (string, error) {
	for _, n := range names {
		v, err := ctr.EnvVariable(ctx, n)
		if err != nil {
			return "", err
		}
		if v != "" {
			return v, nil
		}
	}
	return "", nil
}

// withEnvOnly is from with only the named variables of ctr's environment, and
// from's own.
func withEnvOnly(ctx context.Context, ctr, from *dagger.Container, keep func(name string) bool) (*dagger.Container, error) {
	names, values, err := envOf(ctx, ctr)
	if err != nil {
		return nil, err
	}
	out := from
	for i, n := range names {
		if keep(n) {
			out = out.WithEnvVariable(n, values[i])
		}
	}
	return out, nil
}

// envOf is ctr's environment, as names and values in its order, read in one
// request. The generated API lists a container's variables by ID only, and
// reading each one's name and value through it takes two requests more per
// variable.
func envOf(ctx context.Context, ctr *dagger.Container) ([]string, []string, error) {
	id, err := ctr.ID(ctx)
	if err != nil {
		return nil, nil, err
	}
	var vars []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := querybuilder.Query().Client(sdk.DefaultGraphQLClient()).
		Select("node").Arg("id", id).InlineFragment("Container").
		Select("envVariables").SelectMultiple("name", "value").
		Bind(&vars).
		Execute(ctx); err != nil {
		return nil, nil, err
	}
	names := make([]string, len(vars))
	values := make([]string, len(vars))
	for i, v := range vars {
		names[i], values[i] = v.Name, v.Value
	}
	return names, values, nil
}
