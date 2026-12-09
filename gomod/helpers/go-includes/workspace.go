package main

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"
)

// goWork is a go.work and the modules of the workspace that it uses.
//
// In workspace mode every used module is a main module: the go command
// resolves an import of one of its packages to the module's directory, whether
// or not the importing module requires it or replaces it, and whatever version
// a go.mod names. So a module's source needs the used modules it imports, as
// it needs the modules it replaces.
type goWork struct {
	// dir is the directory the go.work is in.
	dir string
	// uses are the modules of the index its use directives name, in the order
	// it names them.
	uses []string
	// byPath maps the module path each of them declares to its root.
	byPath map[string]string
}

// parsedWork is a directory's go.work, read once: found when the directory
// holds one, work when it parses.
type parsedWork struct {
	work  *goWork
	found bool
}

// workFor returns the go.work the go command reads for the module at
// moduleRoot, the nearest one in its directory or above, when the module is
// one of those it uses. The go command refuses a module outside the go.work it
// finds, so nothing is a module's own then, and a go.work that doesn't parse is
// for the go command to report.
func (index *localIndex) workFor(moduleRoot string) *goWork {
	for dir := moduleRoot; ; dir = path.Dir(dir) {
		if work, found := index.workIn(dir); found {
			if work != nil {
				for _, used := range work.uses {
					if used == moduleRoot {
						return work
					}
				}
			}
			return nil
		}
		if dir == "." {
			return nil
		}
	}
}

// workIn returns the go.work in dir, read and parsed the first time it is
// asked, and whether dir holds one.
func (index *localIndex) workIn(dir string) (*goWork, bool) {
	if p, ok := index.works[dir]; ok {
		return p.work, p.found
	}
	file := path.Join(dir, "go.work")
	data, err := os.ReadFile(filepath.Join(index.root, filepath.FromSlash(file)))
	p := parsedWork{found: err == nil}
	if p.found {
		p.work = index.parseWork(dir, file, data)
	}
	if index.works == nil {
		index.works = map[string]parsedWork{}
	}
	index.works[dir] = p
	return p.work, p.found
}

// parseWork parses the go.work at file, in dir. It is nil when the file
// doesn't parse.
func (index *localIndex) parseWork(dir, file string, data []byte) *goWork {
	parsed, err := modfile.ParseWork(file, data, nil)
	if err != nil {
		return nil
	}
	work := &goWork{dir: dir, byPath: map[string]string{}}
	for _, use := range parsed.Use {
		usePath := filepath.ToSlash(use.Path)
		if path.IsAbs(usePath) {
			continue
		}
		root := path.Join(dir, usePath)
		if !index.moduleSet[root] {
			continue
		}
		work.uses = append(work.uses, root)
		if goMod, err := index.goMod(root); err == nil && goMod.Module != nil {
			if _, taken := work.byPath[goMod.Module.Mod.Path]; !taken {
				work.byPath[goMod.Module.Mod.Path] = root
			}
		}
	}
	return work
}

// workImports returns the roots of the modules the go.work uses, other than
// module, that the Go files of module import a package of (workModuleFor).
func (index *localIndex) workImports(work *goWork, module string) []string {
	key := work.dir + "\x00" + module
	if roots, ok := index.workImported[key]; ok {
		return roots
	}
	facts := index.goFileFacts()
	var roots []string
	seen := map[string]bool{}
	for _, file := range index.packageFiles(module) {
		f := facts[file]
		if f == nil {
			continue
		}
		for _, importPath := range f.imports {
			if root, ok := index.workModuleFor(work, importPath); ok && root != module && !seen[root] {
				seen[root] = true
				roots = append(roots, root)
			}
		}
	}
	if index.workImported == nil {
		index.workImported = map[string][]string{}
	}
	index.workImported[key] = roots
	return roots
}

// workModuleFor returns the root of the used module that holds the package an
// import path names, as the go command finds it. The modules whose path is a
// prefix of the import path, by whole path elements, are candidates, and each
// maps the package to a directory below its root, which need not hold it: the
// path of a module is not where its directory is, so a module whose path
// starts with another's, in a directory of its own, doesn't hold the packages
// below the other's directory of that name. The longest candidate whose
// directory holds Go files is the module; with none that does, the longest,
// whose go command reports the missing package.
func (index *localIndex) workModuleFor(work *goWork, importPath string) (string, bool) {
	first := ""
	for p := importPath; p != "." && p != "/"; p = path.Dir(p) {
		root, ok := work.byPath[p]
		if !ok {
			continue
		}
		if first == "" {
			first = root
		}
		if index.packageDirs(root)[path.Join(root, strings.TrimPrefix(importPath, p))] {
			return root, true
		}
	}
	return first, first != ""
}

// packageDirs returns the directories of the module at moduleRoot that hold
// Go files that Go itself would look at (packageFiles), read once. A nested
// module's are its own.
func (index *localIndex) packageDirs(moduleRoot string) map[string]bool {
	if dirs, ok := index.pkgDirs[moduleRoot]; ok {
		return dirs
	}
	dirs := map[string]bool{}
	for _, file := range index.packageFiles(moduleRoot) {
		dirs[path.Dir(file)] = true
	}
	if index.pkgDirs == nil {
		index.pkgDirs = map[string]map[string]bool{}
	}
	index.pkgDirs[moduleRoot] = dirs
	return dirs
}

// files returns the patterns of the files of the go.work that a module's source
// needs once it reaches a module through it: the go.work, its go.work.sum, and
// the go.mod and go.sum of every module it uses that the source doesn't hold
// already (reached). The go command in workspace mode reads them all, and fails
// on a used module whose go.mod is missing; and the module downloads read the
// go.sum of each, for the modules only a used module requires.
func (work *goWork) files(reached map[string]bool) []string {
	files := []string{
		literalPattern(path.Join(work.dir, "go.work")),
		literalPattern(path.Join(work.dir, "go.work.sum")),
	}
	for _, used := range work.uses {
		if !reached[used] {
			files = append(files, literalPattern(path.Join(used, "go.mod")), literalPattern(path.Join(used, "go.sum")))
		}
	}
	return files
}
