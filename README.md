# plaid-lint

[![Go Reference](https://pkg.go.dev/badge/github.com/conductorone/plaid-lint.svg)](https://pkg.go.dev/github.com/conductorone/plaid-lint)

`plaid-lint` is a Go linter CLI compatible with `golangci-lint` v2 config and command shapes, backed by an incremental analysis engine tuned for large workspaces.

It reads `.golangci.yml`, `.golangci.yaml`, or `.golangci.json` automatically and supports the familiar `run`, `linters`, `version`, `cache`, `config`, and `help` subcommands.

## Install

Install from source:

```sh
go install github.com/conductorone/plaid-lint/cmd/plaid-lint@latest
```

Source builds require Go 1.27.3 or newer. CI and release builds use the
version in `go.mod`; the Bazel SDK pins use the same version.

Unit mode supports Go 1.27 compiler export data (format v5) through
`golang.org/x/tools` v0.50.0, including dependency types and analysis facts.

Build locally:

```sh
go build -o ./plaid-lint ./cmd/plaid-lint
```

Run with Docker after an image has been published:

```sh
docker run --rm -v "$PWD":/src -w /src ghcr.io/conductorone/plaid-lint:latest run ./...
```

## Usage

Run against the current module:

```sh
plaid-lint run ./...
```

Inspect the resolved linter set:

```sh
plaid-lint linters --json
```

Manage the local cache:

```sh
plaid-lint cache status
plaid-lint cache clean
```

Output format selection uses `--out-format` and supports `text`, `json`, `sarif`, `checkstyle`, `codeclimate`, `junit-xml`, `tab`, `html`, and `teamcity`.

## Query scope checks

`queryscope` is a built-in, syntax-only analyzer for query builders that
require an explicit scope predicate for selected methods. It does not import
or depend on the query-builder implementation. Enable it and describe the
builder's source-level scoping evidence:

```yaml
linters:
  enable: [queryscope]
  settings:
    queryscope:
      unscoped-methods: [CountStar]
      scoped-methods: [SelectCol]
      scoped-two-arg-string-methods: [Select, Count]
      scope-predicate-methods: [Where]
      scope-field-names: [TenantId]
      scope-string-substrings: [tenant_id]
      opt-out-method-contains: [IgnoreScope]
      opt-out-methods: [WithDangerousCrossScope]
      query-parameter-type-names: [Select]
      scoped-method-min-args: {With: 3}
      ignore-directive: queryscope:ignore
```

The analyzer reports an `unscoped-methods` call unless the enclosing function
also contains configured scope evidence. It is intentionally function-local:
when a function receives a configured query type as a parameter, it is treated
as a caller-scoped wrapper. `//queryscope:ignore <reason>` is the documented
last-resort escape hatch.

## Unit Mode (build-system actions)

`plaid-lint unit` analyzes exactly one package from declared inputs — no `go list`, no module
resolution, no Go toolchain, no network. It is the execution mode a build system (Bazel, a REAPI
executor) invokes per package: dependency types come from compiler export data named by an
importcfg, cross-package analysis facts flow through `.plaidfacts` files along dependency edges,
and diagnostics are written as SARIF 2.1.0 (including suggested-fix edits).

```sh
plaid-lint unit --cfg unit.json
plaid-lint unit --worker     # Bazel persistent-worker JSON protocol
```

`unit.json` (schema 1):

```json
{
  "schema": 1,
  "package": {
    "path": "example.com/mod/pkg/foo",
    "go_files": ["pkg/foo/a.go"],
    "goos": "linux", "goarch": "arm64", "go_version": "1.27"
  },
  "deps": {
    "importcfg": "foo.importcfg",
    "facts": {"example.com/mod/pkg/bar": "bar.plaidfacts"},
    "stdlib_dir": "stdlib"
  },
  "module": {"go_mod": "go.mod", "path": "example.com/mod"},
  "analysis": {"config": ".golangci.yml", "mode": "full"},
  "out": {"facts": "foo.plaidfacts", "sarif": "foo.plaid.sarif", "export": "foo.plaidexport"}
}
```

- `deps.importcfg` `packagefile` entries may name compiler export data (a rules_go `.x`, a
  `go list -export` archive) or a dependency's `out.export`; `deps.stdlib_dir` resolves
  std imports from a `<goos>_<goarch>/<importpath>.a` tree, either a compiled stdlib or the
  output of `plaid-lint stdlib`.
- `deps.facts_manifest` (optional) names a newline-delimited `<importpath>=<file>` file of
  dependency `.plaidfacts` paths (entries in `deps.facts` take precedence on duplicate keys).
  With `analysis.shallow_facts: true`, each package encodes only its own facts (`EncodeShallow`)
  and decodes facts for every direct and indirect package loaded during type-checking; callers
  enabling `shallow_facts` must supply transitive dependency `.plaidfacts` via `deps.facts`
  and/or `deps.facts_manifest`.
- `out.export` (optional, `full` and `facts_only`) receives the package's deep gc export data,
  so dependents can type-check against it instead of compiling the package.
- `plaid-lint stdlib --goroot DIR --goos OS --goarch ARCH --out DIR [FILE...]` type-checks an
  SDK's standard library from source and writes the `stdlib_dir` tree (raw gc export data in
  `.a`-named files). FILE arguments, typically via an `@params` file, restrict it to exactly
  those SDK sources.

- `analysis.mode` is `full` (default), `facts_only` (fact-producing analyzers only, no
  diagnostics — for dependencies excluded from the lint scope, like nogo's `-facts_only`), or
  `module` (go.mod-scoped linters such as `gomoddirectives`; run once per module).
- Findings are results, not failures: they are recorded in the SARIF output and never affect the
  exit code. Exit codes: `0` analysis completed, `2` bad flags, `3` unusable inputs or internal
  error, `7` invalid `.golangci` config.
- Every declared output is written on every success — including packages that fail to
  type-check, which surface as `typecheck` findings with an empty fact set (and export data
  for whatever did type-check).
- All caching is the build system's concern by default: unit mode opens none of plaid-lint's
  L0/L1/L2 caches, because those resolve their root from the ambient environment
  (`XDG_CACHE_HOME`, `PLAID_*`, `GOCACHEPROG`) and an action must not depend on host state the
  build system cannot see.

### Optional result cache

`--cache-dir DIR` turns on a content-addressed cache of completed unit actions. It is off unless
asked for, and it preserves the property above:

```sh
plaid-lint unit --cfg unit.json --cache-dir /path/to/cache
```

- The key is derived from the declared inputs only — the `unit.json` bytes plus the content of
  every file it names (sources, ignored sources, the importcfg and every export-data file it
  lists, dependency facts, the `.golangci` config, `go.mod`, the declared stdlib tree) — plus the
  analyzing binary's own content digest. No environment variable participates, so the same
  action returns the same answer on a developer's machine and on a CI worker.
- A hit reproduces a cold run byte for byte: same SARIF, same `.plaidfacts`, same warnings, same
  exit status. Any change to any declared input recomputes.
- Entries are immutable and published atomically, so one directory can be shared by concurrent
  actions and — when the declared paths are relative, as a build system emits them — between
  checkouts and machines.
- The cache is an accelerator, never a source of truth: an unreadable declared input, an
  unwritable cache root or a corrupt entry degrades to an ordinary uncached run.

Enabling it is the invoker's choice. The Bazel aspect does not pass the flag: doing so would
change the action keys it computes and invalidate every consumer's remote cache on upgrade.

## Bazel

`@plaid_lint//bazel:defs.bzl` packages unit mode as a Bazel aspect plus a module-scoped
rule, so `bazel build` lints every Go package as native, cacheable, remote-executable
actions — the nogo model, with golangci-lint config compatibility.

Setup:

```python
# MODULE.bazel
bazel_dep(name = "plaid_lint", version = "0.0.0")
# Until plaid_lint is published to the Bazel Central Registry, point
# the dep at a checkout (or use archive_override / git_override):
local_path_override(
    module_name = "plaid_lint",
    path = "third_party/plaid-lint",
)
# plaid actions need an execution platform carrying
# @plaid_lint//bazel/platforms:lint_queue; plaid_lint registers none.
# Register your own, or this host fallback:
register_execution_platforms("@plaid_lint//bazel/platforms:host_lint")
```

```python
# tools/lint/linters.bzl — bind the aspect to your config once
# (command-line aspects cannot take parameters).
load("@plaid_lint//bazel:defs.bzl", "plaid_lint_aspect")

plaid = plaid_lint_aspect(
    config = Label("//:.golangci.yml"),
    module_path = "example.com/yourmodule",
)
```

```text
# .bazelrc
build:lint --aspects=//tools/lint:linters.bzl%plaid
build:lint --output_groups=+plaid_report
```

Then `bazel build --config=lint //...` (and `bazel test --config=lint ...`) lints
everything it builds. What you get:

- **Per-package actions, cached like compiles.** Each Go package gets one `PlaidLint`
  action: sources + direct deps' export data + direct deps' `.plaidfacts` in,
  `.plaidfacts` + `.plaidexport` + SARIF out. Content-keyed, incremental, remote-cacheable,
  remote-executable; an unchanged package is never re-linted.
- **Linting compiles nothing.** Each `PlaidLint` action writes its package's deep gc export
  data (`.plaidexport`), and dependents type-check against that instead of rules_go's
  compiled `.x`; the standard library comes from one `PlaidStdlibExport` action per Go mode
  (`plaid_stdlib_export`, selected by `--@plaid_lint//bazel:stdlib_export`) instead of the
  `GoStdlib` action. A lint-only build therefore schedules no `GoCompilePkg` or `GoStdlib`
  action. The aspect follows `deps`, `embed`, and `go_proto_library`'s `compilers` (whose
  `deps` — the protobuf runtime — rules_go adds to the generated package's imports), so
  proto packages and their runtime are linted for export data too. Only a dependency that
  enters an archive through some other attribute, or a cgo archive in a cgo-enabled
  build, still contributes its compiled `.x`.
- **Lint actions have their own exec group.** Every plaid action runs in the `lint` exec
  group, which requires `@plaid_lint//bazel/platforms:lint_queue`. This module registers
  no execution platform, so the root module must register one: either
  `register_execution_platforms("@plaid_lint//bazel/platforms:host_lint")` (the host plus
  that constraint) to run lint on the host, or its own execution platform carrying
  `@plaid_lint//bazel/platforms:lint_queue` to send lint to a dedicated pool.
- **Findings fail the build through Bazel validations.** `PlaidLint` records findings
  as SARIF and never fails; a separate `ValidatePlaidLint` action (the `_validation`
  output group) fails on them. `--norun_validations` flips to report-only while still
  producing SARIF, and `--keep_going` aggregates findings across targets. `unused`
  findings are excluded from per-target validation by default (see the doc in
  `defs.bzl`); generated-only packages (e.g. rules_go's synthesized test main) and
  external-repository deps contribute facts but are not lint subjects.
- **Test sources are covered.** A `go_test`'s internal and external test archives get
  their own `PlaidLint` actions (rules_go's synthesized `testmain` does not). At
  aggregation time, `plaid-lint collect` applies the test-variant supersede rule: the
  internal archive analyzes a strict superset of the library's files, so the library
  run's `unused` findings about test-only symbols are dropped.
- **Persistent worker mode.** `plaid_lint_aspect(use_worker = True)` runs `PlaidLint`
  actions through Bazel's JSON persistent-worker protocol, amortizing process startup
  and config parsing across actions. Output is byte-identical to one-shot execution.
  Give each additionally-configured aspect variant a distinct `output_suffix` so their
  declared outputs don't collide in one build. After any request that leaves more than
  1 GiB of heap retained, the worker returns it to the OS once the response is written
  (`--worker-release-heap-mb`, set with `--worker_extra_flag=PlaidLint=...`; `0`
  disables), so an idle worker does not hold a large package's peak heap that Bazel's
  per-action memory accounting no longer sees.
- **Module lint.** `go.mod`-scoped linters (`gomoddirectives`) run once per module via
  the `plaid_module_lint` rule.

### Aggregate enforcement (`plaid_lint_suite_test`)

Per-target validation cannot enforce `unused`: whether a library symbol is dead
depends on the test archives that also analyze it, which live in *other* targets.
`plaid_lint_suite_test` closes that gap — it is a test rule that runs the plaid
aspect over `targets` (and their transitive Go deps/embeds), aggregates every
SARIF report with `plaid-lint collect`, applies the test-variant supersede rule,
and fails on what survives.

The suite aspect rides a rule attribute, so it cannot take parameters the way a
`--aspects` factory aspect does; it is configured through build settings instead:

```text
# .bazelrc — suite configuration (build settings are global per invocation)
common --@plaid_lint//bazel:config=//:.golangci.yml
common --@plaid_lint//bazel:module_path=example.com/yourmodule
# optional: --@plaid_lint//bazel:facts_only=<pkg,...>  --@plaid_lint//bazel:use_worker=true
```

```python
# BUILD.bazel
load("@plaid_lint//bazel:defs.bzl", "plaid_lint_suite_test")

plaid_lint_suite_test(
    name = "lint",
    go_mod = ":go.mod",                      # optional: adds module-scoped linters
    module_path = "example.com/yourmodule",  # required with go_mod
    targets = [
        "//app",
        "//lib",
        "//lib:lib_test",  # include test targets: their archives supersede
    ],
)
```

Semantics:

- **`unused` is enforced — after supersession.** A test target's internal archive
  analyzes a strict superset of its library's files, so the library run's `unused`
  findings about test-only symbols are dropped at collect time and everything that
  survives fails the test. Exported symbols are treated as used (`unused`'s
  exported-is-used mode), so the suite never flags a package's public API.
- **Failure classes stay distinct.** Findings fail the *test* (the runner prints
  the report and gates on the verdict's enforced count); an unreadable or
  malformed SARIF report fails the *PlaidCollect* action; a bad lint config fails
  the *PlaidLint* actions themselves. A red gate is never confusable with broken
  infrastructure.
- **`bazel build` is report-only.** Building the suite target runs the lint and
  collect actions and publishes `<name>.plaid.sarif` + `<name>.plaid-report.txt`
  to bazel-bin, but only `bazel test` enforces the verdict — a red gate never
  breaks a plain build.
- **`ignore_linters`** prints but never fails on the named linters' findings.
- **`report_scope` picks what the suite is responsible for.** The default,
  `"transitive"`, enforces every first-party package reachable from `targets`
  through deps/embeds: one top-level root gates its whole closure.
  `report_scope = "targets"` enforces only the listed targets' own packages.
  Their dependencies are still visited by the aspect and still hand each root
  the export data and `.plaidfacts` its analysis consumes — cross-package
  facts (a printf wrapper defined in a dependency, an analyzer fact crossing
  package boundaries) still produce findings *at the root* — the dependencies'
  own findings simply are not this suite's to report. Two consequences: list a
  package's `go_test` next to its `go_library` when you want the `unused`
  supersede rule to fire (the superseding report has to be in scope), and a
  listed target that produces no report of its own — a source-less wrapper that
  merely forwards its dependencies' — is an analysis error rather than a
  silently empty gate.

### Adopting in a large monorepo

Patterns proven on a ~2,000-package repo (28k-action cold suite in ~12.5 min,
fully cached and incremental after that):

- **Exclude generated trees with `facts_only`.** Checked-in generated code
  (protoc/plugin output such as `pkg/pb/**`) is not auto-detected — only
  Bazel-*generated* files are. Configure the import-path prefix:

  ```text
  common --@plaid_lint//bazel:facts_only=example.com/yourmodule/pkg/pb
  ```

  The flag is repeatable and matches whole path segments (`pkg/pb` covers
  `pkg/pb/...`, never `pkg/pbx`). `facts_only` packages still produce facts for
  their importers — cross-package analysis (printf wrappers, `unused`
  supersession) is unaffected — but they are **never lint subjects and can
  never gate the suite**: both the per-target validation and the suite verdict
  only consume `mode == "full"` reports (pinned by e2e assertion (p)). A
  package's test archives are covered too, whatever namespace rules_go
  synthesizes their importpaths in (`<importpath>_test` for embed-based tests,
  label-derived paths for no-embed tests): test archives also match by their
  label package, bare and module-qualified.
- **A dedicated, narrower config is fine.** The suite reads whatever
  `--@plaid_lint//bazel:config` names; an `unused`-only config for the
  aggregate gate while per-target validation runs the full set (or vice versa)
  is a supported shape — configs bind per invocation, not per rule.
- **Listing generated `go_test` roots may need lint-scoped visibility relief.**
  Gazelle-generated test targets are private; a suite in `//bazel/lint` cannot
  see them. Scope the relief to the lint config so normal builds keep
  enforcement: `test:lint --check_visibility=false` (or grant visibility on the
  test targets).
- **Platform-incompatible roots must be excluded by the caller.** If any
  `targets` entry is incompatible with the target platform (e.g. a wasm-only
  binary), Bazel marks the whole suite test SKIPPED — that is Bazel's
  `target_compatible_with` contract for tests, not a plaid-lint decision, and
  aspects cannot filter it away. Keep such roots out of `targets` (or wrap the
  list in a `select()` keyed on the platform).
- **Non-Go targets in `targets` are a loud analysis error**, never a silent
  scope reduction. If a wrapper macro hands the suite a non-`GoArchive` target,
  the build fails naming it.
- **Adopt subtree by subtree with `report_scope = "targets"`.** A closure-scoped
  suite over one root inherits every finding in everything that root imports,
  which makes a large repository all-or-nothing. The narrow scope makes each
  suite own exactly the packages it lists, so teams can land gates
  independently while the roots still get their dependencies' facts and types
  (the dependency packages are analyzed either way — the difference is whether
  they are lint *subjects*). This is the per-target counterpart of
  `facts_only`, which says the same thing by import-path prefix and applies
  globally to an invocation.

### Memory reservations (`plaid-lint-memory-mb`)

Each `PlaidLint` action reserves memory from Bazel's local scheduler by a coarse
tier on its declared-input count (512 MB, 2048 MB above 500 inputs, 6144 MB above
2,000). Input count is only a rough proxy for the type-checker's working set: a large
service package with ~500 direct dependencies can peak at several GB while sitting in
the 2048 MB tier. Raise the reservation for such a target with a tag on the target
itself:

```starlark
go_test(
    name = "service_test",
    embed = [":service"],
    srcs = [...],
    tags = [
        # Every PlaidLint action of the target.
        "plaid-lint-memory-mb=2048",
        # Only the internal test archive (package service + in-package tests).
        "plaid-lint-memory-mb=internal:6144",
        # Only the external test archive (package service_test):
        # "plaid-lint-memory-mb=xtest:1024",
    ],
)
```

- The value is a positive whole number of MB. The reservation is the **larger** of
  the tag and the input-count tier, so a tag never lowers a reservation.
- `internal:<N>` and `xtest:<N>` apply to a `go_test`'s internal and external test
  archives and override the plain form for those archives. They are an error on
  other rule kinds. The two archives of one large test target can differ by an order
  of magnitude: the external archive often type-checks only a thin `_test` package.
- A malformed tag (non-numeric, zero, unknown scope, or two tags for the same scope)
  fails analysis with a message naming the target and tag.
- The tag reaches only `PlaidLint` actions, unlike Bazel's own `resources:memory:<N>`
  target tag, which also reserves memory for the target's compile and test actions.
- It is carried as a `resources:memory:<N>` execution requirement. Execution
  requirements are part of Bazel's local action key, so tagged actions run again
  locally, but they are not part of the remote-execution action digest: adding or
  changing a tag is served from an existing disk or remote cache.

### Prebuilt binary (`--@plaid_lint//bazel:binary`)

By default every plaid rule and aspect runs a `plaid-lint` built from this module's
source, which means a cold build first compiles the linter and its whole Go dependency
closure (~150 modules) in the exec configuration. On cold caches, CI runners and remote
build systems that analysis and compile cost dominates small lint invocations. The
`//bazel:binary` label_flag swaps in a prebuilt executable instead:

```text
# .bazelrc
common --@plaid_lint//bazel:binary=//tools/lint:plaid-lint
```

The flag is consumed with `cfg = "exec"`, so the target it names is configured for the
exec platform — a `select()` inside it picks the binary for the machine the action runs
on. A minimal setup with the release archives, digest-pinned from
`plaid-lint_<version>_checksums.txt`:

```python
# MODULE.bazel — the version MUST match the plaid_lint source version
# you depend on: the rules and the binary share the unit protocol.
http_archive = use_repo_rule("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")

http_archive(
    name = "plaid_lint_linux_amd64",
    build_file_content = 'exports_files(["plaid-lint"])',
    sha256 = "<sha256 of plaid-lint-vX-linux-amd64.tar.gz>",
    urls = ["https://github.com/ConductorOne/plaid-lint/releases/download/vX/plaid-lint-vX-linux-amd64.tar.gz"],
)

http_archive(
    name = "plaid_lint_linux_arm64",
    build_file_content = 'exports_files(["plaid-lint"])',
    sha256 = "<sha256 of plaid-lint-vX-linux-arm64.tar.gz>",
    urls = ["https://github.com/ConductorOne/plaid-lint/releases/download/vX/plaid-lint-vX-linux-arm64.tar.gz"],
)
# ...and plaid-lint-vX-darwin-arm64.zip etc. for the platforms you lint on.
```

```python
# tools/lint/BUILD.bazel
load("@bazel_skylib//rules:native_binary.bzl", "native_binary")

config_setting(
    name = "linux_amd64",
    constraint_values = ["@platforms//os:linux", "@platforms//cpu:x86_64"],
)

config_setting(
    name = "linux_arm64",
    constraint_values = ["@platforms//os:linux", "@platforms//cpu:arm64"],
)

# native_binary turns the archive's file into an executable target
# (an exported file alone is not accepted where an executable is
# required) and sets the executable bit regardless of archive format.
native_binary(
    name = "plaid-lint",
    src = select({
        ":linux_amd64": "@plaid_lint_linux_amd64//:plaid-lint",
        ":linux_arm64": "@plaid_lint_linux_arm64//:plaid-lint",
    }),
    out = "plaid-lint",
    visibility = ["//visibility:public"],
)
```

Notes:

- **Version lock.** The release binary and the plaid_lint module (rules, aspect, unit
  protocol) must come from the same release. Bump both together.
- **Same outputs.** Output depends only on the binary's code, not on how it was built:
  the e2e suite pins byte-identical suite SARIF between the source-built and a prebuilt
  binary. The opt-in `unit --cache-dir` result cache keys on the digest of the running
  executable's own bytes, so it stays correct for a prebuilt binary too (a different
  binary is a different key).
- **Graph check.** With the flag set, `bazel cquery 'somepath(<lint target>,
  @plaid_lint//cmd/plaid-lint)'` returns nothing.
- `plaid_lint_aspect(binary = ...)` still binds a factory-built aspect to an explicit
  label; its default is this flag.

See [examples/bazel](examples/bazel) for a complete consumer workspace — seeded
findings, worker variant, module lint — exercised end to end by its `e2e.sh`.

## Cache Configuration

By default, all cache tiers use the local filesystem under the platform cache directory with a `plaid-lint` suffix.

Override the cache location with `PLAID_CACHE_DIR=<path>`. The path is used verbatim with no suffix appended.

Override the cache backend with:

| Variable | Purpose |
| --- | --- |
| `PLAID_CACHE_BACKEND` | Global backend default. Values: `local`, `gocacheprog`. |
| `PLAID_L0_CACHE_BACKEND` | Per-tier override for diagnostic and facts streams. |
| `PLAID_L1_CACHE_BACKEND` | Per-tier override for per-analyzer package results. |
| `PLAID_L2_CACHE_BACKEND` | Per-tier override for export data and package facts. |
| `PLAID_L0_GOCACHEPROG` | Helper command for the L0 cache tier. |
| `PLAID_L1_GOCACHEPROG` | Helper command for the L1 cache tier. |
| `PLAID_L2_GOCACHEPROG` | Helper command for the L2 cache tier. |

When the global backend is `gocacheprog`, L0 and L2 route through the helper while L1 stays local unless `PLAID_L1_CACHE_BACKEND=gocacheprog` is set explicitly.

When a tier selects the `gocacheprog` backend, its `PLAID_<TIER>_GOCACHEPROG` helper command takes precedence over `GOCACHEPROG`; tiers without their own helper continue to use `GOCACHEPROG`. The helper variable does not select a backend by itself. For example, a separate L1 helper requires both `PLAID_L1_CACHE_BACKEND=gocacheprog` and `PLAID_L1_GOCACHEPROG=...`.

Location resolution order is:

```text
PLAID_CACHE_DIR
GOLANGCI_LINT_CACHE
$XDG_CACHE_HOME/plaid-lint
os.UserCacheDir()/plaid-lint
$TMPDIR/plaid-lint-cache
```

If any tier resolves to `gocacheprog`, its `PLAID_<TIER>_GOCACHEPROG` or `GOCACHEPROG` value must point at a helper implementing the Go cache program protocol.

## Shared Cache Trust Model

A shared cache is a performance layer, not a security boundary. `plaid-lint` verifies helper-returned bodies against their content digest to catch corruption, but a writer that can control both the action record and the body can still make them match.

Use separate writable namespaces, bucket prefixes, helper configuration, or IAM policies for jobs with different trust levels. Protected branch CI should not read shared-cache entries that untrusted fork jobs, lower-trust repositories, or unrelated tenants can write.

## Runtime Memory Ceiling

On Linux, `plaid-lint` auto-configures `GOMEMLIMIT` from the cgroup memory limit and sets the Go runtime soft ceiling to 75% of that value.

The auto ceiling is skipped when `GOMEMLIMIT` is already set, when `PLAID_DISABLE_AUTO_GOMEMLIMIT=1`, or when no finite cgroup limit can be detected.

## Development

Run the local validation gates from the repository root:

```sh
go build ./...
go vet ./...
go test -p 1 $(go list ./... | grep -Ev '/internal/gopls/internal/(expect|gcimporter|imports)$')
```

The repository has no Makefile and no vendored dependencies. The excluded test
packages are copied upstream gopls tests whose fixture/proxy data is not present
in this fork.

## Contributing

Issues and pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md) for the local development workflow.

## License

Apache License 2.0.
