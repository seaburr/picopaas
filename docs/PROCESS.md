# PicoPaaS process

How the agent team works. `bootstrap.md` is the contract; this is the playbook. Agents read this after `CLAUDE.md`.

## Roles (the only ledger role names)

Use exactly these in `[role]`. No ad-hoc names (`backend`, `frontend`, `main`, `claude`, `qa-engineer`, `marketing`, ...).

| Role | Is | Owns |
|---|---|---|
| manager | the main Claude session (no agent file) | intake, grouping, dispatch (max 3 parallel workers), comms with Chas via `docs/QUESTIONS.md`, wave exit gates, the Dependabot check at the start of every request (see "Dependencies and security scanning") |
| backend-dev | agent | `app/`, `alembic/`, `tests/`, `cli/` |
| frontend-dev | agent | `frontend/src` |
| ui-ux-designer | agent | mockups, browser checks, visual diffs, small UI fixes |
| infra-ops | agent | `infra/`, `deploy/`, `.github/workflows`, images, approved applies, Ghost/app recipes' infra side |
| qa-tester | agent (ledger name `qa-tester`; old `qa`, `qa-engineer` are retired) | coverage passes, live E2E on throwaway apps |
| security-reviewer | agent | review/pentest of risky diffs, the private pentest log (`seaburr/picopaas-security`, `PENTEST.md`) |
| scm-security | agent | the ONLY committer/pusher; secret gate; CI watch |
| dependabot-steward | agent | Dependabot PR queue (merge via `gh pr merge` or hand to scm-security) |
| package-steward | agent | dependency currency while code is written: latest stable or a recorded reason, incl. template images Dependabot misses; never commits |
| tech-writer | agent | `docs/*` audits and guides, recipes docs |
| marketing-writer | agent (old `marketing`) | landing page, README tagline, meta copy |
| release-blogger | agent | devlog posts on the Ghost blog |
| sre | agent | read-only performance/capacity diagnosis |
| performance-engineer | agent | performance budgets (query counts, CPU per request, first-load calls, bundle size) enforced by tests; hot-path diff review; profiled fixes; periodic live latency check (added 2026-12-22) |

Retired ad-hoc roles seen in old ledger lines: `ghost-expert`, `wp-expert`, `ghost-poc`. **Per-app experts are not
agents.** What they learned (image quirks, env vars, migration steps, perf tuning) is written as a recipe in
`docs/RECIPES.md` plus `examples/<app>/`, owned by tech-writer and infra-ops. Anyone running an app recipe logs under
their real role (infra-ops, qa-tester).

## Ledger line format

`- YYYY-MM-DD [role] STATUS: what (files / SHAs / counts)` under "Now / Next", newest first. STATUS is START, DONE,
BLOCKED or HANDOFF. DONE lines state verification honestly: test counts, `NOT browser-checked`, `NOT applied`,
`NEEDS-SECURITY-REVIEW`, `uncommitted` until scm-security pushes (it clears the marker and records SHAs + CI run ids).
One START and one DONE per chunk. Keep each line to what the next reader needs; detail goes in the PR/commit/docs.

## Rules for everyone

- Only scm-security commits/pushes. Dependabot-steward may merge PRs and push to PR branches only.
- Reviewer independence: the committer is not the security reviewer of its own push. Risky diffs (authz, RBAC,
  NetworkPolicy, SQL/YAML generation, secrets, quotas, egress/ingress, provider calls) get `security-reviewer` before
  or right after push; every wave gets one pass regardless.
- Tests: SQLite in-memory, real register/login flow, infra faked behind `app/providers` interfaces, fixtures that do
  not look like secrets. Repeatable checks belong in CI; agents explore.
