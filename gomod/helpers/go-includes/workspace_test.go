package main

import (
	"reflect"
	"slices"
	"testing"
)

// workPatterns is what a module's patterns are when it reaches modules, in
// the order it reaches them: their base patterns, then the files after them.
func workPatterns(modules []string, files ...string) []string {
	var patterns []string
	for _, module := range modules {
		patterns = append(patterns, includeBasePatterns(module)...)
	}
	return append(patterns, files...)
}

func includesOf(t *testing.T, root, module string) []string {
	t.Helper()
	index, err := indexLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := index.includesFor(module, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A go.work gives each module it uses the packages of the others, with no
// replace: the go command resolves an import of a used module's package to its
// directory, whether or not the importing module requires the module. So a
// module's source holds the used modules it imports, and those they import in
// turn, as it holds the modules it replaces; and the go.work files, which the
// module downloads read to find what a used module requires, and the go.mod and
// go.sum of every other used module, which the go command in workspace mode
// reads, and fails without.
func TestIncludesFollowWorkUses(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.work": "go 1.25\n\nuse (\n\t./app\n\t./lib\n\t./libx\n\t./util\n\t./other\n)\n",
		// app imports a package of lib, which it doesn't require.
		"app/go.mod": "module example.com/app\n\ngo 1.25\n",
		"app/app.go": "package app\n\nimport _ \"example.com/lib/sub\"\n",
		// lib imports util, and replaces dep, which the go.work doesn't use.
		"lib/go.mod":     "module example.com/lib\n\ngo 1.25\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ../dep\n",
		"lib/lib.go":     "package lib\n\nimport _ \"example.com/util\"\n",
		"lib/sub/sub.go": "package sub\n",
		"dep/go.mod":     "module example.com/dep\n\ngo 1.25\n",
		"dep/dep.go":     "package dep\n",
		"util/go.mod":    "module example.com/util\n\ngo 1.25\n",
		"util/util.go":   "package util\n",
		// libx's path starts with lib's, which a package of libx doesn't import.
		"libx/go.mod":  "module example.com/libx\n\ngo 1.25\n",
		"libx/libx.go": "package libx\n",
		// other imports a package of libx, and nothing else.
		"other/go.mod":   "module example.com/other\n\ngo 1.25\n",
		"other/other.go": "package other\n\nimport _ \"example.com/libx/deep\"\n",
		// A file Go leaves out, which names a module nothing else does.
		"app/testdata/skipped.go": "package skipped\n\nimport _ \"example.com/other\"\n",
	})
	if got, want := includesOf(t, root, "app"), workPatterns(
		[]string{"app", "lib", "dep", "util"},
		"go.work", "go.work.sum",
		"libx/go.mod", "libx/go.sum", "other/go.mod", "other/go.sum",
	); !reflect.DeepEqual(got, want) {
		t.Errorf("app's patterns:\n got: %q\nwant: %q", got, want)
	}
	if got, want := includesOf(t, root, "other"), workPatterns(
		[]string{"other", "libx"},
		"go.work", "go.work.sum",
		"app/go.mod", "app/go.sum", "lib/go.mod", "lib/go.sum", "util/go.mod", "util/go.sum",
	); !reflect.DeepEqual(got, want) {
		t.Errorf("other's patterns:\n got: %q\nwant: %q", got, want)
	}
	// A module that imports no used module reaches none, and takes no go.work.
	for _, module := range []string{"util", "libx"} {
		if got, want := includesOf(t, root, module), workPatterns([]string{module}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s's patterns:\n got: %q\nwant: %q", module, got, want)
		}
	}
}

// A module that replaces the used modules it imports reaches them as it does
// without a go.work, and takes no go.work files: the source of a workspace
// whose modules replace each other, as etcd's do, is what it was.
func TestWorkUsesAddNothingWhereReplacesReach(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.work":      "go 1.25\n\nuse (\n\t./app\n\t./lib\n\t./other\n)\n",
		"app/go.mod":   "module example.com/app\n\ngo 1.25\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ../lib\n",
		"app/app.go":   "package app\n\nimport _ \"example.com/lib\"\n",
		"lib/go.mod":   "module example.com/lib\n\ngo 1.25\n",
		"lib/lib.go":   "package lib\n",
		"other/go.mod": "module example.com/other\n\ngo 1.25\n",
		"other/o.go":   "package other\n",
	})
	if got, want := includesOf(t, root, "app"), workPatterns([]string{"app", "lib"}); !reflect.DeepEqual(got, want) {
		t.Errorf("app's patterns:\n got: %q\nwant: %q", got, want)
	}
}

// What a go.work does not give a module reaches nothing: no go.work, a module
// the go.work doesn't use, a go.work that doesn't parse, and a go.work above
// the module that is not the nearest one.
func TestWorkReachesOnlyWhatGoGives(t *testing.T) {
	lib := map[string]string{
		"lib/go.mod": "module example.com/lib\n\ngo 1.25\n",
		"lib/lib.go": "package lib\n",
	}
	app := map[string]string{
		"app/go.mod": "module example.com/app\n\ngo 1.25\n",
		"app/app.go": "package app\n\nimport _ \"example.com/lib\"\n",
	}
	merge := func(trees ...map[string]string) map[string]string {
		all := map[string]string{}
		for _, tree := range trees {
			for name, contents := range tree {
				all[name] = contents
			}
		}
		return all
	}
	for name, files := range map[string]map[string]string{
		"no go.work":                     merge(app, lib),
		"a go.work that doesn't use app": merge(app, lib, map[string]string{"go.work": "go 1.25\n\nuse ./lib\n"}),
		"a go.work that doesn't parse":   merge(app, lib, map[string]string{"go.work": "go 1.25\n\nuse (\n"}),
		"a nearer go.work":               merge(app, lib, map[string]string{"go.work": "go 1.25\n\nuse (\n\t./app\n\t./lib\n)\n", "app/go.work": "go 1.25\n\nuse .\n"}),
	} {
		if got, want := includesOf(t, writeTree(t, files), "app"), workPatterns([]string{"app"}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: app's patterns:\n got: %q\nwant: %q", name, got, want)
		}
	}
}

