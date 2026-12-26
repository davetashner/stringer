# Real-World Benchmark, December 2026 (Before & After Evaluation)

**Date:** 2026-12-26
**Before binary:** `main` at `40d27c1`
**After binary:** `main` at `74c2adf` (PRs #522–#529, closing issues #499–#506)
**Previous run:** September 2026 (`docs/research/benchmark-2026-09.md`)

## Purpose

Following ~10 months of rapid multi-model development, we audited the Stringer
codebase end-to-end and ran a before-and-after benchmark against 11 diverse
real-world repositories spanning 9 ecosystems (Go, TypeScript/JS monorepos,
Python/FastAPI, Rust, C#/.NET, Java/Spring Boot, PHP/Laravel, Elixir/Phoenix,
and Go+JS full-stack apps).

Every target was scanned at the exact same pinned commit SHA (`--depth 100`,
`-x github --no-color`) before and after the cleanup and precision series
(PRs #522–#529).

## Host & Methodology

- **Host:** Apple Silicon (`arm64`, 30 cores, 256 GB RAM, Darwin 27.2.0)
- **Runner:** `eval/bench.sh --depth 100 --exclude github`
- **Commands:** `stringer scan <repo> -f json -x github --no-color` followed by
  `stringer report <repo> -x github --no-color`.
- **Invariants verified:** working-tree cleanliness (`git status --porcelain`
  empty after scan/report) and zero signals emitted for untracked `.gitignore`d
  files.

## Before vs. After Results (11 Pinned Repositories)

| Repository | Pinned SHA | Tracked Files | Signals (Before → After) | High-Conf (≥0.8) After | Scan Time (Before → After) | Report Time (Before → After) | Dirty Tree (Before → After) |
|---|---|---:|---:|---:|---:|---:|---|
| `BurntSushi/ripgrep` | `496a9db8af` | 231 | 477 → 476 (-1) | 18 | 8.1s → 3.0s | 6.1s → 2.1s | 1 → 0 |
| `dotnet/eShop` | `f75cb1d7f5` | 1,111 | 597 → 575 (-22) | 4 | 5.1s → 5.1s | 4.0s → 5.1s | 1 → 0 |
| `fastapi/full-stack-fastapi-template` | `7578e890e3` | 253 | 249 → 192 (-57) | 0 | 5.1s → 2.0s | 3.0s → 2.1s | 1 → 0 |
| `gin-gonic/gin` | `27797b1555` | 136 | 184 → 184 (0) | 13 | 2.0s → 1.0s | 2.0s → 1.0s | 1 → 0 |
| `honojs/hono` | `e5918fd32b` | 561 | 426 → 465 (+39) | 32 | 6.1s → 10.2s | 6.1s → 15.4s | 1 → 0 |
| `laravel/laravel` | `a61022aaf7` | 66 | 64 → 57 (-7) | 0 | 9.1s → 5.1s | 4.0s → 3.1s | 1 → 0 |
| `pallets/flask` | `49943b5a94` | 236 | 102 → 100 (-2) | 3 | 3.0s → 2.1s | 4.1s → 2.1s | 1 → 0 |
| `phoenixframework/phoenix` | `5d4037f2bc` | 513 | 449 → 377 (-72) | 45 | 16.3s → 8.2s | 13.3s → 8.2s | 1 → 0 |
| `pocketbase/pocketbase` | `7f2773ec23` | 928 | 1,451 → 1,340 (-111) | 193 | 8.1s → 5.1s | 8.1s → 5.1s | 1 → 0 |
| `spring-projects/spring-petclinic` | `3be767b4d6` | 134 | 24 → 28 (+4) | 0 | 1.0s → 1.0s | 1.0s → 1.0s | 1 → 0 |
| `trpc/trpc` | `cc244082da` | 1,916 | 1,972 → 1,930 (-42) | 59 | **104.2s → 29.4s** | **128.8s → 29.5s** | 1 → 0 |
| **Total** | | **6,085** | **5,995 → 5,724 (-271)** | **367** | **168.2s → 72.2s** | **180.5s → 75.7s** | **11/11 → 0/11** |

Note: `honojs/hono` signals increased (+39) and scan time rose by ~4s because
Stringer now parses `pnpm-lock.yaml` instead of falling back to 6 floor guesses
in `package.json`, discovering 81 exact locked CVEs via OSV.

## Precision & Quality Deltas

| Metric | Before (`40d27c1`) | After (`74c2adf`) | Root Cause / Fix |
|---|---:|---:|---|
| Target repos dirtied with `.stringer/` | 11 / 11 | **0 / 11** | PR #522 (`#505`): XDG state fallback when `.stringer/` does not exist |
| `Complex function: if/for/while/switch/catch` FPs | 54 | **0** | PR #526: `funcReject` keyword veto for JS/TS and Java |
| Signals inside `*.gen.*` generated files | 176 | **0** | PR #523: `**/*.gen.*` in `defaultExcludePatterns` |
| `.d.ts` ambient declaration dead-code FPs | 94 | **0** | PR #526 (`#502`): skip `.d.ts` files in `deadcode` |
| `vuln` floor-guess signals (range-based) | 122 | **77** | PR #528 (`#501`): `pnpm-lock.yaml` (v6/v9 + monorepo importers) & `yarn.lock` parsing |
| `vuln` exact locked-version CVEs | 24 | **120** | PR #528 (`#501`): exact locked resolution replaces floor guesses |
| `lotteryrisk` signals | 165 | **108** | PR #526 (`#504`): collapse ≥95% solo-maintainer repos into 1 repo-level signal |
| `duplication` signals | 2,465 | **2,351** | PR #526: skip multi-line `/* ... */` license/doc headers during clone hashing |
| E2E-covered UI `missing-tests` down-ranked (0.15) | 0 | **55** | PR #529 (`#506`): Playwright/Cypress/`*.e2e.*` suite detection |
| `trpc/trpc` 60-workspace scan / report wall time | 104.2s / 128.8s | **29.4s / 29.5s** | PR #525: process-wide HTTP 200/404 cache in `dephealth_http.go` |

## Spot-Check Highlights (High-Confidence ≥ 0.8)

- **`fastapi/full-stack-fastapi-template`:** Before the changes, all 4
  high-confidence signals were false positives (`client/sdk.gen.ts` clones and
  `Complex function: while`). After the changes, false positives dropped to 0
  and Playwright-covered UI components were down-ranked to `0.15` (`e2e-covered`).
- **`spring-projects/spring-petclinic`:** Before the changes, the top 6
  signals were duplicated Apache 2.0 license headers. After block-comment
  skipping, all license-header clones vanished.
- **`dotnet/eShop`:** All 4 remaining high-confidence signals are genuine
  (`AccountController.Login`, `ExternalController.AutoProvisionUserAsync`,
  `OpenApiOptionsExtensions.BuildDescription`, and a 1.3 MB committed PNG).
- **`pocketbase/pocketbase`:** Dead-code noise dropped from 100 to 8 (92
  `types.d.ts` false positives eliminated) and solo-maintainer lottery risk
  collapsed from 16 per-directory warnings to 1 repo-level summary.
- **`trpc/trpc`:** Monorepo `pnpm-lock.yaml` importer resolution cut false
  `vuln` floor signals from 39 to 15 exact locked CVEs, while registry caching
  cut scan time 3.5× and report time 4.4×.

## Remaining Improvement Opportunities

Observations from the after-run for future work:

1. **Java/Spring reflection methods in `deadcode`:** On `spring-petclinic`
   (now correctly classified as an application via `*Application.java`),
   12 low-confidence (`0.30`–`0.40`) `unused-function` signals are JavaBean
   getters/setters (`getAddress`, `setFirstName`) invoked via Thymeleaf/Jackson
   reflection. Suppressing standard JavaBean accessors inside JPA/entity classes
   would further improve Java precision.
2. **TypeScript object-literal callback methods in `deadcode`:** In `trpc/trpc`
   example workspaces, low-confidence (`0.40`–`0.45`) hits target object-literal
   method shorthands (`onError()`, `errorFormatter()`, `onData()`). Skipping
   property-method shorthands inside object literals would tighten TS dead-code
   precision.
3. **CI regression baseline coverage:** As part of this work, `eval/baseline/`
   was expanded from 3 to 7 pinned repositories (adding `BurntSushi/ripgrep`,
   `fastapi/full-stack-fastapi-template`, `laravel/laravel`, and
   `spring-projects/spring-petclinic`) and `eval/bench-check.py` now enforces
   both the zero-working-tree-side-effects and zero-gitignored-signals
   invariants on every PR.