- Python/shell/workflows: CI job `lint` runs `ruff check .` (config `ruff.toml`, no formatting), `actionlint` and `shellcheck`; run `ruff check .` before handing off.
- Frontend: typecheck + `npm run lint` (ESLint 9, `--max-warnings 0`, config `frontend/eslint.config.mjs`) + build + `npm run check:layout` (CI job `e2e-smoke` also runs `npm run test:e2e`: Playwright against the real dev-mode app, `frontend/e2e/`) (every view's `<main>` uses `page-main`, the one page width;
  never a per-page `max-w-*`; narrow content goes inside the page), and a browser check or an explicit `NOT browser-checked` handoff to ui-ux-designer.
- Caps and defaults come from `app/config.py`; docs quote them, never redefine them.
- Questions for Chas go in `docs/QUESTIONS.md`; paid resources need `docs/requests/` first.
- Token thrift: one chunk per invocation; read ranges not whole files; focused tests while iterating, full suite once;
  sonnet for workers; no re-reading what the ledger already says; no new .md files unless asked.

## Dependencies and security scanning

Decided by Chas, 2026-12-23. Each kind of finding has exactly one home, so nothing is reported twice:

| What | Tool | Where it runs | Owner |
|---|---|---|---|
| CVEs in pip/npm packages, version bumps | Dependabot (PRs + security alerts) | GitHub | dependabot-steward |
| Bugs in our own code (Python, Vue/TS, GitHub Actions) | Semgrep (OSS rules) | locally + CI | security-reviewer triages |
| CVEs in built images (OS packages, tools installed in images) and misconfig in `deploy/`, `infra/`, Dockerfiles | Trivy (`image`, `config`) | locally + CI | security-reviewer triages; infra-ops fixes images/IaC |
| Secrets | gitleaks | pre-commit hook + CI | scm-security |

- **Every request starts with a Dependabot check (manager).** Before starting work Chas asked for, list open Dependabot
  PRs *and* open Dependabot security alerts in `seaburr/picopaas` and `seaburr/kaisen`
  (`gh pr list -R <repo> --author app/dependabot`; `gh api repos/<repo>/dependabot/alerts -q '.[]|select(.state=="open")'`)
  and ask Chas whether to address them. For each alert say: package, severity, whether a fix exists, and whether the
  vulnerable code is actually used (grep). Never merge or dismiss unasked. Dismissed as `not_used` with Chas's OK:
  Pillow ImageMath alerts #13/#14 (no fix yet; bring the upgrade to Chas when a patched Pillow ships).