// A go.work below the workspace's root is the one a module under it reads, and
// the one whose files it holds.
func TestWorkBelowTheRoot(t *testing.T) {
	root := writeTree(t, map[string]string{
		"ws/go.work":    "go 1.25\n\nuse (\n\t./app\n\t./lib\n)\n",
		"ws/app/go.mod": "module example.com/app\n\ngo 1.25\n",
		"ws/app/app.go": "package app\n\nimport _ \"example.com/lib\"\n",
		"ws/lib/go.mod": "module example.com/lib\n\ngo 1.25\n",
		"ws/lib/lib.go": "package lib\n",
		// Not under ws, so ws's go.work isn't its own.
		"app2/go.mod": "module example.com/app2\n\ngo 1.25\n",
		"app2/app.go": "package app\n\nimport _ \"example.com/lib\"\n",
	})
	if got, want := includesOf(t, root, "ws/app"), workPatterns([]string{"ws/app", "ws/lib"}, "ws/go.work", "ws/go.work.sum"); !reflect.DeepEqual(got, want) {
		t.Errorf("ws/app's patterns:\n got: %q\nwant: %q", got, want)
	}
	if got, want := includesOf(t, root, "app2"), workPatterns([]string{"app2"}); !reflect.DeepEqual(got, want) {
		t.Errorf("app2's patterns:\n got: %q\nwant: %q", got, want)
	}
}

// The root module is one a go.work at the root may use: its base patterns hold
// the go.work already, and the patterns that name it are not repeated.
func TestWorkFromTheRootModule(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.work":      "go 1.25\n\nuse (\n\t.\n\t./lib\n\t./other\n)\n",
		"go.mod":       "module example.com/root\n\ngo 1.25\n",
		"root.go":      "package root\n\nimport _ \"example.com/lib\"\n",
		"lib/go.mod":   "module example.com/lib\n\ngo 1.25\n",
		"lib/lib.go":   "package lib\n",
		"other/go.mod": "module example.com/other\n\ngo 1.25\n",
		"other/o.go":   "package other\n",
	})
	if got, want := includesOf(t, root, "."), workPatterns([]string{".", "lib"}, "other/go.mod", "other/go.sum"); !reflect.DeepEqual(got, want) {
		t.Errorf("the root's patterns:\n got: %q\nwant: %q", got, want)
	}
}

// A used module's path is not where its directory is: plugins, which declares
// example.com/lib/plugins, is a sibling of lib, so the package of lib that is
// in lib/plugins/codec has an import path below plugins' path, and plugins
// doesn't hold it. The go command takes the package from the module that does,
// and so does the scan. An import path of a package that neither holds goes to
// the longest module, as the go command reports it from there.
func TestWorkImportsFollowWhereThePackageIs(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.work":                "go 1.25\n\nuse (\n\t./app\n\t./lib\n\t./plugins\n\t./tool\n\t./missing\n)\n",
		"app/go.mod":             "module example.com/app\n\ngo 1.25\n",
		"app/app.go":             "package app\n\nimport _ \"example.com/lib/plugins/codec\"\n",
		"lib/go.mod":             "module example.com/lib\n\ngo 1.25\n",
		"lib/lib.go":             "package lib\n",
		"lib/plugins/codec/c.go": "package codec\n",
		"plugins/go.mod":         "module example.com/lib/plugins\n\ngo 1.25\n",
		"plugins/p.go":           "package plugins\n",
		// tool imports the package that plugins holds.
		"tool/go.mod": "module example.com/tool\n\ngo 1.25\n",
		"tool/t.go":   "package tool\n\nimport _ \"example.com/lib/plugins\"\n",
		// missing imports a package that neither holds.
		"missing/go.mod": "module example.com/missing\n\ngo 1.25\n",
		"missing/m.go":   "package missing\n\nimport _ \"example.com/lib/plugins/absent\"\n",
	})
	// The go.mod and go.sum of the used modules not reached follow the go.work in
	// the order it uses them.
	uses := []string{"app", "lib", "plugins", "tool", "missing"}
	for module, reached := range map[string][]string{
		"app":     {"app", "lib"},
		"tool":    {"tool", "plugins"},
		"missing": {"missing", "plugins"},
	} {
		files := []string{"go.work", "go.work.sum"}
		for _, used := range uses {
			if !slices.Contains(reached, used) {
				files = append(files, used+"/go.mod", used+"/go.sum")
			}
		}
		if got, want := includesOf(t, root, module), workPatterns(reached, files...); !reflect.DeepEqual(got, want) {
			t.Errorf("%s's patterns:\n got: %q\nwant: %q", module, got, want)
		}
	}
}
