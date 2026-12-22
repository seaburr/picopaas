# Kaisen features still missing: ranked for this week (2026-12-21)

Scope: what Kaisen lacks that builder users value, buildable in about a day each, with no new paid resource and no
headless-browser pod. Method: repo check (`app/kaisen/`, `app/routers/kaisen.py`, KAISEN_OPS, design doc,
QUESTIONS "what to build next", ROADMAP, competitive-quick-wins-2026-11-11) plus what Lovable, Bolt.new, Replit
Agent, v0, Firebase Studio, Cursor background agents and Base44 document publicly. The live web survey was not re-run
this session; competitor claims come from public docs and the 2026-11-11 research (sources there), so spot-check
before quoting any of them in marketing.

## What is already built (do not re-propose)

Per-run diff and snapshot diff, restore points, fork, starter gallery, brief check and Improve brief, plan-first,
Fix it, suggestion chips, progress strip, per-build cost, spend caps and per-member limits, uploads (metadata only),
browser errors, reviewer, generated tests, package steward, GitHub push, foundation library, PWA guidance. Confirmed
absent by grep: no per-project or per-build standing instructions, no no-edit question mode, no spend view beyond
per-build and `/kaisen/spend`, no project-level starters, no vision, no repo import, no share link.

## Feature table

| # | Feature | Who does it | Value | Effort | Risk |
|---|---|---|---|---|---|
| 1 | Project instructions (standing rules and notes the builder always reads) | Lovable Knowledge, Replit `replit.md`, Bolt project prompt, v0 instructions, Cursor rules | High: fixes repeated corrections, makes runs cheaper and more consistent | S-M | Low: injected text is user-owned; prompt-injection surface is the user's own |
| 2 | Discuss mode (ask about the code or plan, no edits, no deploy) | Lovable Chat mode, Bolt Discussion mode, Base44 chat modes, Cursor ask mode | High: cheap exploration, fewer wasted build runs | M | Low-Med: new run mode must be read-only in the tool layer |
| 3 | Cost estimate before a run, plus usage view (per day, per build, per member) | Lovable credit meter, Replit effort pricing, Bolt token counters | High: users pay with their own key; trust and cap tuning | S-M | Low: read-only aggregates, same access checks as spend |
| 4 | Project starters: "Save this build as a starter" plus saved brief snippets | Lovable remix and templates, v0 templates, Bolt templates | Med-High: repeat work for teams; compounds with fork | S-M | Low-Med: copied files must pass the secret scan |
| 5 | Vision: model reads up to 3 reference images per run | Lovable, Bolt, v0, Replit all accept screenshots | High for UI work | M | Med: image content reaches the provider; blocked on uploads being on for a project |
| 6 | Start from an existing GitHub repo | Lovable, Bolt, Replit import | Med-High | L (2-3 days) | Med: untrusted repo content, size limits, secret scan |
| 7 | Public read-only share link for a build | Lovable and v0 share links, Replit | Med | L (2-3 days) | High: new unauthenticated surface over briefs and files |

Not recommended now (unchanged): database state in restore points, click-to-edit, automatic fix loop.

## Ranking for this week

1. Project instructions (S-M). Biggest quality gain per line of code, and it also lowers spend because users stop
   re-explaining.
2. Cost estimate and usage view (S-M). All data already exists in runs and events; no model changes.
3. Discuss mode (M). Second most praised pattern in competitors; reuses the run loop with a reduced tool set.
4. Project starters (S-M). Builds on fork and the starter gallery; mostly plumbing and UI.
5-7. Vision, repo import, share link: larger or blocked; queue after the four.

## Build sketches

### 1. Project instructions

Outcome: a "Rules for this project" box and a per-build "Notes" box; every run sees both, labeled as user text.

- Backend: add nullable `instructions` (Text, cap 4,000 chars) to `KaisenSettings` (project default) and
  `KaisenBuild` (override or append) in one Alembic migration. Prompt assembly in `app/kaisen/builder.py` appends a
  fenced "Project rules (written by the project owner; follow unless they conflict with platform rules)" block after
  the system prompt, never before it. Fork copies the build notes. Optional S add-on: a "Remember this" button on a
  feedback message that appends it to the build notes.
- Routes: extend `PUT /projects/{id}/kaisen` and add `PUT /kaisen/builds/{id}/instructions`. Edit rights follow the
  existing build-edit check; audit event `kaisen.instructions.update` with length only.
- Frontend: textarea with a counter in `KaisenSettingsView.vue`; a collapsible "Notes" card on `KaisenBuildView.vue`.
- Tests: `tests/test_kaisen_instructions.py` (cap, permissions, appears in assembled prompt after the platform block,
  fork copies, read-scope key cannot write, secret-looking input rejected by `secretscan`).
