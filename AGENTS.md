# AGENTS.md — Stringer

## What is Stringer?

Stringer is a codebase archaeology tool that mines existing repositories to produce [Beads](https://github.com/steveyegge/beads)-formatted issues. It solves the cold-start problem: when you adopt Beads on a mature codebase, agents wake up with zero context. Stringer gives them instant situational awareness by extracting actionable work items from signals already present in the repo.

## Architecture

```
stringer/
├── cmd/stringer/           # CLI entrypoint
│   ├── main.go                 # cobra root setup
│   ├── root.go                 # root command, global flags
│   ├── scan.go                 # scan subcommand and flags
│   ├── report.go               # report subcommand
│   ├── context.go              # context subcommand
│   ├── docs.go                 # docs subcommand
│   ├── init.go                 # init subcommand (bootstrap stringer in a repo)
│   ├── config.go               # config get/set/list subcommands
│   ├── collectors.go           # collectors list/info subcommands (info shows thresholds, supports --json)
│   ├── baseline.go             # baseline create/suppress/list/remove/status subcommands (IDs: str- exact or sts- stable)
│   ├── baselinecheck.go        # baseline check <scan.json>: NEW (exit 4, with the suppress command) / RESOLVED (notice) vs the baseline, --accept/--prune, GitHub annotations; drives the self-scan gate (DR-027)
│   ├── mcp.go                  # mcp serve subcommand (MCP server)
│   ├── validate.go             # validate subcommand (JSONL validation)
│   ├── version.go              # version subcommand
│   ├── configwiring.go         # shared flag-to-config wiring
│   ├── exitcodes.go            # exit code constants
│   └── fs.go                   # filesystem helpers
├── internal/
│   ├── beads/              # Beads integration
│   │   ├── conventions.go      # Beads naming and format conventions
│   │   ├── dedup.go            # Beads-aware signal deduplication
│   │   └── reader.go           # Read existing beads from .beads/ directory
│   ├── bootstrap/          # stringer init bootstrapping
│   │   ├── bootstrap.go        # Bootstrap orchestration
│   │   ├── detect.go           # Project detection (language, framework, CI)
│   │   ├── config.go           # Generate .stringer.yaml defaults
│   │   ├── agentsmd.go         # Append stringer section to AGENTS.md
│   │   └── mcpjson.go          # Generate .mcp.json for Claude Code
│   ├── collector/          # Collector registry and interface
│   │   └── collector.go        # Register(), List(), Get(), Collector interface
│   ├── collectors/         # Signal extraction modules (one file per collector)
│   │   ├── todos.go            # TODO/FIXME/HACK/XXX/BUG/OPTIMIZE scanner (8-worker parallel git blame); owns defaultExcludePatterns (vendor, node_modules, .beads, .stringer, .claude/worktrees, **/compiled/**, *.min.js, *.pb.go, *.gen.*, zz_generated*.go, …) shared by all collectors; "!pattern" in user excludes opts a default back in; a leading "/" anchors a pattern at the walk root ("/api/**" skips api/ but not internal/api), used for nested workspace members (stringer-nxx.18)
│   │   ├── filewalk.go         # walkRepoFiles: shared .gitignore-aware file walker (via gitcli.ListIgnoredPaths unless IncludeIgnored / --include-ignored), exclude globs, symlink escape guard, and include patterns used by all 9 source/doc-walking collectors
│   │   ├── patterns_classify.go # shared file classification: isTestFile, isGeneratedFile (header markers in first 5 lines + minified heuristic: avg line > 400 chars over first 20 lines) used by every source-walking collector
│   │   ├── gitlog.go           # Reverts, high-churn files, stale branches; churn skips files marked linguist-generated/-diff in .gitattributes (gitattributes.go) or carrying a generated-file header; the commit walk is memoised in gitlogHistories and is repository-wide, so in a monorepo scan each workspace keeps only churn/revert signals for its own files (paths relative to the workspace, titles repository-relative) and only the first scanned workspace emits stale-branch signals; GitlogMetrics stay repository-wide (stringer-nxx.17)
│   │   ├── workspacescope.go   # workspaceScope: maps git-root-relative history paths into one workspace (rel to the git root, member list from CollectorOpts.WorkspaceMembers, nested members excluded) so stampWorkspace yields each repository-relative path exactly once; zero value = non-monorepo root
│   │   ├── historymemo.go      # historyMemo[K, V]: single-entry, process-wide memo for repository-wide walks — sync.Once per key so concurrent collectors share one walk, evicted when the key changes, failed walks not retained, waiter retries once if the walk it joined was cancelled by another caller's ctx; reset()/stats() for tests
│   │   ├── patterns*.go        # Large files, missing tests, low test coverage ratios (Go, JS/TS, Python, Ruby, Java, Kotlin, Rust, C#, PHP, Swift, Scala, Elixir).
│   │   │                       # patterns_testindex.go: repo-wide test index built once per scan — a source file counts as tested when any test file anywhere matches its stem
│   │   │                       # (<Name>Test(s)/Spec/Suite, Test<Name>, <name>_test/_spec, test_<name>, <Name>.test/.spec) or a <Name>Test(s) basename ends with it (NotificationDatabaseChannelTest → DatabaseChannel);
│   │   │                       # covers Maven src/main↔src/test mirrors (any module depth) and tests/<Project>.Tests/ sibling projects. patterns_testlookup.go: path-based fallbacks (same dir, parallel test roots, Rust inline tests).
│   │   │                       # DirectoryTestRatio.Ratio = CoveredFiles/SourceFiles using that same covered decision (not colocated test files), so mirrored trees get a real ratio; TestFiles keeps the colocated count.
│   │   │                       # low-test-ratio uses the same ratio. isTestOnlyDir (tests/, test/, spec/, __tests__/, benches/, Tests/ at any depth) drops test support files from both source and test counts (stringer-nxx.15).
│   │   │                       # patterns_classify.go: isNonSourceForTests excludes config (*.config.*, settings.py, dotfiles; under config/, configs/ or settings/ only yaml/json/toml/ini/xml/properties/cfg/conf files and Laravel-style PHP files whose first statement is `return [` — Go/Java/C#/Python packages named config stay source, stringer-nxx.16), data-only classes in PHP/C#/Java/Kotlin/Scala (Events/, Contracts/, Exceptions/, Dto(s)/, Models/,
│   │   │                       # Entities/, Interfaces/, *Exception/*Dto/*Interface), and doc/demo trees (docs_src/, docs/, examples/, extras/, samples/, tutorial*/ unless --include-demo-paths) from missing-tests AND DirectoryTestRatios; when an e2e suite (playwright/cypress config or *.e2e.* / e2e/) is present, UI components (.svelte, .vue, and .tsx/.jsx/+page/+layout under components/routes/pages/views/layouts) have missing-tests confidence lowered to 0.15 and tagged e2e-covered
│   │   ├── lotteryrisk*.go     # Lottery risk: core, ownership math, review analysis, minimum-substance + shallow-history rules; single-maintainer repos (>=95% single author across >=2 flagged dirs) collapse into one repo-level signal; shallow-clone warning logs once per repo; the `git log --numstat` commit walk is memoised in numstatHistories keyed by (git dir, HEAD, depth, since) so workspaces of one scan share it (stringer-jfh.5) (lotteryrisk_substance.go: >=3 source files and >=100 blamed lines, static/fixture dir names skipped; shallow clones capped at 0.5 confidence and tagged shallow-history, DR-006 amendment) and its repository-relative paths are mapped through workspaceScope, directories of nested member workspaces are skipped, and blame/timestamp git commands run in the workspace directory so workspace-relative paths resolve (stringer-nxx.17)
│   │   ├── github.go           # GitHub issues, PRs, and review comments (workspace-scoped so monorepo scans emit repo-wide GitHub items once)
│   │   ├── dephealth*.go       # Dependency health: 11 ecosystems (Go, npm, Cargo, Maven, Gradle, NuGet, PyPI, Packagist, SwiftPM, sbt, Hex); registry lookups run through `lookupEach` in dephealth_registry.go — a per-ecosystem worker pool (`registry_concurrency`, default 8) with a per-lookup deadline (`registry_timeout`, default 10s; was a fixed 30s), a 50-lookup cap that counts started lookups, input-order results, ctx cancellation between and during lookups, and timeouts counted in `DepHealthMetrics.TimedOut` and logged at WARN (stringer-ds4); every ecosystem client sends through `doRegistryRequest` in dephealth_http.go, which retries a 429 once (after `Retry-After`, capped at `registry_timeout`, else 1s) and a 5xx once (after 1s), never other 4xx, and returns non-200 as `*registryStatusError`; `lookupFailed` classifies failures (timed_out / rate_limited / server_error / not_found / other, GitHub rate limits via `githubLookupStatus`) into per-ecosystem `RegistryFailures` counters exposed as `DepHealthMetrics.RateLimited/ServerErrors/OtherErrors/NotFound/RegistryLookups` (+ `FailedLookups()`), `lookupEach` logs one WARN per ecosystem batch summarising failed lookups (404s stay at DEBUG), and the report Recommendations section notes failed lookups so an empty dependency section is not read as a clean bill of health (stringer-jfh.6); Maven/Gradle/sbt staleness reads repo1.maven.org maven-metadata.xml (release > latest > last non-SNAPSHOT version, lastUpdated in UTC) and falls back to search.maven.org solrsearch only on 404, malformed XML or a missing versioning block (stringer-jfh.3); version-specific checks (crates.io yanked, Hex retired, NuGet deprecated) report range floors as "… floor: name^x.y" at 0.6× confidence; Cargo.toml floors resolve through Cargo.lock and workspace members are skipped
│   │   ├── vuln*.go            # Vuln scanner: 11 ecosystems via OSV.dev (+ PHP, Swift, Scala, Elixir parsers); CVSS v3 base-score severity, npm dev/prod reachability, paginated OSV queries with partial-coverage accounting, versioned signal titles (DR-023); range/floor semantics (`PackageQuery.IsRange`/`Constraint`, "Vulnerable dependency floor" titles at 0.6× confidence), lockfile preference (package-lock.json, pnpm-lock.yaml incl. v9 multi-doc and monorepo importers, yarn.lock Classic/Berry, Cargo.lock, composer.lock in vuln_lock.go and vuln_npm_lockfiles.go), workspace-member skipping (Cargo/npm workspaces, go.work, local replaces); NuGet Central Package Management (Directory.Packages.props PackageVersion/GlobalPackageReference, Directory.Build.props implicit references, $(Prop) interpolation, VersionOverride, packages.lock.json direct deps) resolved by nugetCentralResolver in vuln_nuget.go and shared with dephealth via parseCsprojQueries; Gradle version catalogs (gradle/*.versions.toml [versions]/[libraries] incl. version.ref and rich versions, Groovy ext maps such as gradle/dependencies.gradle with $versions.x / ${versions.x} interpolation in every coordinate segment incl. `_$versions.baseScala` artifact suffixes, `def` locals and the `substring(0, lastIndexOf("."))` base-version idiom, call-argument literals ignored; coordinates left with a placeholder or a dangling `_.`/`_`/`-` suffix are dropped at DEBUG in gradleQuery so malformed names never reach OSV or a registry, stringer-jfh.4), libs.x.y accessors and settings.gradle subproject build files resolved in vuln_gradle_catalog.go and shared with dephealth via parseGradleQueries
│   │   ├── configdrift.go       # Config drift: env var drift, dead keys, inconsistent defaults
│   │   ├── apidrift.go         # API drift: undocumented routes, unimplemented spec paths, stale versions
│   │   ├── docstale.go         # Doc staleness: stale docs, co-change drift, broken links (URI-scheme targets and fenced code blocks are skipped)
│   │   ├── docstale_links.go   # Broken-link resolver: detects static-site layouts (Hugo, MkDocs docs_dir, Docusaurus, Jekyll, mdBook, Sphinx, config-less Hugo _index.md trees) and resolves site-root links against content roots, pretty URLs/dir links to index/README/_index/.md sources, translations to their English original; skips URI schemes, fenced code, template placeholders ({x}, {{x}}, ${x}, <x>, %s, :param, [[x]]) and strips #fragment/?query (stringer-rd7, stringer-nxx.11)
│   │   ├── duplication*.go     # Code duplication: exact clones (Type 1) and near-clones (Type 2) via FNV-64a sliding window; duplication_merge.go merges overlapping windows into one signal per region with real line ranges, drops self-overlapping lists, and drops test-only groups under duplication_min_test_lines (DR-026); signal cap is per scanned workspace Test-only classification is directory-aware (isTestOnlyDir), so express-style test/*.js suites count as test code.
│   │   ├── coupling*.go        # Coupling: circular dependencies (Tarjan's SCC) and high fan-out modules via import graph; entry points/barrels auto-exempt, per-path exempt globs, default threshold 15 (DR-025). C# modules are declared namespaces (`namespace X;` or block form, directory-dots fallback) linked by `using`/`global using`/`using static`/alias directives
│   │   ├── complexity.go       # Complexity: AST-based for Go (cyclomatic/cognitive/nesting, floor 6); other languages get indentation-derived nesting-weighted scoring with string/comment stripping, a 0.5× JSX logical-op discount, and a floor of 12 (= confidence 0.5). Test code (shared isTestFile + test/tests/__tests__/spec/testdata dirs, JS describe/it callbacks, Rust #[test] fns) is skipped unless `include_tests: true`, then tagged `test-file` (DR-024). Regex languages: Python, JS/TS, Java, Rust, Ruby, PHP, Swift, Scala, Elixir, C# (methods/constructors; `foreach`, `??`, `?.` and ternary count; verbatim/interpolated strings stripped; expression-bodied members and `;`-terminated signatures have no body). A `langSpec.funcReject` regex vetoes keyword-led false matches where the language has keyword-less constructors
│   │   ├── complexity_go.go    # Go AST analysis: cyclomatic, cognitive, nesting depth via go/parser
│   │   ├── complexity_extract.go # Bounded extractable-block hints for monolithic functions (lines >= 180 or score >= 60): Go AST scan of branch/switch-case/select-case/loop blocks and slice fallback picking 1-3 non-overlapping 30..150-line candidates ranked by outer-scope mutation/coupling, appending `EXTRACTABLE_SLICES:` text and tagging findings `extractable-slice`; uses physical lines, respects FuncLit label scopes, rejects caller-termination breaks, `recover()`, aliased/dot `runtime.Caller*`, incoming/outgoing `goto`, straddling block comments, and enclosing local `type`s / const-context `const`s
│   │   ├── complexity_extract_regex.go # Heuristic bounded extractable-block finder for monolithic TypeScript/JavaScript and Python functions (lines >= 180 or score >= 60): extracts 1-3 non-overlapping 30..150-line control blocks (if/for/while/do/try/switch-case/match-case) or statement slices, stripping case labels and trailing breaks, rejecting escaping return/yield/break/continue and leaking declarations (JavaScript names, including `$` and Unicode ones, may not be mentioned anywhere outside the span; functions with escaped identifiers such as `\u0072esult`, `eval()` or quotes left open at a line end get no hints); Python is analyzed per logical statement (joined continuation lines) with identifiers compared in NFKC form, as Python does, and also rejects spans whose bindings are visible through a later loop pass, an earlier closure or an outside `global`/`nonlocal`, and functions using `locals()`/`eval()`/`exec()`
│   │   ├── deadcode.go         # Dead code: regex symbol extraction (functions/types, 15 languages) then unreferenced-symbol detection; test files (shared isTestFile + test/tests/__tests__/spec/testdata dirs) only count as references unless `include_tests: true`, then their symbols are flagged tagged `test-file`; exported symbols of library repos are not reported by default (counted in `DeadCodeMetrics.PublicSuppressed`, one INFO log line); `include_public_api: true` restores them capped at 0.3 and tagged `public-api` (stringer-nxx.3, stringer-jfh.2)
│   │   ├── deadcode_csharp.go  # C# never-dead rules: runtime/host conventions (Main, Dispose, ToString, Equals, GetHashCode, Program, Startup, Configure*), static `*Extensions` classes, and members under test-runner or ASP.NET attributes ([Fact], [Theory], [Test], [HttpGet], [Route], …); `private` members get the unexported confidence
│   │   ├── deadcode_skip.go    # Deadcode context rules: Rust brace-depth scan marks `impl Trait for T`/`trait` bodies (methods dispatched through the trait, never extracted) and #[cfg(test)] blocks; decorator/attribute/annotation-registered definitions (`@route`, `@Override`, `#[Route]`, `[Fact]`, `#[tokio::test]`; a plain-decorator allowlist such as `@property`/`#[inline]` does not count) are skipped; `.d.ts` ambient declaration files are skipped; per-language visibility from the declaration line; library detection = manifest marker (Cargo `[lib]`, package.json main/exports w/o bin or `"private": true`, pyproject `[project]` w/o scripts, composer `"type": "library"` or no `type` key, setup.py) or no entry point / framework app marker (`svelte.config.*`, `next.config.*`, `nuxt.config.*`, `astro.config.*`, `remix.config.*`, `vite.config.*`+`index.html`, `angular.json`, `Dockerfile`/`compose.yaml`, `*Application.java`, main.go, project.godot, cmd/, bin/, src/main.rs, manage.py, app.py, artisan, Program.cs)
│   │   ├── deadcode_frameworks.go # Deadcode framework conventions: SvelteKit exports (`load`, `actions`, `GET`, `handle`, …) in `+page*`/`+layout*`/`+server*`/`hooks.*`; GDScript (`.gd`, deadcode only, not complexity) with Godot 4 engine virtuals (`_ready`, C# `override _Ready`) exempt and `addons/` scripts reference-only; reference-only files: `.tscn`/`.tres`/`project.godot` (signal-connection and animation-track method names, attached C# script classes) and `.svelte`
│   │   ├── deadcode_jsobject.go # JS/TS brace scanner: method shorthands directly inside an object literal (`onError() {}`) are never flagged; class methods still are. (Do not rename to `*_js.go`: Go reads that as GOOS=js)
│   │   ├── deadcode_index.go   # Inverted identifier index for deadcode: each file is tokenized once into ASCII word runs (regexp `\b` semantics) and only declared symbol names are recorded as token → per-file counts, so each symbol check is a map lookup instead of a regexp over every file; names with non-word bytes (Elixir `Foo.Bar`, Ruby `valid?`) fall back to the regexp over index-bounded candidate files (stringer-nxx.1); predicate/bang names drop the trailing `\b` so `obj.valid?` counts as a reference
│   │   ├── githygiene.go       # Git hygiene: large binaries, merge conflicts, committed secrets, mixed line endings — tracked files only (git ls-files), full-scan fallback outside a repo
│   │   ├── secrets.go          # Secret detection: 24+ built-in patterns, custom patterns, allowlist, entropy detection; generic/JWT/entropy detectors are skipped in docs, examples, templates, comments and Python docstrings, placeholder values dropped, fixture values (`test key`) → 0.2, test-file hits capped at 0.3 (stringer-nxx.7)
│   │   └── duration.go         # Duration parsing helpers; gitSinceArg converts --git-since shorthand (90d/6m/1y) to an absolute RFC 3339 time for `git log --since`, which misreads the raw shorthand
│   ├── analysis/           # LLM-powered analysis
│   │   ├── cluster.go          # Signal clustering via LLM
│   │   ├── priority.go         # Priority inference via LLM
│   │   └── dependency.go       # Dependency detection via LLM
│   ├── config/             # .stringer.yaml config file support
│   │   ├── config.go           # Config and CollectorConfig structs
│   │   ├── yaml.go             # Load(), Write(), LoadRaw(), WriteFile()
│   │   ├── validate.go         # Validate() — multi-error validation
│   │   ├── merge.go            # Merge() — file config + CLI merge
│   │   ├── keypath.go          # Dot-notation key path navigation
│   │   └── global.go           # Global config (~/.config/stringer/) + LoadEffective()/MergeConfigs() layering repo .stringer.yaml over global defaults
│   ├── context/            # Context generation (stringer context)
│   │   ├── generator.go        # Context generation orchestration
│   │   ├── githistory.go       # Git history analysis for context
│   │   └── render_json.go      # JSON output for context
│   ├── docs/               # Docs generation (stringer docs)
│   │   ├── analyzer.go         # Repository analysis for docs
│   │   ├── detector.go         # Language/framework detection
│   │   ├── generator.go        # AGENTS.md generation
│   │   └── updater.go          # Update existing AGENTS.md preserving manual sections
│   ├── gitcli/             # Native git CLI wrapper (DR-011)
│   │   └── gitcli.go           # Shell out to git for blame and ownership
│   ├── llm/                # LLM provider abstraction
│   │   ├── llm.go              # Provider interface and Request/Response types
│   │   └── anthropic.go        # Anthropic Claude provider (supports ANTHROPIC_MODEL override)
│   ├── log/                # Structured logging
│   │   └── log.go              # slog-based logging helpers
│   ├── mcpserver/          # MCP server for AI agent integration
│   │   ├── server.go           # Server creation and lifecycle
│   │   ├── tools.go            # Tool handlers: scan (with exclude, exclude_collectors, paths, no_baseline, baseline filtering, co-location boost), report (with exclude/paths/history), context, docs
│   │   └── resolve.go          # Path resolution and input parsing
│   ├── output/             # Output formatters
│   │   ├── formatter.go        # Formatter interface and registry
│   │   ├── beads.go            # Beads JSONL writer (primary)
│   │   ├── json.go             # JSON with metadata envelope
│   │   ├── markdown.go         # Human-readable markdown summary
│   │   ├── sarif.go            # SARIF v2.1.0 output with suppressions + baseline comparison
│   │   ├── tasks.go            # Claude Code task format
│   │   └── signalid.go         # Shared deterministic signal ID (str-: source+kind+file+line+title); StableSignalID (sts-: source+kind+file+title with standalone numbers masked, survives line shifts and metric changes) and LookupSuppression (exact, then stable) for baselines (DR-027)
│   ├── pipeline/           # Scan orchestration
│   │   ├── pipeline.go         # New(), Run() — parallel execution via errgroup; Progress callbacks + heartbeat; enforces per-collector MinConfidence; ApplyMaxIssues()
│   │   ├── dedup.go            # Content-based signal deduplication
│   │   ├── enrich.go           # Cross-signal confidence boosting (exact file co-location + directory-scoped low-lottery-risk matching)
│   │   ├── baseline.go         # FilterSuppressed() — baseline suppression filtering by exact ID or stable key
│   │   └── validate.go         # ScanConfig validation
│   ├── redact/             # Secret redaction
│   │   └── redact.go           # Scrub sensitive patterns from signal content
│   ├── report/             # Report generation (stringer report)
│   │   ├── section.go          # Section registry and interface
│   │   ├── render.go           # Report rendering orchestration
│   │   ├── color.go            # Color-coded terminal output
│   │   ├── table.go            # Table formatting helpers
│   │   ├── lotteryrisk.go      # Lottery risk analysis section
│   │   ├── churn.go            # Code churn hotspots section
│   │   ├── todoage.go          # TODO age distribution section
│   │   ├── coverage.go         # Test coverage gaps section (Source / Covered / Tests / Ratio / Assessment; NO TESTS = CoveredFiles == 0)
│   │   ├── recommendations.go  # Actionable recommendations section
│   │   ├── vulnerabilities.go  # Known dependency vulnerabilities (CVEs) section
│   │   └── modulesummary.go    # Module health summary section
│   ├── baseline/           # Signal suppression state (baseline.json)
│   │   ├── baseline.go         # Load/Save/Lookup/AddOrUpdate/Remove for .stringer/baseline.json (saved one suppression per line)
│   │   └── rename.go           # Atomic rename helper (overridable for tests)
│   ├── signal/             # Domain types
│   │   └── signal.go           # RawSignal, ScanConfig, ScanResult, CollectorOpts
│   ├── state/              # Delta scan state and trend history persistence
│   │   └── state.go            # Load/Save/FilterNew/Build for .stringer/last-scan.json; SaveHistoryAuto/LoadHistoryAuto store scan-history.json under $XDG_STATE_HOME/stringer/ when .stringer/ does not already exist so scans stay read-only
│   ├── validate/           # JSONL validation for beads compatibility
│   │   └── validate.go         # Validate() — field-level JSONL validation
│   ├── workspace/          # Monorepo layout detection (go.work, pnpm, npm, lerna, nx, Cargo)
│   │   └── workspace.go        # Detect() and workspace layout parsers
│   └── testable/           # Interfaces for test mock injection, git env isolation
│       ├── exec.go             # CommandExecutor interface
│       ├── exec_mock.go        # Mock command executor
│       ├── fs.go               # FileSystem interface
│       ├── mock_fs.go          # Mock filesystem
│       ├── git.go              # GitOpener interface
│       └── git_mock.go         # Mock git opener
├── test/
│   └── integration/        # End-to-end integration tests
├── eval/                   # Evaluation harness for stress-testing
├── testdata/
│   ├── fixtures/           # Test fixture repos
│   └── golden/             # Golden file outputs
├── docs/
│   ├── decisions/          # Decision records (see docs/decisions/)
│   ├── agent-integration.md    # MCP setup and tool reference
│   ├── branch-protection.md    # Branch protection rules
│   ├── competitive-analysis.md # Competitive landscape
│   └── release-strategy.md     # Versioning and release process
├── go.mod
├── go.sum
├── AGENTS.md               # You are here
├── README.md
├── LICENSE
└── CLAUDE.md
```

**Note:** The collector architecture is extensible (see [Adding a new collector](#adding-a-new-collector)). Collectors self-register via `init()` — run `stringer scan --help` for the current list. Output formatters follow the same pattern — run `stringer scan --format=help` or see `internal/output/`. See [docs/release-strategy.md](docs/release-strategy.md) for versioning and release process.

### Monorepo workspaces

`cmd/stringer/workspacewiring.go` detects monorepo layouts (`internal/workspace`: go.work, pnpm, npm, lerna, nx, Cargo) and `scan`/`report` run the pipeline once per workspace with `RepoPath` set to the workspace directory and `CollectorOpts.GitRoot` to the repository root; `stampWorkspace` then sets `Workspace` on every signal and prefixes `FilePath` with the workspace's relative path. Collectors that walk the filesystem are naturally scoped to their workspace. Collectors that read repository-wide git history (gitlog, lotteryrisk) are handed `CollectorOpts.WorkspaceMembers` by `applyWorkspaceMembers` (every detected workspace relative to the git root, scanned entries first, also under `--workspace`) and use `workspaceScope` to keep only their own workspace's files, leaving nested member workspaces to their owners, so each repository-relative path is emitted exactly once; signals without a file path (stale branches) come from the first scanned workspace only. A root workspace that is not listed (npm `packages/*` layouts) means root-level files are reported by no workspace, matching the filesystem collectors. A root workspace that is listed (go.work `use .`, a root package.json) would walk its nested members again, so `applyWorkspaceMembers` also appends one anchored exclude (`/<member>/**`, relative to the workspace) per member nested in the workspace being scanned to that workspace's global `ExcludePatterns`, which the pipeline prepends to every collector; each file is therefore walked by exactly one workspace, a member nested inside another member is left to the inner one, and `--no-workspaces` (no members) is unchanged (stringer-nxx.18). Non-monorepo scans (no members) are unchanged; a plain subdirectory scan (`GitRoot` set, no members) scopes gitlog to that subdirectory with subdirectory-relative paths.

## Tech Stack

- **Language:** Go 1.26+ (stdlib security advisory fixes; matches Beads ecosystem)
- **CLI framework:** `spf13/cobra` for command/flag parsing
- **Git interaction:** `go-git` for commit iteration and diffs; native `git` CLI for blame and ownership analysis ([DR-011](docs/decisions/011-native-git-blame.md))
- **Testing:** `stretchr/testify` for assertions
- **Linting:** `golangci-lint` v2 with gosec
- **Output:** Beads JSONL, JSON, Markdown, and Tasks formatters
- **MCP:** `modelcontextprotocol/go-sdk` for Model Context Protocol server
- **Release:** GoReleaser for cross-platform binaries and Homebrew tap

## MCP Server

Stringer exposes an MCP server for direct AI agent integration. The architecture:

```
cmd/stringer/mcp.go          # CLI wiring: "stringer mcp serve"
  └─ internal/mcpserver/
       ├── server.go          # Server creation and lifecycle
       └── tools.go           # Tool handlers: scan, report, context, docs
```

### Tools

| Tool | Handler | Description |
|------|---------|-------------|
| `scan` | `handleScan` | Run collectors and return structured signals |
| `report` | `handleReport` | Generate health report with metrics |
| `context` | `handleContext` | Generate CONTEXT.md for agent onboarding |
| `docs` | `handleDocs` | Generate or update AGENTS.md scaffold |

### Registration

```bash
claude mcp add stringer -- stringer mcp serve
```

Or use `stringer init .` which auto-generates `.mcp.json` when a `.claude/` directory is detected.

## Build & Test

```bash
# Build
go build -o stringer ./cmd/stringer

# Run tests
go test -race ./...

# Run linter
golangci-lint run ./...

# Run on a target repo
./stringer scan /path/to/repo

# Run specific collectors
./stringer scan /path/to/repo --collectors=todos,gitlog

# Dry run (preview signal count without writing JSONL)
./stringer scan /path/to/repo --dry-run

# Dry run with machine-readable JSON output
./stringer scan /path/to/repo --dry-run --json

# Skip baseline suppression filtering
./stringer scan /path/to/repo --no-baseline

# SARIF with baseline comparison (marks results as new/unchanged/absent)
./stringer scan /path/to/repo --format sarif --sarif-baseline previous.sarif -o current.sarif

# Self-scan gate: new findings at confidence >= 0.8 vs .stringer/baseline.json (DR-027)
./scripts/self-scan.sh            # --prune drops resolved entries, --accept accepts all new ones
```

## Key Design Decisions

1. **Collectors are independent and composable.** Each collector produces a stream of `RawSignal` structs. They can run in parallel. Adding a new collector means implementing one interface.

2. **The LLM pass is optional.** `--no-llm` mode skips clustering and produces one bead per signal. Useful for CI, air-gapped environments, or when you just want the raw TODO scan.

3. **Output is always valid beads JSONL.** The beads JSONL writer is the critical path. Every output must produce valid JSONL compatible with `bd create`. Test this in CI.

4. **Stringer never modifies the target repo.** It is read-only. It writes output to stdout or a specified file. The user decides when and how to import signals into their backlog.

5. **Idempotency matters.** Running stringer twice on the same repo should produce the same output (modulo LLM non-determinism in clustering mode). Use deterministic hashing for signal deduplication.

## Semver & Breaking Changes

Stringer follows **strict semver at all versions** — breaking changes always require a major version bump, even pre-1.0. The `Breaking Change Guard` CI job enforces this by failing PRs that contain conventional commit breaking markers (`feat!:` or `BREAKING CHANGE:` in commit body).

**Breaking change surfaces:**

- **CLI:** Flag names, flag defaults, exit codes, subcommand names
- **Output formats:** Beads JSONL schema, JSON envelope schema, markdown structure
- **Interfaces:** `collector.Collector`, `output.Formatter` — method signatures and behavior contracts
- **Domain types:** `signal.RawSignal` struct fields, `signal.ScanConfig` fields, `signal.CollectorOpts` fields
- **Algorithms:** Signal dedup hash (SHA-256 of source+kind+filepath+line+title), confidence scoring formula, priority mapping thresholds
- **Beads output:** ID format (`str-` prefix + 8 hex chars), field mapping, label conventions

If you need to make a breaking change, bump the major version. Use the `!` marker in commit messages (e.g., `feat!: rename --format to --output-format`) and document the migration path in the release notes.

## Decision Records

When you encounter a design decision with multiple valid approaches, **create a decision record before implementing**. Decision records ensure developers can review trade-offs and make informed choices rather than discovering baked-in assumptions after the fact.

### When to create a decision record

- Choosing between libraries or dependencies (e.g., `go-git` vs. shelling out to `git`)
- Architectural patterns (e.g., streaming vs. batch signal processing)
- API/CLI surface design (e.g., flag naming, output format defaults)
- Data format choices (e.g., how to hash signals for dedup)
- Trade-offs between simplicity and flexibility (e.g., hardcoded defaults vs. config)
- Anything where a reasonable person could argue for a different approach

### Decision record format

Create a markdown file in `docs/decisions/` named `NNN-short-title.md`:

```markdown
# NNN: Short Decision Title

**Status:** Proposed | Accepted | Superseded by NNN
**Date:** YYYY-MM-DD
**Context:** What beads issue or work prompted this decision?

## Problem

What question needs answering? What constraint or trade-off exists?

## Options

### Option A: [Name]
**Pros:**
- ...

**Cons:**
- ...

### Option B: [Name]
**Pros:**
- ...

**Cons:**
- ...

### Option C: [Name] (if applicable)
...

## Recommendation

Which option do you recommend and why? What's the key differentiator?

## Decision

[Filled in by developer after review. State the chosen option and any
conditions or caveats.]
```

### Rules

- **Do NOT implement a decision before it's recorded.** Write the record, set status to `Proposed`, and let a developer accept it.
- Number sequentially: `001`, `002`, etc.
- Reference the relevant beads issue ID in the Context field.
- Keep options concrete — include code snippets, interface sketches, or config examples where they clarify trade-offs.
- If a decision is later reversed, set status to `Superseded by NNN` and create a new record explaining why.

### Lifecycle

Every DR moves through these states:

- **Proposed** — authored but not reviewed. Do not implement.
- **Accepted** — reviewed and approved. Implementation may proceed (or has).
- **Superseded by NNN** — the decision has been reversed or replaced. Keep the original file; add a pointer line at the top to the replacement.
- **Archived** — the decision no longer applies (feature removed, approach abandoned without replacement). Leave the file in place; prefix the title with `[Archived]` and add a one-line note under Status.

When you open a PR that implements an Accepted DR, flip its status in the same PR. When you supersede a DR, do it in the PR that introduces the replacement. A DR should never linger in `Proposed` once the corresponding code ships — treat a mismatched status as a correctness bug on par with stale docs.

## Working on Stringer

### Adding a new collector

1. Create `internal/collectors/yourname.go`
2. Implement the `collector.Collector` interface:
   ```go
   type Collector interface {
       Name() string
       Collect(ctx context.Context, repoPath string, opts signal.CollectorOpts) ([]signal.RawSignal, error)
   }
   ```
3. Self-register in an `init()` function: `collector.Register(&YourCollector{})`
4. Add a blank import in `cmd/stringer/scan.go`: `_ "github.com/davetashner/stringer/internal/collectors"`
   (already present — this ensures all collector `init()` functions run)
5. Add tests in `internal/collectors/yourname_test.go`
6. Update `README.md` collector list
7. Keep paths portable: derive repo-relative paths with `relSlash(repoPath, path)` (not bare `filepath.Rel`) and manipulate them with `path.*`, not `filepath.*`, since `filepath.Dir`/`Join` rewrite `/` to `\` on Windows. Use `filepath.*` only to go back to the filesystem. The `Test (windows-latest)` CI job catches regressions.

### Logging conventions

Stringer uses the stdlib `log/slog` everywhere. Follow these rules so agents and CI consumers can parse logs reliably:

- **Level:** `Info` for user-visible status (caps reached, collectors disabled). `Warn` for recoverable degradation (parse failure, skipping a file). `Debug` for per-item tracing. `Error` only for abort-worthy conditions that stop the scan.
- **Message:** lowercase, no terminal punctuation, prefixed with the collector/component name: `"complexity: Go AST parse failed, skipping file"`.
- **Error field:** name it exactly `"error"` and pass the raw error value (slog formats it). Always include at least one context field alongside (e.g. `"file"`, `"path"`, `"package"`).
- **Never concatenate runtime values into the message.** Do not write `slog.Warn("vuln: reading "+name, …)`; use `slog.Warn("vuln: reading manifest", "file", name, …)` so structured consumers can index on `file`.
- **Do not log-and-return the same error.** Either log it or wrap-and-return (with `fmt.Errorf("…: %w", err)`), not both — pick based on whether the caller can do anything with it.
- **Field names:** `snake_case`, stable across releases. Common keys: `file`, `path`, `package`, `version`, `url`, `status`, `cap`, `attempt`.
- **Pipeline progress:** `pipeline.Run` carries no logging policy. It accepts optional `pipeline.Progress` callbacks via `SetProgress`: `OnCollectorDone` fires the moment each collector finishes (name, signal count, duration, error) and `OnHeartbeat` fires every `pipeline.HeartbeatInterval` (60s; package variable so tests can shorten it) with the collectors still running and their elapsed time. `scan` and `report` both wire `collectorProgressLogger` (cmd/stringer/scan.go), which logs `collector complete` at Info / `collector failed` at Error as they happen and `collectors still running` at Debug (visible under `-v`). Do not add a post-run per-collector log loop; it would double-log.

### Adding a new formatter

1. Create `internal/output/yourformat.go`
2. Implement the `output.Formatter` interface:
   ```go
   type Formatter interface {
       Name() string
       Format(signals []signal.RawSignal, w io.Writer) error
   }
   ```
3. Self-register in an `init()` function: `output.RegisterFormatter(&YourFormatter{})`
4. Add tests in `internal/output/yourformat_test.go`
5. Update `README.md` format list

### Adding a new report section

1. Create `internal/report/yoursection.go`
2. Implement the `report.Section` interface:
   ```go
   type Section interface {
       Name() string
       Description() string
       Analyze(result *signal.ScanResult) error
       Render(w io.Writer) error
   }
   ```
3. Self-register in an `init()` function: `report.Register(&YourSection{})`
4. Add a blank import in `cmd/stringer/report.go`: `_ "github.com/davetashner/stringer/internal/report"`
   (already present — this ensures all section `init()` functions run)
5. Add tests in `internal/report/yoursection_test.go`

### Signal schema

```go
type RawSignal struct {
    Source      string    // Collector name: "todos", "gitlog", etc.
    Kind        string    // "todo", "fixme", "revert", "churn", "stale_branch", etc.
    FilePath    string    // Where in the repo this was found
    Line        int       // Line number (0 if not applicable)
    Title       string    // Short description (used as bead title)
    Description string    // Longer context (used as bead description)
    Author      string    // Git blame author or commit author
    Timestamp   time.Time // When this signal was created
    Confidence  float64   // 0.0-1.0, how certain we are this is real work
    Tags        []string  // Free-form tags for clustering hints
    ClosedAt    time.Time // When this signal was closed/resolved (zero if open)
    Priority    *int      // LLM-inferred priority (1-4). Nil = use confidence mapping.
    Blocks      []string  // Bead IDs this signal blocks
    DependsOn   []string  // Bead IDs this signal depends on
}
```

`FilePath` is repo-relative and slash-separated on every OS (`internal/foo/bar.go`, never `internal\foo\bar.go`), so dedup hashes, bead IDs, delta state and SARIF/JSON output match between Linux, macOS and Windows scans. Collectors build it with `relSlash`, `Pipeline.runCollector` normalizes whatever a collector returns with `filepath.ToSlash`, `stampWorkspace` joins workspace prefixes with `path.Join`, and `ValidateSignal` rejects rooted paths (`/x`, `\x`, `C:\x`) on every OS.

### Beads JSONL output contract

Each line must be a valid JSON object compatible with beads. Required fields:
- `id`: deterministic hash with `str-` prefix (e.g., `str-0e4098f9`) — SHA-256 of source+kind+filepath+line+title, truncated to 8 hex chars
- `title`: string
- `type`: one of `bug`, `task`, `chore` (mapped from signal kind)
- `priority`: 1-4 (mapped from confidence: >=0.8→P1, >=0.6→P2, >=0.4→P3, <0.4→P4)
- `status`: `open` or `closed` (closed for pre-closed beads from resolved TODOs, merged PRs, and closed GitHub issues)
- `created_at`: ISO 8601 timestamp (from git blame, empty if unavailable)
- `created_by`: git blame author or `stringer` as fallback

Optional but valuable:
- `description`: file location context (e.g., `Location: main.go:42`)
- `labels`: kind tag + `stringer-generated` + collector name

### Before submitting changes

- `go test -race ./...` — all tests pass
- `golangci-lint run ./...` — no new warnings
- Test output against `bd create` on a real repo
- Update AGENTS.md if you changed the architecture or interfaces

### Main branch integrity

`main` must never contain code that fails to build, test, or lint. All changes require a pull request with passing CI — no direct pushes to `main`.

**Required CI status checks** (all must pass before merge):

| Check | What it verifies |
|-------|-----------------|
| `Test (Go 1.26)` | Build + tests on supported Go version |
| `Vet` | `go vet` static analysis |
| `Format` | `gofmt` formatting compliance |
| `Lint` | `golangci-lint` (includes gosec SAST) |
| `Tidy` | `go.mod` / `go.sum` are tidy; `go mod verify` checksums match |
| `Coverage` | Test coverage above 90% threshold |
| `Vulncheck` | No known vulnerabilities in dependencies |
| `Binary Size` | Binary does not exceed 2x baseline (`.github/binary-size-baseline`) |
| `Commit Lint` | PR commits follow conventional commits format (PRs only) |
| `Breaking Change Guard` | No breaking changes without major version bump (PRs only) |
| `Go Generate` | Generated files are up to date |
| `License Check` | All dependency licenses are OSS-compatible |
| `Archived Deps Check` | Warns if any GitHub-hosted dependencies are archived |
| `PR Size Guard` | Warns at 500 lines, fails at 1000 non-test lines (PRs only) |
| `Doc Staleness` | AGENTS.md interface code blocks match source; warns on internal Go changes without doc update (PRs only) |
| `Fuzz` | Fuzz testing for input parsing (mcpserver, config, beads); pinned to Go 1.27+ because older `internal/fuzz` spuriously fails with `context deadline exceeded` at the `-fuzztime` boundary ([go#75804](https://go.dev/issue/75804)) |
| `Backlog Health` | Beads backlog consistency checks |
| `Analyze` / `CodeQL` | Static analysis and security scanning |

The `Self-Scan` job (`.github/workflows/self-scan.yml`, [DR-027](docs/decisions/027-self-scan-gate.md)) runs `scripts/self-scan.sh`: it scans this repository with the deterministic collectors and fails when a finding at confidence >= 0.8 is not in the committed `.stringer/baseline.json`. Fix the finding, or accept an intentional one with the `stringer baseline suppress sts-…` command the job prints (from the repository root; `go run ./cmd/stringer baseline suppress …` works without an installed binary) and commit the baseline.

**Advisory CI checks** (run on every PR, not yet required by branch protection):

| Check | What it verifies |
|-------|-----------------|
| `Test (macos-latest)` / `Test (windows-latest)` | `go test ./...` (with `-race` when the runner has a cgo C compiler; both do today) plus `scripts/smoke-e2e.sh`: a real `stringer scan -f json` and `stringer report` of the checkout that must exit 0, emit todos/complexity/gitlog/lotteryrisk signals and use only repo-relative slash paths. Git is configured with `core.autocrlf=false` so fixtures keep LF; CRLF input is covered by `internal/collectors/crlf_test.go` on every OS. Separate job so the required `Test (Go 1.26)` name is unchanged; add both names to required checks once they have been green for a week. |

A separate [OpenSSF Scorecard](https://securityscorecards.dev/viewer/?uri=github.com/davetashner/stringer) workflow runs on the default branch to track supply chain security posture.

The `Benchmark Regression` workflow (`.github/workflows/bench-regression.yml`, not a required check) scans gin, flask and express at pinned commits nightly and on PRs touching collectors, the pipeline, `cmd/stringer` or `eval/`, and fails when per-collector signal counts drift from `eval/baseline/*.json` or a collector exceeds its duration ceiling. Intentional count changes update the baseline in the same PR; see `eval/README.md`.

The `Scheduled Vulncheck` workflow (`.github/workflows/vulncheck-scheduled.yml`, not a required check) runs the `Vulncheck` job every six hours so new advisories surface on a quiet main. A failure opens or updates the "Vulnerabilities reported on main" issue, and the next pass closes it. On failure, its `autofix` job runs `scripts/vuln-autofix.sh`, which applies the Go and module fixes for reachable findings together, verifies them with a re-scan, and opens a PR from the security bot GitHub App set to auto-merge once required checks pass. The script exits 3 when a person is needed. Releases stay manual. See [DR-028](docs/decisions/028-auto-merge-vulnerability-fixes.md). The exact Go patch for CI and releases lives in `.go-version`.

**No exceptions.** Branch protection enforces these checks for all users including admins. If CI is broken, fix the checks — do not bypass them.

## Releasing

See [docs/release-strategy.md](docs/release-strategy.md) for the full release strategy, versioning policy, and Homebrew tap setup.

**Quick release checklist:**

1. Ensure `main` is clean, CI is green, README is up to date
2. Tag: `git tag v0.x.0 && git push origin v0.x.0`
3. GoReleaser runs automatically via `.github/workflows/release.yml`
4. Verify the [GitHub Release](https://github.com/davetashner/stringer/releases) has binaries and checksums

**Version is injected at build time** — never hardcode it. GoReleaser sets `-X main.Version={{.Version}}` via ldflags. During development, `stringer version` shows `dev`.

## Use Beads for task tracking

This project dogfoods Beads. Use `bd` for all task tracking:

```bash
bd ready --json          # Find next work
bd create "Title" -t task -p 2 --json
bd close bd-xxx --reason "Done" --json
bd sync                  # Before ending session
```

Do not use markdown TODOs or external trackers.

## Landing the Plane (Session Completion)

**When ending a work session**, you MUST complete ALL steps below. Work is NOT complete until `git push` succeeds.

**MANDATORY WORKFLOW:**

1. **File issues for remaining work** - Create issues for anything that needs follow-up
2. **Run quality gates** (if code changed) - Tests, linters, builds
3. **Update issue status** - Close finished work, update in-progress items
4. **PUSH TO REMOTE** - This is MANDATORY:
   ```bash
   git pull --rebase
   bd sync
   git push
   git status  # MUST show "up to date with origin"
   ```
5. **Clean up** - Clear stashes, prune remote branches
6. **Verify** - All changes committed AND pushed
7. **Hand off** - Provide context for next session

**CRITICAL RULES:**
- Work is NOT complete until `git push` succeeds
- NEVER stop before pushing - that leaves work stranded locally
- NEVER say "ready to push when you are" - YOU must push
- If push fails, resolve and retry until it succeeds
