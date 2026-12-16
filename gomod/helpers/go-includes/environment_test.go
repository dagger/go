package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestExecutionEnvironments(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod": "module example.com/main\n",
		"a.go": `package main
//go:test:container "dag://#InternalDev.testEnv"
//go:test:dependency web nginx:alpine
//go:generate:dependency db dag://#Tools.generatorDb
//go:generate go version
`,
		"b_test.go": `package main
//go:test:container dag://#InternalDev.testEnv
//go:test:dependency db "dag://#InternalDev.postgres"
//go:test:dependency web nginx:alpine
//go:test:dependencies ignored
var text = "//go:test:dependency db bogus"
`,
		"child/x_test.go":  "package child\n//go:test:dependency db dag+service://tools/other\n",
		"nested/go.mod":    "module example.com/nested\n",
		"nested/x_test.go": "package nested\n//go:test:dependency db dag://tools/nested\n",
	})
	out := t.TempDir()
	if err := runAll([]string{"--root", root, "--output-dir", out, "--test", "--generate"}); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string][]executionEnv{
		"_root_.testenv.json": {
			{Directory: ".", Container: "dag://#InternalDev.testEnv", Dependencies: []serviceBinding{{"db", "dag://#InternalDev.postgres"}, {"web", "nginx:alpine"}}},
			{Directory: "child", Dependencies: []serviceBinding{{"db", "dag+service://tools/other"}}},
		},
		"_root_.generateenv.json": {
			{Directory: ".", Dependencies: []serviceBinding{{"db", "dag://#Tools.generatorDb"}}},
		},
		"nested.testenv.json": {
			{Directory: "nested", Dependencies: []serviceBinding{{"db", "dag://tools/nested"}}},
		},
		"nested.generateenv.json": {},
	} {
		data, err := os.ReadFile(filepath.Join(out, file))
		if err != nil {
			t.Fatal(err)
		}
		var got []executionEnv
		if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %s, %v; want %+v", file, data, err, want)
		}
	}
}

func TestExecutionDirectiveErrors(t *testing.T) {
	for _, op := range []string{"test", "generate"} {
		prefix := "//go:" + op + ":"
		for _, tc := range []struct{ line, want string }{
			{"container", "requires one non-empty value"},
			{"container other", "a.go:2"},
			{"dependency db", "requires a binding name"},
			{"dependency db one two", "requires a binding name"},
			{`dependency "" one`, "requires a binding name"},
			{`dependency "bad name" one`, "requires a binding name"},
			{`dependency db ""`, "requires a binding name"},
			{`dependency db "two words"`, "requires a binding name"},
			{`dependency db "unterminated`, "invalid quoted string"},
			{"dependency db other", "a.go:3"},
		} {
			t.Run(op+"/"+tc.line, func(t *testing.T) {
				first := directivesIn("a.go", []byte("package p\n"+prefix+"container one\n"+prefix+"dependency db one\n"))
				second := directivesIn("b.go", []byte("package p\n"+prefix+tc.line+"\n"))
				records := executionEnvs(append(first, second...), op)
				if len(records) != 1 || !strings.Contains(records[0].Failure, "b.go:2") || !strings.Contains(records[0].Failure, tc.want) {
					t.Fatalf("expected b.go:2 and %q in %+v", tc.want, records)
				}
			})
		}
	}
}
