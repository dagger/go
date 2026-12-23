# Repository conventions

One repository, one module per directory, with `go` at the root:

- `go.dang` — the main module. Test and generate.
- `gomod/` — the shared library: module discovery, selection, source policy,
  and the `helpers/go-includes` scanner. It never gets `@check` functions.
- `golangci-lint/`, `staticcheck/` — tool modules, each with its own checks.
- `gofmt/` — optional formatting tool. Each Go module gets a generator and
  Dagger's built-in stale check.
- `testdata/`, `fixtures/` — fixture modules shared by every suite. Several
  fail on purpose. A tool keeps its own fixture only when it cannot live here.
  Two are not modules at all — `testdata/go-module-empty` holds no Go files and
  `fixtures/go-module-unreadable` has a `go.mod` with no module line — and the
  suites assert that discovery leaves them out. Do not add selection exclusions
  for them: an exclusion would hide a regression in that filtering.

Each module is checked with the Go toolchain its own `go.mod` asks for, unless
`version`/`goVersion` says otherwise — or `base`, which supplies its own and so
makes those settings ignored, recorded in `warnings`, rather than refused.
`gofmt` comes with the selected toolchain. Linter binaries come from `gomod`'s
pinned `tool-builder`, never built in the module's own container — except
Staticcheck for a module on a newer Go than the
builder's: Staticcheck cannot read a standard library newer than the Go it was
built with. `gomod.withTool` installs one only when the container does not
already carry it.

Mechanics belong in `gomod`. Each tool keeps its own `GoModule` type, holding a
path and forwarding to the library, because Dang cannot name a dependency's
non-root type and because the type is that tool's public API.

When changing a module, always make sure the tests are up to date.

To run tests: `dagger check` runs all five suites, because each is installed in
the root `dagger.toml`, with go-dev as the entrypoint.

One suite, or one check, at a time:

```sh
dagger check -m .dagger/modules/go-dev            # the root go module
dagger check -m gomod/.dagger/modules/e2e         # the shared library
dagger check -m golangci-lint/.dagger/modules/e2e
dagger check -m staticcheck/.dagger/modules/e2e
dagger check --gofmt-checks                      # gofmt/.dagger/modules/e2e

dagger check gomod-checks:scan-check
```

A new suite is installed under a `<tool>-checks` key: the key is what prefixes
its checks, and `e2e` would kebab-case into `e-2-e`.

Use Dang v2.4.1 to format the repository. Dang v2.3.0 cannot parse
`err: Error!` in the gofmt suite, and v2.5.0 treats the shell expression
`${0%/*}` in `gomod/main.dang` as Dang interpolation.

`dang fmt -w go.dang gomod/main.dang golangci-lint/main.dang
staticcheck/main.dang gofmt/main.dang .dagger/modules/go-dev/main.dang
gomod/.dagger/modules/e2e/main.dang
golangci-lint/.dagger/modules/e2e/main.dang
staticcheck/.dagger/modules/e2e/main.dang
gofmt/.dagger/modules/e2e/main.dang`
