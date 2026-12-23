> This Go module requires Dagger v1.0.0-beta.22 or later for selected collection
> arguments on checks.
> Each test receives the filtered package collection and reads its result from
> its package's own run. No self API call or Dang import aliases are needed.

# go

[Dagger](https://dagger.io) modules for Go tooling, written in the `.dang`
module language.

Go has one toolchain from one supplier, so `go` is one module and it lives at
the root of this repository, where it always has. The linters do not come from
that supplier and do not share its release dates, so they are their own modules
— over one shared library, in this repository.

```
github.com/dagger/go
├── go.dang           the main module, at the root: test, build, generate
├── gomod/            the shared library. No checks.
├── golangci-lint/    lint
├── staticcheck/      lint
├── gofmt/            format
└── .dagger/          development checks for the root module
```

## Install

`go` is the root module, so its address is the repository:

```sh
dagger install github.com/dagger/go              # test, build, generate
dagger install github.com/dagger/go/golangci-lint
dagger install github.com/dagger/go/staticcheck
dagger install github.com/dagger/go/gofmt
```

Installing `go` alone does not check formatting. Install `gofmt` separately
to enforce it with `dagger check` and apply it with `dagger generate`.

`gomod` is a library, not a tool. You depend on it when you write a module; you
do not install it to get checks.

## Scoping

`go` discovers **every** Go module in the workspace, and builds and generates in
each. It tests the modules `go test ./...` walks into: not those under a
directory named `testdata` or `vendor`, or starting with `.` or `_`, below the
directory you run `dagger` from. The linters discover every project — every
directory holding their configuration file — which a fixture can have too. Say
which roots you mean in `dagger.toml`:

```toml
[modules.golangci-lint.settings]
lint = ["**", "!docs"]
```

A bare pattern selects, a `"!"`-prefixed pattern excludes, and an exclude wins
whatever the order. `docs` means `docs` and every module below it; `**` and `*`
mean all of them; `["!**"]` means none. Other glob shapes are not interpreted.
`go` spells its two as `test` and `generate` rather than `lint`. Its `build`
setting uses the same rules, but selects main packages, by their directory
within each module or by their workspace path.

`test` also takes `./...`, its default: the modules `go test ./...` walks into.
Only the path elements below the directory you run `dagger` from count, as for
`go test ./...`: run from `testdata/x` or `.github/tool`, that module is
tested. A name selects its path whatever it is called, so `["./...",
".github/tool"]` adds one hidden module, and `["**"]` tests every module. A list
of only exclusions starts from `./...`: `["!docs"]` is the default without
`docs`.

## The modules

### `go`

| Function              | Description                                                   |
| --------------------- | ------------------------------------------------------------- |
| `modules`             | Filtered Go module collection; use `list` to read its items.    |
| `module`              | The module containing a workspace path.                       |
| `generators`          | Generators in the workspace, keyed by directory.              |

On a package: `tests`, `binary` and `platforms`.

On a generator: `generate`.

On a module: `packages`, `test`, `generate`, `skip-test`, `skip-generate`,
`has-generate-directives`, `generate-directories`, `base`, `include`,
`include-base`, `include-discovered`, `source`, `test-data`.

#### Workspace inputs

Test checks and generators use prepared file views. They do not receive
`Workspace`. The package collection prepares the test inputs, and the generator
collection the generation inputs. Test and generation commands run only during
evaluation.

Discovery still scans Go files across the workspace. A Go edit can therefore
select checks in other modules. Build and module-level helpers still receive Workspace.

#### Settings

| Setting               | Meaning                                                       |
| --------------------- | ------------------------------------------------------------- |
| `version`             | Go version for every module, instead of each one's `go.mod`.  |
| `base`                | Base image for Go containers.                                 |
| `includeExtraFiles`   | Extra workspace files to mount, as include patterns.          |
| `test`                | Module roots to test (see [Scoping](#scoping)).               |
| `generate`            | Directories to run `go generate` in (see below).              |
| `build`               | Main packages to build, by module-relative or workspace path. |
| `buildFlags`          | Extra flags for `go build` only.                              |
| `goflags`             | `GOFLAGS` in every Go container.                              |
| `mountPath`           | Where the workspace is mounted in Go containers.              |

`base` must carry a Go toolchain and any C/C++ dependencies the modules need.
otelgotest is installed into it unless it already has one. It supplies its own
toolchain, so `version` is ignored alongside it and recorded in `warnings`.
A `base` whose user is not root works: the build's own steps run as root, and
each package's tests run as the base's user. With no `base`, tests run as an
ordinary user, as on a laptop or a GitHub runner: `runner`, uid and gid 1001,
with `HOME=/home/runner` and the source it runs in copied owned by that user,
so that a test can write beside its files. The builds still run as root, and a
custom `base` keeps the user it is set to, root included.

`goflags` is passed as-is, e.g. `-tags=extended,withdeploy`. Flags that take a
value must use the `-flag=value` form, as Go requires inside `GOFLAGS`.

The default image has no C compiler, and `-race` needs cgo. When `goflags` asks
for `-race`, the default image's containers get one (Alpine's `build-base`); so
do the builds when `buildFlags` does, which `go test` does not read. The last
`-race`, `--race` or `-race=<bool>` decides, as for Go. Nothing else changes,
and a custom `base` brings the compiler it needs.

`mountPath` defaults to `/src`, whatever the workspace is called, so the same
source builds once whichever directory or repository name it comes from. Set it
when tests expect the repository name in their working directory, e.g.
`/src/hugo`. It must be absolute.

#### Packages

`modules` is a collection keyed by module root (`go-module`). Each module's
`packages` collection is keyed by package directory relative to the workspace
root, e.g. `sdk/go/cmd/dagger`, which adds a `go-package` dimension. A directory is a package key when it has something to
do: tests to run, a `main` package to build, or `go:generate` commands to run.
Each package's tests are a collection too, keyed by function name, which adds
`go-test`. A package has no generator: those are a collection of their own (see
[Generate](#generate)).

```console
$ dagger list go-packages -a
$ dagger check --go --test --go-package=sdk/go
$ dagger check --go --test --go-test=TestConnect
$ dagger check --go --test --go-package=sdk/go --go-test=TestConnect
$ dagger generate --go --go-generator=sdk/go/internal/gen
$ dagger check -l --all --go -f=cli     # one ready-to-run command per test
```

`--test` alone also selects every other module's check named `test`; `--go`
narrows it to this one. The linters key their collections by project, as
`--golangci-lint-project` and `--staticcheck-project`. `dagger check --help`
lists the flags in effect.

Packages are found in the Go modules at or below the workspace cwd, plus the
enclosing module when the cwd is inside one, so `dagger -W ./sdk/go check`
scopes every tool to that module without a flag. Use `--go-module=sdk/go` to
select a module explicitly. `modules` retains the include/exclude and skip
options. Read the selected modules as an array with `modules(...).list`.
Pass `findUp: false` to `module` when the path is already a module root.
An explicit module's `packages` lookup is independent of the workspace cwd.
Packages are accessed through their module, for example:
`go.modules(ws).get(key: "sdk/go").packages(ws)`.
There is no root `go.packages` API. To operate across modules, select each
module's packages explicitly. Generators are the other way round:
`go.generators(ws)` is one collection for the workspace, scoped to the same
modules as `modules`, and `--go-module` and the options of `modules` do not
narrow it.

#### Tests

Copy the link that your Dagger CLI lists for the service or container.

```shell
dagger list services -a -f=link
dagger list containers -a -f=link
```

For example, if the CLI lists `dag://#InternalDev.postgres`, put this
directive in a Go file in the package that needs PostgreSQL.

```go
//go:test:service postgres dag://#InternalDev.postgres
```

The tests can connect to `postgres:5432` if the service listens on port
5432. The first argument sets the hostname. The second identifies the
service. Configure the database, user and credentials in the service and
your test setup. The directive only connects the service.

To run the tests in a different container, add a separate directive.

```go
//go:test:container dag://#InternalDev.testEnv
```

Dagger beta.31 and beta.32 list path links. On those versions, use
`dag+service://internal-dev/postgres` and `dag+container://internal-dev/test-env`
for the same examples. Dagger also accepts path links on `main`.

You can use either directive alone or both together. Dagger builds test
binaries with the module's usual Go toolchain. Only the selected package's
test binary runs in the specified container. The container must have a shell
and support that binary. It can omit Go. Dagger supplies `otelgotest` if
the container lacks it. Each package runs independently.

Both directives also accept image references. A service image must have a
default command.

```go
//go:test:container docker.io/library/busybox:1.37.0
//go:test:service web docker.io/library/nginx:1.28.0-alpine
```

Use one `:service` directive per hostname. Identical declarations in the same
directory count once. Conflicting containers or addresses for the same
hostname cause an error that identifies both declarations. The directives
apply to the directory that contains them. A child directory has its own
settings. Run the tests with `dagger check --go`. Plain `go test` ignores
these directives.

##### How checks run

Each selected test has its own check. A check asks its package, taken from
the selected packages, for `testResults`: that package's test binary, run once
under `otelgotest -json`, with a report of its selected tests, and reads its
own result from them. On an engine that passes a module's own objects to its
functions by ID, every check of a package asks for the same results, which the
engine makes once and shares, so the engine requests a check makes don't grow
with its module. On an engine that doesn't, each check plans its package's run
itself, and the engine runs its commands once. A package's run builds its test
binary together with those of the module's other selected packages that have
tests, in one call that every package of the selection shares, and then runs
only its own binary. It reads the other packages' directories from the
selection. Separate modules use separate commands and their own toolchains.

The package's run streams its JSON report through an indexer once. Each check
reads one result file, so total report size is independent of `File.contents`
limits. A test's failure message keeps the last 32 KiB of each diagnostic
stream and marks truncated output; the full report remains in the package's
execution container when its tests pass. A package that fails to build gives
each of its selected tests the build's diagnostic instead.

A package whose tests passed is not run again: the engine keeps its run. A
package with a failing test is run again by the next session that asks for its
results, such as a rerun of the failed check. The run exits with the test
binary's status, or with 1 when the binary exited 0 and go-test-report found a
selected test failed, and the engine keeps no failed exec, nor its container
and report. The failed run's results are read from what it printed, a report
of the failed tests that is cut to fit: a failure message that was cut ends in
"[remaining diagnostics omitted]", and one that was dropped says that its full
output is in the test's log in the trace. The results belong to the session.
When a package has more failed tests than that report can list, every check of
the package fails with "too many failed tests to report", and with a report
that can't be read, with the exit status and the end of the stderr.

A rerun runs the package again, but a check that passed before can be kept as
it is: in a workspace with a content identity, such as a Git ref, the engine
keeps a passing check by its inputs, whichever other checks of its package
failed, so that check reports its earlier pass whether or not its test passes
in the new run. A host workspace has no such identity, and its checks read the
new results. So in a Git-ref workspace tests whose outcome depends on
something outside the check's inputs, such as two tests that claim the same
resource, can leave every check of a package passed over several runs although
no run passed them all.

The checks read the filtered package and test collections. Only the packages
that hold a selected test build and run, so the module's other packages do
not. Their test binaries are normally built together in one call for the
module, as `go test` builds the packages on its command line, and a package's
tests start once that call has given every package its binary or its build
failure. With gccgo, or when the call fails as a whole, as when a package can't
load, each package is built alone. A package with tests selected out gets an
anchored `-run` pattern of its own selected tests; a package with none selected
out runs whole. A test name in two packages selects both; `--go-package`
narrows that selection.

A check that reads the new result fails if its test failed. A package that
fails to build fails its selected tests. Failed `TestMain` setup or teardown and failures from undiscovered tests
also fail that package's selected checks. A selected test that did not run
fails, saying so: one in a package that passed without it, or one after the
failure that stopped its package, as `-failfast` does. The exception is a
package whose test binary exits 0 without printing `PASS` and without running
a test, as one does whose `TestMain` skips it without calling `m.Run`: `go
test` passes the package, and so do its selected tests. When `m.Run` is called
and finds no test to run, they fail. Each package runs its own binary, so a
failure in one package doesn't stop another's tests. Test failure messages
include subtest output. Otherwise, passing tests in other
packages still pass. Logs and test spans belong to the check that starts its
package's run; the package's other checks share its result.

`GoTests.test` remains a manual package helper, without a check marker. It does
not replace individual checks. There is no `.batch` namespace.

Test names come from searching the package's `_test.go` files for
`func TestXxx(t *testing.T)`, `func FuzzXxx(f *testing.F)` and
`func ExampleXxx()`, so listing them runs no tests: only the shared source
scan and, with a custom `base`, one `go env` in it. A file counts when Go's
build rules accept it for the engine's platform with the build tags of
`goflags` (and `-race`'s), the Go version and no cgo unless `-race` adds a
compiler, the settings the default containers run tests with. With a custom
`base`, they are the toolchain, cgo and `GOFLAGS` its own `go env` reports,
read once; a base that lets Go switch
to a newer toolchain for a module can still run tests constrained to that newer
release unlisted. An example counts only with an output comment, as `go test`
runs no other.
`TestMain`, `testdata`, vendored packages and nested modules are left out. A
selected test that `go test` does not run after all fails, saying so, rather
than passing, unless its package's test binary exited 0 without printing `PASS`
and without running a test, as `go test` passes that package. A module
outside the `test` selection offers no tests.

`test` on a module is a plain function rather than a check, so that `dagger
check` does not run the same tests twice.

#### Binaries

`binary` on a package returns its binary for the engine's platform. Only a
`main` package selected by the `build` setting has one; any other package
fails, naming itself. The `GoPackages.binary` helper compiles the selected
`main` packages in that module, skips the rest, and returns one directory of
binaries. Combine module outputs explicitly when building across modules.

A binary is named as `go build` names it: after the last element of the
package's import path, or the one before when that is a major version such as
`v2`. A module's root package takes its name from the module path in `go.mod`.
Names can collide, as `cmd/foo` and `tools/foo` both build `foo`: the `binary` helper refuses such a pair and names both packages, while a single package's
`binary` does not mind.

A directory is a `main` package when one of its own non-test `.go` files says
`package main`, so listing them runs no container. Files with an `ignore` build
tag, usually `go generate` scripts, are left out, as are `testdata`, nested
modules and names starting with `.` or `_`. Other build constraints are not
evaluated: a package whose files are all for another platform is listed, and
building it fails.

The `build` setting selects `main` packages with the [Scoping](#scoping) rules.
A pattern matches a package's directory within its module, in every module, or
its workspace path: `["cmd/**", "!cmd/internal"]` keeps `cmd` and its
subdirectories except `cmd/internal` in each module, and `["!vendor"]` drops
every main package in the modules under `vendor`.

`buildFlags` are passed to `go build` as separate arguments, after `goflags`
has applied through `GOFLAGS`, so a value may contain spaces:
`["-trimpath", "-ldflags=-s -w -X main.version=dev"]`. Tests and `go generate`
never see them. Every package in every module gets the same flags. `-v`, here
or in `GOFLAGS`, is accepted and builds the same: its package names are not
printed.

#### Platforms

A package's `platforms` are keyed by `GOOS/GOARCH`, and every pair the pinned
Go toolchain supports is a key (`gomod`'s `go-platforms`). Each platform's
`binary` is the package's binary cross-compiled for it, in the native
container with `GOOS` and `GOARCH` set; nothing is emulated. Windows binaries
end in `.exe`.

The `GoPlatforms.binary` helper returns one subdirectory per platform, e.g.
`linux-amd64/`, `windows-amd64/`:

- With no platform selected, it builds for the engine's platform only, e.g.
  `linux/arm64`.
- With platforms selected, it builds for exactly those.

The helper tells the two apart by its delta: an unnarrowed collection means no
platform was asked for. So selecting every platform explicitly looks the same
as selecting none, and builds only the engine's. A single platform's `binary`
has no such default; it builds for its own key.

`binary` returns artifacts and is not a check. A `main` package that stops compiling is
caught by `golangci-lint` and `staticcheck`, which type-check every package.

Tests and `go generate` always run natively. cgo is off when cross-compiling
unless `base` brings a C cross-toolchain; some ports, such as `ios/*`, need
one. A module whose toolchain predates a port fails with Go's own error.

#### Generate

`generate` patterns are relative to the workspace root, whatever the cwd, and
use Dagger glob syntax: `*`, `?` and character classes match within a path
segment, and `**` matches zero or more segments.

- A literal path selects only that directory, even if it is a module root.
  `.` selects the workspace root only.
- `internal/**` selects `internal` and everything below it.
- A `!` prefix excludes, and exclusions always win.
- An empty list, or one with only exclusions, starts from every directory.
- The default `["**"]` reaches directories in nested modules.

For example: `["sdk/go/engineconn", "internal/**", "!internal/fixtures/**"]`.

`go generate .` runs in each selected directory that has a generator command;
`go:generate:include` alone is not one. Each such directory has a generator,
`generate`, and its `stale` check, in the `generators` collection: one
collection for the whole workspace, keyed by the directory relative to the
workspace root, which adds a `go-generator` dimension. A directory with no such
command, or one the `generate` setting leaves out, has none, so nothing is
generated, and no check compares an empty change, for it.

```console
$ dagger list go-generators -a
$ dagger generate --go --go-generator=sdk/go/internal/gen
```

A generator's `generate` runs against the committed source, alone: it does not
see what the generators of other directories write. Collection-level `generate`
is an ordinary helper; it does not replace item generators. Calling that helper
explicitly runs its selected directories in lexical order within each module,
each seeing the preceding output. Modules run independently, each from its own
source, and their changes are merged: a generator of a parent module that
changes a file of a nested module keeps that change next to the nested module's
own, and a merge conflict between two modules' changes fails the call.
Use an explicit coordinating call when generators require an order.

Generators can select a container and bind services independently of
tests. The [test directive rules](#tests) also apply to generators.
The generator container must have Go.

```go
//go:generate:container dag://#InternalDev.generateEnv
//go:generate:service postgres dag://#InternalDev.postgres
//go:generate go run ./cmd/schema
```

Without `//go:generate:container`, generators use the module's base
container. When you run directories in sequence, consecutive directories
with the same container and service bindings share container state. If
either changes, Dagger carries the workspace files into a fresh container.

A generator's own `generate` fails when the scan could not read its module,
naming the file, while the collection's `generate` helper skips that module (see
below). Every directory of such a module that may have a generator is listed, as
that is all the scan can tell.

Tests run with a nested Dagger engine, so a suite that drives Dagger works.

### `golangci-lint`

| Function     | Description                                   |
| ------------ | --------------------------------------------- |
| `projects`   | Projects discovered from the workspace, as a collection. |
| `project`    | The project containing a workspace path.      |
| `module`     | The Go module containing a workspace path.    |
| `version`    | The bundled golangci-lint version.            |

A project is a directory holding `.golangci.yml`, `.yaml`, `.toml` or `.json`,
and it lints everything below that no nested configuration claims: each Go
module below it, and the part below it of a module that encloses it. A
directory with no configuration above it is not linted, and a configuration
with no Go code around it is not a project.

On a project: `modules` and `lint` (a `@check`). A project runs golangci-lint
once per Go module it covers, with that module's toolchain, and golangci-lint
finds the project's configuration by its own lookup. Projects the `lint`
setting skips are left out of `projects` unless `includeSkipLint` (for
staticcheck, `includeSkipped`) is true; `project` still reaches one, and its
`lint` does nothing. For both linters, artifact discovery runs each project's
`lint` check. `projects(...).lint(ws)` is an ordinary helper for explicitly
linting the selected projects; it does not add another artifact check.
For compatibility with older collection engines, call each selected item with
`projects(...).get(key: path).lint(ws)` and evaluate the returned check. Older
engines expose the explicit collection helper as `.batch.lint(ws)` instead of
`.lint(ws)`; that helper now returns `Void`, so it must not be wrapped as a
`Check`. Both linter development suites use the per-project API, shared by both engine
versions.
Both linters name their check `lint`, so `dagger check --lint` runs
them together and `--golangci-lint --lint` runs this one; select projects with
`--golangci-lint-project=PATH`.

`version` is the linter release, pinned to 2.15.0 by digest, and `goVersion` is
the Go toolchain — chosen independently, because the binary is copied out of
its image onto that toolchain. A C/C++ toolchain is present, since cgo
dependencies need one during typecheck.

Both linters take `base`, `goVersion`, `includeExtraFiles` and `lint` settings
that work as `go`'s do, except that `lint` selects project roots. A `base` must
carry a Go toolchain and any C/C++ dependencies; the linter is installed into
it unless it already has one, and `goVersion` is ignored alongside it and
recorded in `warnings`. Each linter's
configuration files are mounted with their directory structure, so its normal
config lookup applies. Use `includeExtraFiles` for files the linter reads that
the Go patterns miss, such as generated inputs or non-Go embedded assets.

### `staticcheck`

| Function     | Description                                   |
| ------------ | --------------------------------------------- |
| `projects`   | Projects discovered from the workspace, as a collection. |
| `project`    | The project containing a workspace path.      |
| `module`     | The Go module containing a workspace path.    |

By default, only directories with a `staticcheck.conf` start projects.
With no configuration, Staticcheck runs no checks. To also lint Go packages
outside configured projects, enable `includeUnconfigured` (default `false`)
in `dagger.toml`.

```toml
[modules.staticcheck.settings]
includeUnconfigured = true
```

Each module with uncovered packages gets a project at its root that uses
Staticcheck's defaults. Nested configurations keep their own projects and
inherit parent settings. Skipping a nested project with `lint` also leaves
its packages out of the parent run.

Run `dagger check --staticcheck` for all selected projects or
`dagger check --staticcheck-project=.` for the workspace root project.

`version` is the Staticcheck release, built once with `go install` in a pinned
Go container, or in the module's own when its Go is newer, and `goVersion` is
the Go toolchain. Test files are analyzed; tests are not executed.

### `gofmt`

`modules` discovers Go modules by `go.mod` at or below the working directory
and includes the enclosing module. Each has one `generate` generator keyed by
its workspace-relative root. A root module with several packages and a nested
module in `sdk/go` has just two keys, `.` and `sdk/go`. No tool configuration
file is needed.

Each generator runs plain `gofmt -w .` from the module's Go toolchain. It
walks all directories, including `testdata`, hidden and `_`-prefixed directories,
and formats every `.go` file whose name does not start with a dot. This includes
tests, generated code and files excluded by build constraints. It skips the
module's root `vendor/` and stops at every nested `go.mod`, even when the
nested module is excluded. A module at or inside a containing module's root
`vendor/` keeps its collection key, but `gofmt` never formats or flags its
files, even when the containing module is excluded.

It preserves symlinks and formats a linked file only at its own path, when
that path is covered by a selected module.
It never runs `goimports`, `gofmt -s` or `go generate`.

| Setting | Meaning |
| ------- | ------- |
| `format` | Module roots to format, default `["**"]`. See [Scoping](#scoping). Only selected roots appear in generator and stale check listings. |
| `excludePaths` | Files and subtrees to skip within selected modules. Uses workspace-relative Dagger exclusion globs and defaults to `[]`. |
| `goVersion` | Override the Go version from each module's `go.mod` for all modules. |
| `base` | Supply a container with its own Go toolchain and `gofmt`. This overrides `goVersion`, which is then recorded in `warnings`. |

This `dagger.toml` example selects Go 1.26 and excludes the modules under
`examples`. Within the remaining modules it skips versioned documentation and
one fixture while continuing to format and check the other Go files.

```toml
[modules.gofmt.settings]
format = ["**", "!examples"]
excludePaths = ["docs/v*/**", "sdk/go/testdata/broken.go"]
goVersion = "1.26"
# To supply your own toolchain, replace goVersion with this setting.
# base = "golang:1.26-alpine"
```

Path globs start at the workspace root, including when you explicitly select
a module or call it from a subdirectory. The example matches files under
`docs/v1/` and the fixture at exactly `sdk/go/testdata/broken.go`.
Gofmt applies these globs after discovering modules and assigning files to
their owning module. A selected module with every eligible file excluded
keeps its key and passes its stale check.

Run these commands from the workspace root. Dagger v1.0.0-beta.32 prefixes
generated paths with the working directory when run from a subdirectory.
Select one module with `--gofmt-go-module=PATH`, or omit that flag to format
all selected modules.

```console
$ dagger list generators --gofmt -a
$ dagger call gofmt modules --include-skipped keys
$ dagger generate --gofmt --gofmt-go-module=sdk/go --no-apply
$ dagger call gofmt modules get --key=sdk/go generate changeset as-patch contents
$ dagger generate --gofmt --gofmt-go-module=sdk/go -y
$ dagger check --gofmt --gofmt-go-module=sdk/go
```

Use `--include-skipped` on `modules` to inspect keys excluded by `format`.
Calling `generate` on one of those keys returns an empty changeset.

`--no-apply` previews the changed paths and line counts. The `as-patch` call
shows the full diff. On Dagger v1.0.0-beta.32, omit `changeset` from that call.
Use `-y` to apply the changeset.
Dagger's built-in stale check fails and shows the diff without writing files
when formatting is due. After applying, another preview is empty and the
check passes. A syntax error in a covered file fails both generation and
checking and names the file. An excluded fixture may contain invalid Go.

### `gomod`

The shared library. It has no checks of its own and never will — two modules
with a check for the same tool would run that tool twice.

| Function            | Description                                                 |
| ------------------- | ----------------------------------------------------------- |
| `modules`           | Modules discovered from the workspace's go.mod files.       |
| `module`            | The module containing a workspace path.                     |
| `at`                | A module root taken as given, with no workspace consulted.  |
| `setting-patterns`  | Selection patterns, repaired for older beta engines.        |
| `go-container`      | A Go toolchain container at a version, with the shared caches. |
| `tool-builder`      | The pinned container tool binaries are built in.             |
| `go-platforms`      | Every `GOOS/GOARCH` the pinned toolchain can target.         |
| `host-platform`     | The engine's platform as `GOOS/GOARCH`.                      |
| `with-tool`         | Install a tool binary, unless the container has one.        |
| `with-warnings`     | Announce ignored settings as container steps.               |
| `default-go-version` | The version used for a module that declares no `go` directive. |
| `scanned-module-roots` | The directories the scan accepts as Go modules.          |
| `scan`              | The raw workspace scan, as a directory.                     |
| `with-go-caches`    | A container with the shared Go download and build caches.   |

On a module:

| Function                | Description                                                   |
| ----------------------- | ------------------------------------------------------------- |
| `selected`              | Whether selection patterns choose this module root.           |
| `include-discovered`    | Patterns found by scanning directives and local replaces.     |
| `include` / `source`    | What this module mounts, as patterns and as a directory.      |
| `test-directories`      | Directories holding Go test files.                            |
| `generate-directories`  | Directories holding a `go:generate` command.                  |
| `scan-error`            | Why this module could not be scanned, or null.                |
| `include-base`          | The built-in Go source patterns, module-scoped.               |
| `go-version`            | The Go version this module's `go` directive asks for.         |
| `subpath` / `test-data` | Path and testdata mechanics.                                  |

## Choices worth knowing

**The tool types stay duplicated; the mechanics do not.** Each module returns
its own `GoModule`, because that type is what its callers see and each tool has
its own fields and verbs to hang on it. Dang also cannot yet name a
dependency's non-root type. So each `GoModule` holds a path and forwards
discovery, selection and source policy to `gomod`.

**One source scan for the whole workspace.** `gomod` builds the
`helpers/go-includes` scanner in a pinned Go image that depends on nothing
about the caller or the module root, so three tools with three different base
images still produce one identical container. The engine builds it once, runs
it once, and each module reads its own slice of the output. Before, each of the
three modules carried its own copy of that program and ran its own scan.

**The Go toolchain comes from the module, not from the tool.** With nothing
set, each module is checked with the toolchain its own `go.mod` asks for. Each
module runs in its own container anyway, so there is no need to find one
version that suits the whole workspace.

| | |
| --- | --- |
| `go 1.26.1` in a module | `golang:1.26-alpine` — the minor series, always its newest patch |
| `go 1.27.0` to `go 1.27.3` | the pinned `golang:1.27-alpine` digest, which is Go 1.27.3 |
| `go 1.27.4` in a module | `golang:1.27.4-alpine` — newer than the pinned digest, so the exact patch |
| `goVersion: "1.26.1"` | `golang:1.26.1-alpine` — set explicitly, used as written |
| no `go` directive | `gomod`'s `default-go-version` |

Outside the pinned series, the series rather than the exact patch, because a
`go` directive is a minimum and a `go.mod` bumped to a patch with no image yet
would otherwise stop the module being checked at all. In the pinned series, a
directive the digest satisfies keeps it, so those modules share one image; a
newer one gets its exact patch, because the image sets `GOTOOLCHAIN=local` and
an older Go refuses the module. The root reports `null` for `version`/`goVersion`,
since the answer varies per module; ask a module what it resolved to.

**A tool is never built in an older module's container.** golangci-lint's
binary is copied out of its pinned image; Staticcheck and otelgotest are built
once in a pinned Go container. A module on an older Go would otherwise fail to
build the tool, and the error would be about the tool rather than the module.
Staticcheck type-checks the standard library of the toolchain it runs under,
and cannot read one newer than the Go it was built with, so a module on a Go
newer than the pinned one gets Staticcheck built with its own.

A tool is installed only when the container does not already have it, so a
`base` carrying its own build — an instrumented one, say — keeps it. `version`
therefore says *what to install if needed* and composes with `base`.

`base` brings its own toolchain, so `version`/`goVersion` is ignored alongside
it rather than refused — no setting needs editing to say what the base already
says. Each ignored setting is listed in `warnings` and announced as a step in
the container, since Dang has no diagnostics channel of its own.

**A directory with a `go.mod` is not automatically a module.** Discovery
reports a module root only when its `go.mod` carries a module line,
and when the module holds Go files that Go itself would look at — not only ones
under `testdata/` or a `.`/`_` directory. Everything else is left out, because
handing it to a tool yields a complaint about the tool rather than about the
directory: golangci-lint errors on a module with no packages, and no Go command
accepts a `go.mod` with no module line. `module` and `at` still reach one, so a
caller that spells out a path gets that path, and an unparseable `go.mod` still
says what is wrong with it. `gomod`'s `scanned-module-roots` is the scanner's
view of the same list, and its suite asserts the two agree.

**Listing never runs the scanner.** Which roots are modules, and which tests a
module has, are answered from the workspace directly: `findRoots`, a read of
each `go.mod`, globs and `Workspace.search`. The scanner builds and runs only
when something needs a module's sources, so `dagger check -l` and
`dagger list` pay for neither.

The line is "no Go files", not "no packages after build constraints". A module
whose files are all constrained out is still a module, and the toolchain's
message about it names the module already.

**A module the scan cannot read fails alone.** One scan serves every tool in
the workspace, so a module with an unreadable `go.mod` or a Go file whose
imports will not parse records the reason against itself and the pass carries
on. A syntax error after a file's imports is the compiler's to report, as with
`go build`: the scan parses no further than the imports. Anything that needs
that module's sources raises the reason, which names the file; everything else
is unaffected. Test checks report their own failures. The manual `generate`
helper can ask each selected module whether it holds generators and receive an
answer rather than an error. Failing the
whole scan instead would let one bad file stop every check in the repository,
including for modules you had excluded.

**Discovery errors name the file.** `go: error reading go.mod: missing module
declaration`, from whichever container happened to run first, is not something
you can act on. The scan catches the same fault and says
`vendored/go.mod: missing module declaration`, and an unresolvable local
`replace` points at the line that declares it.

**Scan flags mean what they say.** A bare scan follows `go:embed` and local
`replace` directives, and the modules of a `go.work` that the modules it has
reached import, as the go command resolves them without a `replace`. `--test`
also follows `go:test:include`, and `--generate`
also follows `go:generate:include` and the modules a `go:generate go -C`
reaches. Each flag also collects its own `:container` and `:service`
directives. A lint run asks for neither, because golangci-lint and Staticcheck
type check the code rather than run it.

**Selection is one syntax, asserted in one place.** `gomod`'s suite owns the
selection matrix; each tool's suite asserts only that its own settings reach
it.

**Fixtures are shared where they are the same.** `testdata/` and `fixtures/` at
the root serve every module, with a `.golangci.yml` in the ones golangci-lint
lints. A tool keeps its own only when the fixture is specific to it —
`golangci-lint/testdata/projects` fails under any configuration but the one
each part is meant to get, and `golangci-lint/testdata/go-module-lint-fail`
does not compile, so neither can live where `go`'s module test helper would find it.

## Known problem: only one failure is reported

An explicit collection lint call over three failing projects reports one failure,
not three. These helpers aggregate results into a directory and sync it, and the first error
stops every later report; you repair one project, run again, and find the next.
`go` reads the shared JSON report separately for each test check, so each failed
test has its own result.

The obvious repair for the lint modules — collecting exit codes rather than
merging outputs — does report all three, but it loses the parallel run. Dang
has no structured concurrency primitive of its own, so this should be repaired
once, in Dang, rather than twice here.

## Development

The Go changes can be checked with:

```sh
dagger check -m .dagger/modules/go-dev
```

The Go selection checks require the PR 14802 collection API. The linter suites
use per-project calls supported by both collection APIs.

The root `dagger.toml` installs `go`'s suite as the entrypoint and each other
suite under a `<tool>-checks` key, which prefixes its checks. Every module needs
v1.0.0-beta.15 or later, the first release with collections and the
`Workspace.resolve` that `//go:generate:container` uses.

One suite, or one check, at a time:

```sh
dagger check -m .dagger/modules/go-dev            # the root go module
dagger check -m gomod/.dagger/modules/e2e         # the shared library
dagger check -m golangci-lint/.dagger/modules/e2e
dagger check -m staticcheck/.dagger/modules/e2e
dagger check --gofmt-checks                      # gofmt/.dagger/modules/e2e

dagger check -m gomod/.dagger/modules/e2e scan-check   # or one check by name
```

`testdata/` and `fixtures/` hold the modules the suites run against. Several of
them fail on purpose — a failing test, a lint diagnostic, a module with no
packages — and the suites assert those failures, so repairing a fixture would
be a hole in the coverage rather than a repair.

## Relationship to the standalone modules

`github.com/dagger/golangci-lint` and `github.com/dagger/staticcheck` came
first and still work. The modules here are the same tools rebuilt on the shared
library, so they gain what it gives every module: one notion of a module root,
one selection syntax, one source scan shared across every tool in the
workspace.

Two differences are worth knowing before you switch:

- By default, both linters root projects at configuration files and skip
  repositories without one. Staticcheck's `includeUnconfigured` setting also
  lints Go modules with packages outside configured projects. See the
  [Staticcheck example](#staticcheck).
- `skipLint` no longer takes a workspace. It never read one; selection is a
  question about a path.
- A bare scan no longer implies test inputs. The standalone modules were
  embed-only in practice, so this changes nothing about what they mounted, but
  the flag now says so.

### Filtered-view regression

The `selected-*` checks in `go-dev` cover multiple modules and packages, excluded
tests, isolated test failures, teardown failures, undiscovered test failures,
and build failures in packages with and without test checks. They run as part
of the normal Go development suite:

```sh
dagger check -m .dagger/modules/go-dev 'selected-*'
```

Run the suite with Dagger v1.0.0-beta.22 or later. Each check creates its fixture
with Dagger directories and invokes the engine-provided, version-matched CLI in
an isolated session. This exercises the engine's active selection; direct Dang
collection calls do not apply that view. No host Python or Bash harness is needed.
