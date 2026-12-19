# Suspensions: users, projects, apps (design, 2026-10-31)

Status: agreed with Chas 2026-10-31; backend built 2026-10-31 (frontend pending the mockup).

## Why
Today a platform admin can suspend a **user** (their personal-project apps scale to 0) or a single **app**. Two gaps:
abuse in a shared (team) project can only be stopped app by app, and Kaisen ignores suspension (a build a suspended
user started keeps running on the project's key and keeps redeploying its preview). Chas: if abuse is found, suspend
the whole project, not a single app.

## Rules
| Action | Effect |
|---|---|
| Suspend user | Login blocked (as today). Their **personal project is suspended** (rule below). Every Kaisen run they started, in any project, stops. Their team projects keep running for the other members. |
| Suspend project (new) | Every app in it is suspended (0 replicas, 503 page). Kaisen is blocked in it: no new builds, runs or deploys, and active runs stop. Members can still read the project (read-only, banner). Writes return 403. |
| Suspend app | Kept in the API and reconciler for odd cases (one runaway app); removed from the admin UI in favour of project suspension. |
| Unsuspend | Restores only what that suspension put to sleep. Apps record why they're suspended (by user, by project, or individually); an app or project suspended on its own stays suspended. |

Every suspension takes a **reason** (required), stored with who and when, written to the audit log (`project.suspend`,
`project.unsuspend`; `user.suspend` gains the reason) and shown to project owners on the banner.

## Data
- `projects`: `status` (`active` | `suspended`), `suspended_at`, `suspended_by` (user id), `suspended_reason`,
  `suspended_by_user` (true when the suspension came from suspending the owner of a personal project).
- `apps`: replace the single `suspended_by_user` flag with `suspended_via` (`user` | `project` | `admin`) so
  unsuspend can restore precisely (migrate existing rows: `suspended_by_user=true` → `user`, else `admin`).
- `users`: `suspended_reason` (shown in the Suspensions panel).

## Enforcement points
- `app/routers/admin.py`: `POST /admin/projects/{id}/suspend` (body: reason) and `/unsuspend`; user suspend/unsuspend
  go through the project rule for the personal project.
- `app/projects.py` member checks: writes to a suspended project → 403 with the reason; reads allowed.
- Reconciler: unchanged (it already renders suspended apps at 0 replicas without ingress).
- Kaisen: the worker checks, before each turn and before any deploy, that the project is active and that the run's
  creator is active and still a member; otherwise it stops the run with a plain stop reason. The API refuses new
  builds, runs, deploys and settings changes in a suspended project.
- Backups keep running for suspended projects (evidence and recovery); restores into a suspended project are refused.

## Admin UI
A **Suspensions** tab in the admin page (tabs live in `?tab=`): one table of suspended users, projects and apps with
reason, when, by whom and an Unsuspend action; a "Suspend project" action on the admin projects list (reason
required, confirm dialog naming the app count). The project page shows a banner to members. Mockup first
(ui-ux-designer), per the usual rule for layout changes.

## Tests
Unit: each rule above, including the "restore only what this suspension did" cases and Kaisen stops (run
creator suspended; project suspended mid-run; deploy refused). Live e2e (`tests/e2e/test_live.py`): suspend a test
project and the test user on throwaway apps, poll until every app stops serving, unsuspend, poll until they serve
again. Security review of the authz changes.

## Decisions (Chas, 2026-10-31, on the mockup `docs/design/suspensions-mockup.html`)
- Suspend project: a required reason, no type-the-name step (it's reversible).
- User suspend: the reason is **required** too.
- Members of a suspended project can still download backups; restore is refused.
- The banner shows the admin's reason to project **owners only**; other members see "Ask a project owner or the platform admin why".
- Suspensions tab: users, projects and individually suspended apps are rows; apps stopped via a project or user sit
  under their cause with an "Unsuspend the project/user" link, not their own unsuspend button.


# Kill switch (design, 2026-12-13)

Chas: a platform admin must be able to halt an API key, a user, an app, or everything a user owns, fast, from the UI
and the API. Nothing is deleted; everything is reversible.

## What exists and what's added
| Target | Today | Added |
|---|---|---|
| API key | Admin revoke only (permanent, web login only) | **Disable / Enable** (reversible): `api_keys.disabled_at`, `disabled_by`, `disabled_reason`. A disabled key gets 401 "This API key was disabled by a platform admin." The owner's key list shows it as disabled (reason to the owner, like the project banner rule). Revoke stays as is. |
| User | Suspend (web login only): login and keys blocked, personal project suspended, their Kaisen runs stop | Suspend also works with an admin API key (rules below). |
| Project | Suspend (web login only) | Same API rule. |
| App | Suspend (API only, removed from the UI) | Back in the admin UI as a row action (admin apps list), for one runaway app. |
| Everything a user owns | Not possible in one step | **Suspend user and everything they own**: suspends the user, every project where they are an owner (team projects included; the confirm dialog lists them with app counts and member counts, because co-members are stopped too), and disables all their active API keys. One reason for all. Unsuspending the user from the Suspensions tab offers "restore everything this did", which lifts exactly what this action did and nothing an admin suspended separately (record the cause, like `suspended_via`, e.g. a `kill_switch` id or `via='owner'`). |

## API vs web login
- **Stopping** (suspend user, project, app; disable key; suspend everything) works with a web login **or a full-scope
  platform-admin API key**. A read-scope key is refused (method gate). This is the kill switch for scripts and incidents.
- **Restoring** (unsuspend, enable key) stays **web login only** (`require_admin_action`). Single-app unsuspend joined them (K187, 2026-12-17); the live e2e harness no longer restores apps, it deletes its throwaway app. A stolen admin key can stop
  things but never restore an account an admin stopped.
- Nobody can suspend or disable themselves, and an API key can't suspend or disable a **platform admin** or their keys
  (web login only for that), so a leaked admin key can't lock the admins out.
- Every action needs a reason (1-500 chars), is audited (`apikey.disable`, `apikey.enable`, `user.suspend_all`,
  existing suspend events) with `via=api_key|session`.

## Speed
- Keys and logins stop at the next request (status checked per request).
- Apps: after the DB change, kick the reconciler for the affected apps at once instead of waiting for the 15 s tick, if
  that's cheap (else document the up-to-15 s delay). Kaisen runs stop at the worker's next check (existing).
- Response returns counts: apps stopped, projects suspended, keys disabled, Kaisen runs signalled.

## UI (admin page, text actions only, existing suspend dialog pattern)
- Users table row: one **"Suspend…"**; its dialog asks "This account" or "This account and everything they own" (second loads the preview of projects/apps/keys), plus a required reason. Rare actions live under "More…".
- User detail keys list: **Disable… / Enable** per key next to Revoke.
- Apps list: **Suspend… / Unsuspend** per app.
- Suspensions tab: disabled API keys appear as rows (user, key prefix/name, reason, when, by whom, Enable).

## Tests
Each rule above; restore lifts only what the kill switch did; API key paths (full-scope admin key can stop, can't
restore, can't target an admin or itself; read key refused); disabled key 401 on every route incl. Kaisen; audit rows.