- **CI gate:** fail only on HIGH/CRITICAL findings that have a fix available (Trivy `--ignore-unfixed`; Semgrep
  `ERROR` severity). Trivy in CI scans images and config only, not pip/npm (that is Dependabot's job); a one-off full
  scan may cross-check. If Semgrep stays noisy after the first cleanup, it moves to a weekly scheduled run.
- **Suppressions** (`# nosemgrep: <rule>`, `.trivyignore`) need a reason on the same line and a security-reviewer OK,
  like any other security exception. Never suppress to get a red build green; fix it or record the decision.
- **Running locally:** `semgrep scan --config p/python --config p/javascript --config p/typescript --config p/github-actions --error`
  and `trivy config . --ignorefile .trivyignore.yaml` / `trivy image <ref> --severity HIGH,CRITICAL --ignore-unfixed --ignorefile .trivyignore.yaml` (both via Homebrew; free). CI job `security-scan` runs the same, pinned.
- CodeQL is not used for now (Chas, 2026-12-23); it would be a one-click repo setting if that changes.

## Feedback wave (the /wave workflow)

Run when Chas hands over a review/feedback doc. The manager drives it; each phase has an exit gate.

1. **Intake.** Read the doc; number every finding; put unclear items in `docs/QUESTIONS.md` and proceed on the rest.
   *Gate:* every finding has an id, an owner role and a size (S/M/L). Ledger `[manager] START`.
2. **Grouping.** Cluster findings by area (backend, frontend, infra, docs, copy) and by file overlap; items touching the
   same files go to the same worker or run serially. Mark risky ones `NEEDS-SECURITY-REVIEW`; queue Dependabot work for
   dependabot-steward. *Gate:* no two parallel workers share a file; max 3 workers at once.
3. **Parallel dev.** Dispatch workers (backend-dev, frontend-dev, infra-ops, marketing-writer, dependabot-steward;
   package-steward after any worker that adds or touches a dependency);
   backend contract first when the frontend depends on it. Each worker: START line, tests, DONE line.
   *Gate:* pytest full suite green; `npm run typecheck && npm run build` green; DONE lines present.
4. **Coverage.** qa-tester adds tests for the changed code and reports before/after %. *Gate:* coverage not below the
   previous total (CI floor once set); real defects fixed or strict-xfail'd.
   **Performance.** If the wave touched request paths, middleware, models/relationships or the app shell, performance-engineer
   reviews the diff against the budgets in `docs/OPERATIONS.md` and profiles anything suspicious. *Gate:* budgets met or a
   recorded exception.
5. **UX.** ui-ux-designer checks every UI change in a browser (desktop + 390px), including all `NOT browser-checked`
   items, and fixes small issues. *Gate:* no P1/P2 open; P3s listed in the ledger.
6. **Pentest.** security-reviewer reviews the wave's diff, runs the scanners (see "Dependencies and security scanning")
   on it, and probes on throwaway apps. *Gate:* no open HIGH/CRIT from either;
   MED+ either fixed or in the private PENTEST.md + `docs/QUESTIONS.md`. Public files (QUESTIONS, LEDGER, commit messages) name the K-number and the decision, not how to exploit an open weakness.
7. **Docs and devlog.** tech-writer audits docs against the code (API, guides, recipes, config tables);
   marketing-writer touches public copy only if limits/claims changed; release-blogger publishes the roundup.
   *Gate:* docs match shipped behavior.
8. **Ship.** scm-security commits in logical chunks, gitleaks clean, pushes, watches CI and the deploy. *Gate:* CI,
   image and deploy runs green, SHAs and run ids in the ledger. Manager writes `[manager] DONE` with what remains for
   next time (blocked PRs, tabled items) and updates the agenda memory/"Now / Next".

Metrics to glance at after each wave: hot-endpoint p50/p95 vs the performance budgets, fix-after-fix commits (<15%), ledger overhead (<10% of tokens), frontend checked
before merge, spend within cap or an approved request.

## Releases and versions

The platform image, the CLI and the UI share one version, and it goes up by itself. `scripts/version.sh` works it out from the
commits on main since the `VERSION` file last changed:

| Commit | From 0.2.3 to |
|---|---|
| `feat: ...` | 0.3.0 |
| `fix: ...`, `perf: ...`, `refactor: ...`, `chore(deps): ...` and anything not listed here | 0.2.4 |
| A breaking change: `feat!: ...`, or a `BREAKING CHANGE: ...` line in the message | 0.3.0; from 1.0.0 on, the next major version |
| `docs`, `test`, `ci`, `style`, `chore` | No change, because we'd ship the same thing |

So the commit type matters: it decides the version that people see. To set a version yourself, such as 1.0.0, write it to
`VERSION` in a commit. Counting starts over from there.

After each push to main where CI passes and the version is new, `.github/workflows/release.yml` does the rest from that
commit:

- It gives the platform image `ghcr.io/seaburr/picopaas` the tag `v<version>`, next to the commit tag it already has.
- It builds the CLI for macOS, Linux and Windows, and publishes it with `SHA256SUMS` and a build attestation as the GitHub
  release `v<version>`.

A push with several commits makes one release, for the last of them. A version whose CI failed is never released. Both leave
gaps in the numbers, which is fine.

**Account → API keys** links to the CLI of the running version. For a few minutes after a deploy, those links can give a 404
until the release is published. If the release job fails, run it again: publishing is its last step. The files aren't signed
with an Apple or Microsoft certificate; `docs/CLI.md` tells users what to do about that.
