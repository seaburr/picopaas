# PicoPaaS: Claude Code Context

A tiny PaaS for throwaway projects: one Docker image per app, env vars/secrets, and optional
MySQL DB (50MB) and Spaces bucket (100MB). Caps: 384MB RAM, 512MB image, CPU per DEFAULT_CPU_LIMIT_M (single source: app/config.py). Runs on DigitalOcean (DOKS + Spaces).

**`bootstrap.md` is the non-negotiable contract. Read it before doing anything.** Then read:
- `docs/LEDGER.md`: what's done and what's next (start at "Now / Next")
- `docs/ARCHITECTURE.md`: design decisions and the cost model
- `docs/QUESTIONS.md`: **Chas's file.** Open questions + to-dos for him; he answers inline. Read it first every session,
  carry answers into ARCHITECTURE/requests, and move answered items to its Resolved section. Put every new question for
  Chas here (one place to look), linking to the request file for background.
- `docs/requests/`: infra requests to Chas (what / why / monthly cost). Never provision without an approved request.
- Security log: private repo `seaburr/picopaas-security` (`~/source/picopaas-security/PENTEST.md`), moved there 2026-11-18;
  public files refer to findings by K-number only. Only scm-security commits there too.
- `docs/KAISEN_OPS.md`: how PicoPaaS and the seaburr/kaisen repo fit together, how Kaisen ships and runs (worker,
  runtime image pin via bootstrap), test accounts and traps. Read it before any Kaisen work.

## Hard rules
- Budget: approx. $60/mo target (baseline ~$60 with approved requests). Any new paid resource needs a request in `docs/requests/`.
- Tokens are scarce (Claude Pro). Work in small chunks, add a ledger line at the START and END of each chunk,
  and prefer `sonnet` subagents for implementation.
- **Only the `scm-security` agent commits and pushes.** Other agents leave changes in the working tree and
  record them in the ledger. Roster, ledger role names and the feedback-wave workflow: `docs/PROCESS.md`.
- Secret scanning: every clone runs `git config core.hooksPath .githooks` (gitleaks on staged changes). **Never**
  add `.gitleaksignore`, inline `gitleaks:allow`, or allowlists; CI fails if `.gitleaksignore` exists. Test fixtures use
  values that don't look like secrets (e.g. `not-the-password`), so a finding means change the value.
- Never commit secrets: no `.env`, kubeconfig, `*.tfvars`, `*.tfstate`, or tokens. Secrets live in GitHub repo
  secrets (requested from Chas) or k8s Secrets.
- Dependencies and scanning (`docs/PROCESS.md` "Dependencies and security scanning"): at the start of every request,
  list open Dependabot PRs and security alerts (picopaas + kaisen) and ask Chas whether to address them. Code is
  scanned with Semgrep, images/IaC with Trivy, package CVEs stay with Dependabot; suppressions need a reason and a
  security-reviewer OK.
- Versions: every push to main gets a semver version from its commit types (`feat` minor, `fix` patch, `docs`/`test`/`ci`/`chore` none), shared by the platform image, the CLI and the UI, and a GitHub release. Use the right type (`docs/PROCESS.md` "Releases and versions").
- Locking and caps (K174): a `FOR UPDATE` that guards a cap must be the first statement of its transaction (`app/db_locking.py` `lock_first`), or the checks after it must be locking reads marked `locked_read(stmt, reason)`. A test-suite guard enforces this. See `docs/DEVELOPMENT.md`.

## Layout (target, modeled on github.com/seaburr/tribal)
```
app/            FastAPI backend (routers/, models.py, schemas.py, reconciler/, providers: k8s, mysql, spaces)
frontend/       Vue 3 + Vite + Pinia + Tailwind (built into the app image → static/)
tests/          pytest, SQLite in-memory, real login flow (no auth mocks); infra clients faked via interfaces
alembic/        migrations
infra/          Terraform (DO), state in Spaces
deploy/         k8s manifests/Helm values (traefik, cert-manager, mysql, platform)
docs/           ledger, architecture, requests
```

## Commands
```bash
# one-time setup
python3.15 -m venv .venv  # same Python as CI and the image; a newer one hides import problems
source .venv/bin/activate
pip install -r requirements.txt

# run the API (SQLite at ./data/picopaas.db by default; set DATABASE_URL for MySQL)
source .venv/bin/activate
uvicorn app.main:app --reload

# tests (SQLite in-memory, real register/login flow, no auth mocks)
source .venv/bin/activate
python -m pytest tests/ -v
ruff check .   # lint (config ruff.toml; also runs in CI with actionlint and shellcheck)
# live-server tests (also CI jobs): scripts/dev/postgres-up.sh && source .postgres-dev/postgres.env && pytest tests/ -m postgres
#                                   scripts/dev/garage-up.sh && source .garage-dev/garage.env && pytest tests/test_object_store_contract.py

# migrations (DATABASE_URL / SECRET_KEY / FERNET_KEY come from the environment, see app/config.py)
source .venv/bin/activate
alembic upgrade head
alembic revision --autogenerate -m "describe the change"

# frontend (once frontend/ exists)
cd frontend && npm run dev | npm run typecheck
cd frontend && npm run lint   # ESLint 9 (vue + typescript-eslint + a11y), --max-warnings 0; also a CI step
cd frontend && npm run build && npm run test:e2e   # Playwright smoke vs the real dev-mode app (needs: npx playwright install chromium)
```

Required env vars outside `ENVIRONMENT=dev`: `SECRET_KEY` (JWT signing), `FERNET_KEY` (encrypts env var
values at rest — generate with `python -c "from cryptography.fernet import Fernet; print(Fernet.generate_key().decode())"`).
Dev/test runs use fixed insecure defaults baked into `app/config.py`.
Optional `ROOT_MANAGEMENT_KEY` (>= 32 chars): enables `POST /root/admin-reset` (break-glass admin password reset, `app/routers/root.py`); unset = 404.

Reconciler/scheduler env vars (all optional; see `app/scheduler.py`, `app/config.py`):
- `RECONCILER_ENABLED=1`: start the APScheduler jobs (reconcile every 15s, quota poll every 5 min) in the app lifespan.
  Off by default and never set in tests. With MySQL, a `GET_LOCK('picopaas-reconciler')` keeps replicas from double-running.
- `MYSQL_EGRESS_MODE` = `in-cluster` (ns `picopaas-data`, pod `app=mysql`) | `cidr` (default), plus `MYSQL_EGRESS_CIDR` for a managed DB.
- `BOOTSTRAP_DB_HOST` / `_PORT` / `_USER` / `_PASSWORD`: if all set (port defaults 3306) and no DbServer exists, insert one named `primary`.