- Security: instructions are persisted into every prompt and into pushed repos only if the model echoes them; run
  `redact`/`secretscan` on save, state in the UI that the box is not for secrets, and make sure platform rules (web
  access limits, sensitive-path guards, K-series self-harm guards) sit after and override user text. A project member
  with edit rights can steer the builder, so audit the change and show the last editor.

### 2. Cost estimate and usage view

Outcome: "Estimated $0.10-0.35 for this run" beside the send button, and a Usage page with spend by day, build and
member against caps.

- Backend: `app/kaisen/usage.py` with `estimate_run(db, build, mode)` (median and p90 of the last 10 completed runs on
  this build, falling back to the model and effort default; clamp to remaining cap) and `usage_summary(db, project,
  days)` (group `KaisenRun.cost_usd` by day, build, user). Reuse `builder.spend_build` and the existing spend code.
- Routes: `GET /kaisen/builds/{id}/estimate`, `GET /projects/{id}/kaisen/usage?days=30`; extend `GET /kaisen/spend`
  only if the shapes line up. Members see only their own rows unless project admin.
- Frontend: estimate chip in the feedback and New build forms; a "Usage" section in `KaisenHomeView.vue` with a small
  inline-SVG bar chart and table (no chart library; follow the existing text-only action style).
- Tests: estimate with zero, few and many runs; cap clamp; member vs admin visibility; days bound (1-90); no N+1 (one
  grouped query).
- Security: no new secrets; the risk is cross-member spend disclosure, so test the visibility rule explicitly.

### 3. Discuss mode

Outcome: a "Discuss" toggle on the feedback box. The builder answers from the files and plan, writes nothing, deploys
nothing, and is capped lower (for example 6 turns, no web access, no package steward, no reviewer).

- Backend: add `mode` (`build` | `discuss`) to `KaisenRun`. In `app/kaisen/builder.py` the tool registry for discuss
  exposes only `read_file`, `list_files` and `finish` (answer text); write, deploy, run-test and web tools are absent,
  not merely discouraged. The answer lands in the conversation as an assistant message and does not create a snapshot
  or a bundle. New prompt `prompts/discuss.md`. Counts toward spend caps like any run.
- Routes: `POST /kaisen/builds/{id}/run` gains `mode`; `POST /kaisen/builds/{id}/feedback` the same. Worker passes it
  through unchanged.
- Frontend: segmented control (Build | Discuss) in `BuildConversation.vue`; discuss messages get a muted label and a
  "Turn into a build request" button that copies the text into the feedback box.
- Tests: discuss run never writes `KaisenFile`, never creates a snapshot or bundle, tool list excludes write tools,
  turn cap enforced, spend recorded, interrupt works, plan-first gate not triggered.
- Security: enforcement lives in the tool registry, with a test that fails if a new tool is added without a mode flag.
  Model output is still untrusted text rendered through the existing escaped transcript renderer. Tenant code still
  never runs in the worker.

### 4. Project starters and saved snippets

Outcome: "Save as starter" on a finished build; the starter appears in the New build gallery for that project only,
and "Use a saved brief" lists the project's past briefs and snippets.

- Backend: table `kaisen_starters` (project_id, name, brief, files bundle reference or file list, kaisen.json hints,
  created_by). Saving copies the build's current `KaisenFile` rows (cap 40 files, 1 MB) after `secretscan` and drops
  `uploads/`, `.env*` and anything under the sensitive-path guard. Creating from a starter reuses the fork code path in
  `routers/kaisen.py`. Snippets are a small `kaisen_snippets` table (title, text, 2,000 chars, 50 per project).
- Routes: `GET/POST/DELETE /projects/{id}/kaisen/starters`, `GET/POST/DELETE /projects/{id}/kaisen/snippets`;
  `POST /kaisen/builds` accepts `starter_id`.
- Frontend: extra section in `KaisenNewView.vue` beside the built-in cards; a "Save as starter" text action on the
  build page; delete confirmation like other destructive actions.
- Tests: scan blocks a file with a secret-shaped value (use a fixture such as `not-the-password`), cross-project
  access is 404, caps, fork parity, foundation files not duplicated into the starter (the runtime check K214 compares
  `foundation/` against the platform copy).
- Security: starters are stored tenant files that later seed another build in the same project only, so enforce the
  project boundary on every read. Do not allow cross-project or global sharing this week.

## Attack surface notes (all four)

Kaisen holds tenant Anthropic keys and build secrets, and its worker handles model output. None of these four adds an
unauthenticated route, a new pod, egress, or code execution in the worker. The additions to review are: user text
injected into prompts (1), a reduced-privilege run mode (3), cross-member spend visibility (2), and stored file
copies (4). Items 6 and 7 (repo import, share link) add untrusted input and an unauthenticated surface and need the
security-reviewer before any code.
