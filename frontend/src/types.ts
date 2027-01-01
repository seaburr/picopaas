// Mirrors app/schemas.py exactly. Keep in sync with the backend by hand —
// there is no shared schema generation (yet).

export interface User {
  id: number
  email: string
  role: string
  app_limit: number
  max_apps?: number // GET /auth/me: hard per-account ceiling (applies to admins too)
  app_limit_effective?: number // GET /auth/me: the limit actually enforced
  status: UserStatus
  created_at: string
  timezone?: string | null // IANA name; null/absent = browser zone
  theme?: 'dark' | 'light' // colour theme; absent (older backend) = dark
  onboarding_dismissed?: boolean // GET /auth/me; true = the Getting started dialog is never shown again
  must_change_password?: boolean // true after an admin password reset
  // GET /auth/me only (optional until the backend ships them; treat undefined as "unknown, allow").
  features?: Features
  limits?: Limits
}

export interface Features {
  databases: boolean
  storage: boolean
  db_engines?: string[] // engines with free capacity now: a subset of ['mysql', 'pg']
  volumes?: boolean // persistent volumes enabled (off by default)
  kaisen?: boolean // Kaisen (Preview) enabled on this instance; hidden unless true
}

export interface Limits {
  cpu_limit_m: number
  mem_limit_mi: number
  cpu_request_m: number
  mem_request_mi: number
  image_mb: number
  db_mb: number
  bucket_mb: number
  ephemeral_mi?: number
  volume_max_gi?: number
  volume_default_gi?: number
  volume_override_max_gi?: number
  volume_default_mount_path?: string
  override: { cpu_min_m: number; cpu_max_m: number; mem_min_mi: number; mem_max_mi: number }
  owner_controls?: OwnerControls // GET /auth/me: slider ranges for a new app
}

// One owner-adjustable limit: value = effective now, owner = the owner's own choice (null = full ceiling).
export interface OwnerControl {
  value: number
  owner: number | null
  min: number
  max: number
}
export type OwnerKey = 'cpu_limit_m' | 'mem_limit_mi' | 'ephemeral_limit_mi' | 'storage_quota_mb'
export interface OwnerControls {
  cpu_limit_m: OwnerControl
  mem_limit_mi: OwnerControl
  ephemeral_limit_mi: OwnerControl
  storage_quota_mb: OwnerControl | null
}
export type OwnerResourcesPayload = Partial<Record<OwnerKey, number | null>>


export interface AppVolume {
  size_gi: number
  mount_path: string
  phase: 'Pending' | 'Bound' | null
}

export type UserStatus = 'pending' | 'active' | 'suspended' | 'rejected' | 'deleted'

export interface EnvVar {
  key: string
  value: string
  is_secret: boolean
}

export type ApiKeyScope = 'read' | 'full'

export interface ApiKey {
  id: number
  prefix: string
  created_at: string
  revoked_at: string | null
  name?: string | null
  scope?: ApiKeyScope
  last_used_at?: string | null
  disabled_at?: string | null
  disabled_reason?: string | null
}

// Returned only once, at creation time (app/schemas.py ApiKeyCreateOut) — the
// raw `key` is never stored or shown again after this response.
export interface ApiKeyCreated {
  id: number
  key: string
  prefix: string
  created_at: string
  name?: string | null
  scope?: ApiKeyScope
}

export interface UsageStat {
  size_bytes: number
  limit_bytes: number
  over_quota: boolean
}

export interface AppQuota {
  db: UsageStat | null
  storage: UsageStat | null
  volume?: UsageStat | null
}

export interface AppEvent {
  id?: number
  dismissed_at?: string | null
  at: string
  kind: 'disk' | 'evicted' | 'oom' | 'crashed' | 'rollback' | 'restore' | string
  message: string
}

export interface MetricsHistory {
  points: { ts: string; cpu_m: number; mem_mi: number; pods?: number; per_pod?: Record<string, { cpu_m: number; mem_mi: number }> }[]
  cpu_limit_m: number // PER POD
  mem_limit_mi: number // PER POD
  replicas?: number
  pods?: number
  cpu_capacity_m?: number // max(replicas, pods) x per-pod limit
  mem_capacity_mi?: number
}

export interface ImageVersion {
  digest: string
  image_ref: string
  created_at: string
  current: boolean
}

export interface App {
  id: number
  kaisen_build_id?: number | null
  project_id?: number | null
  owner_id: number
  name: string
  hostname: string
  platform_subdomain: string | null
  platform_host: string | null
  image: string
  image_digest?: string | null
  auto_update?: boolean
  image_checked_at?: string | null
  image_update_error?: string | null
  port: number
  want_db: boolean
  db_engine?: 'mysql' | 'pg'
  want_storage: boolean
  allow_sensitive_paths?: boolean
  status: string
  sleeping?: boolean // manual sleep: scaled to 0, status "sleeping"
  updating?: boolean // true = a new version is rolling out while the current one stays live
  status_detail: string | null
  // short machine code: image_pull | crash_loop | oom | not_ready | quota | root_image | unknown
  status_reason?: string | null
  created_at: string
  health_check_enabled: boolean
  health_check_path: string
  health_check_timeout_seconds?: number | null
  env: EnvVar[]
  retry_at?: string | null
  running_since?: string | null // when the current pod started (backend, optional)
  replicas?: number // desired replica count
  last_event?: AppEvent | null // newest restart event, only if under 24h old
  resources?: AppResources
  quota?: AppQuota
  custom_domain?: CustomDomain | null
  volume?: AppVolume | null
}

export interface CustomDomain {
  host: string
  status: 'pending' | 'active' | 'error'
  verified_at?: string | null
  error?: string | null
  challenge_host: string
  challenge_token: string
  cname_target: string
}

export interface ResourceValues {
  cpu_request_m: number
  cpu_limit_m: number
  mem_request_mi: number
  mem_limit_mi: number
  ephemeral_limit_mi: number
  db_max_connections: number
  db_quota_mb: number
  storage_quota_mb: number
  image_size_mb: number
  egress_mbit: number
}

// Effective values (override or platform default) plus the platform defaults for this app's engine.
export interface AppResources extends ResourceValues {
  overridden: boolean
  exceeds_platform_caps: boolean
  defaults: ResourceValues
  controls?: OwnerControls
  // Raw admin columns (null = platform default). The admin dialog prefills from these, never from the effective values.
  admin_values?: { [K in keyof ResourceValues]: number | null }
}

export interface ResourcesPatch {
  cpu_request_m?: number | null
  cpu_limit_m?: number | null
  mem_request_mi?: number | null
  mem_limit_mi?: number | null
  // null = platform default
  db_max_connections?: number | null
  ephemeral_limit_mi?: number | null
  db_quota_mb?: number | null
  storage_quota_mb?: number | null
  image_size_mb?: number | null
  egress_mbit?: number | null
  volume_size_gi?: number // grow-only, 1..admin ceiling, app must have a volume
}

// PATCH /admin/apps/{id}/resources returns the updated AdminApp.
export interface ResourcesPatchResult extends AdminApp {
  restarts_app: boolean
  exceeds_platform_caps: boolean
}

// For an image that isn't public. The token is only ever sent.
export interface RegistryLoginInput {
  username: string
  token: string
}

export interface SavedRegistryLogin {
  host: string
  username: string
  saved_at: string
  in_use: boolean
}

export interface AppCreatePayload {
  registry_login?: RegistryLoginInput
  name: string
  project_id?: number
  image: string
  port: number
  want_db: boolean
  db_engine?: 'mysql' | 'pg'
  want_storage: boolean
  allow_sensitive_paths?: boolean
  health_check_enabled?: boolean
  health_check_path?: string
  health_check_timeout_seconds?: number | null
  auto_update?: boolean
  volume?: { size_gi?: number; mount_path?: string }
  resources?: OwnerResourcesPayload
  env: EnvVar[]
}

// AppUpdate has no want_db/want_storage: the backend schema doesn't allow
// changing those after creation (app/schemas.py AppUpdate).
export interface AppUpdatePayload {
  registry_login?: RegistryLoginInput // goes with image
  name?: string
  image?: string
  port?: number
  allow_sensitive_paths?: boolean
  health_check_enabled?: boolean
  health_check_path?: string
  health_check_timeout_seconds?: number | null
  auto_update?: boolean
  volume?: { size_gi?: number; mount_path?: string }
  resources?: OwnerResourcesPayload // PATCH: omitted = unchanged, null = full ceiling
  env?: EnvVar[]
}

// app/schemas.py MASKED_VALUE — what the API returns in place of a secret's
// real value. Used by the env var editor to detect "unchanged" secrets.
export const MASKED_VALUE = '********'

// docs/ARCHITECTURE.md "Reference variables" — kept in sync with
// app/env_refs.py ALLOWED_REFS by hand.
export const DB_REFS = ['db.host', 'db.port', 'db.name', 'db.user', 'db.password', 'db.url', 'db.ca_cert', 'db.ca_cert_body', 'db.ca_file', 'db.tls']
export const STORAGE_REFS = [
  'storage.endpoint',
  'storage.region',
  'storage.bucket',
  'storage.access_key',
  'storage.secret_key',
]

export interface AdminUser {
  id: number
  email: string
  role: string
  app_limit: number
  app_limit_effective: number
  app_count: number
  api_key_count?: number // active (unrevoked) keys
  status: UserStatus
  suspended_reason?: string | null
  suspended_at?: string | null
  created_at: string
}

export interface DbServer {
  id: number
  name: string
  host: string
  port: number
  status: string
  engine: 'mysql' | 'pg'
  max_databases: number
  used: number
  pct: number
  warn: boolean
  // Live SQL metrics (admin health only); null when the server was unreachable.
  connections?: { used: number; running: number; max: number; max_used: number } | null
  data_size_bytes?: number | null
  uptime_seconds?: number | null
  error?: string | null
  disk_mb?: number | null
  // DO managed-DB host metrics; null when unavailable (host_metrics_error says why, null if simply not configured).
  host_metrics?: { cpu_pct: number | null; mem_pct: number | null; disk_pct: number | null } | null
  host_metrics_error?: string | null
}

export interface DbServerCreate {
  name: string
  host: string
  port: number
  engine: 'mysql' | 'pg'
  admin_user: string
  admin_password: string
  max_databases: number
}

export type AppWithCreated = App & { created: boolean }

export interface AdminApp {
  id: number
  name: string
  hostname: string
  status: string
  owner_id: number
  owner_email: string
  image: string
  created_at: string
  replicas: number
  want_db: boolean
  want_storage: boolean
  db_engine: 'mysql' | 'pg' | null
  platform_host: string | null
  volume?: AppVolume | null
  custom_domain: string | null // host only (not the CustomDomain object the app endpoints return)
  resources: AppResources
  suspended_via?: 'user' | 'project' | 'admin' | null
  suspended_reason?: string | null
  suspended_at?: string | null
}

export interface AuditEntry {
  id: number
  at: string
  actor_email: string | null
  action: string
  target_type: string
  target_id: string | number | null
  detail: string | null
}

export interface HealthNode {
  name: string
  ready: boolean
  age_s: number
  cpu_capacity_m: number
  cpu_allocatable_m: number
  cpu_requested_m: number
  cpu_used_m: number | null
  mem_capacity_mi: number
  mem_allocatable_mi: number
  mem_requested_mi: number
  mem_used_mi: number | null
  pods: number
  pods_capacity: number
  disk_capacity_mi?: number | null
  disk_allocatable_mi?: number | null
  conditions?: Record<string, boolean>
}

export interface HealthApp {
  id: number
  name: string
  owner_email: string
  status: string
  namespace: string
  pods_ready: number
  pods_total: number
  restarts: number
  cpu_used_m: number | null
  mem_used_mi: number | null
  cpu_limit_m: number // per pod
  mem_limit_mi: number // per pod
  replicas?: number
  cpu_capacity_m?: number // aggregate; the denominator for cpu_used_m
  mem_capacity_mi?: number
  pod_usage?: HealthPodUsage[]
}

export interface HealthPodUsage {
  name: string
  ready: boolean
  restarts: number
  cpu_used_m: number | null
  mem_used_mi: number | null
}

export interface HealthPlatform {
  name: string
  namespace: string
  ready: boolean
  restarts: number
  cpu_used_m: number | null
  mem_used_mi: number | null
}

export interface ClusterHealth {
  generated_at: string
  metrics_available: boolean
  errors: string[]
  cluster: { node_count: number; max_nodes: number | null; pods_total: number }
  nodes: HealthNode[]
  apps: HealthApp[]
  platform: HealthPlatform[]
  db_servers: DbServer[]
  security_alerts_open?: number
  statistics?: { apps_ever_deployed: number; kaisen_apps_ever_built: number; kaisen_runs_ever: number }
  users?: { total: number; active: number; pending: number; suspended: number; admins?: number }
  pending_users?: { id: number; email: string; created_at: string }[]
  workloads?: {
    apps_total: number
    by_status: Partial<Record<'running' | 'deploying' | 'pending' | 'error' | 'suspended', number>>
    with_db: number
    with_storage: number
    with_volume?: number
    by_db_engine?: { mysql: number; postgres: number }
  }
}

// Backups (app/routers/backups.py). Datetimes are naive UTC strings; use parseTs().
export type BackupKind = 'db' | 'volume' | 'bucket'
export interface BackupRun {
  id: number
  kind: BackupKind | string
  trigger: string
  status: 'queued' | 'running' | 'succeeded' | 'failed' | 'deleting' | string
  created_at: string
  started_at: string | null
  finished_at: string | null
  bytes_added: number | null
  repo_bytes: number | null
  snapshot_id: string | null
  snapshot_expired_at?: string | null // retention removed the snapshot: listed, not restorable
  error: string | null
  source_run_id: number | null
  // Absent before the async-export backend deploys: treat as null.
  export?: BackupRunExport | null
  failed_export?: BackupFailedExport | null
}
export interface BackupFailedExport { id: number; error: string | null; at: string | null }
export interface BackupRunExport {
  id: number
  status: 'queued' | 'running' | 'ready' | 'failed' | 'expired'
  available_until: string | null
  error?: string | null
}
export interface BackupSetPart {
  run_id: number
  kind: BackupKind | string
  status: 'queued' | 'running' | 'succeeded' | 'failed' | 'deleting' | string
  bytes_added: number | null
  error: string | null
  snapshot_expired_at?: string | null // retention removed the snapshot: not restorable
}
export interface BackupSet {
  id: number
  trigger: 'scheduled' | 'manual' | 'final' | string
  created_at: string
  finished_at: string | null
  status: 'running' | 'succeeded' | 'partial' | 'failed' | 'deleting' | string
  size_bytes: number
  parts: BackupSetPart[]
  export: BackupRunExport | null
  failed_export?: BackupFailedExport | null
}
export interface VolumeBackups {
  has_volume: boolean
  available: boolean
  note: string | null
}
export interface BackupKindStatus {
  kind: BackupKind | string
  last_backup_at: string | null
  last_status: string | null
  last_error: string | null
  last_bytes: number | null
  repo_bytes: number
}
export interface BackupsInfo {
  feature_enabled: boolean
  configured: boolean
  enabled: boolean
  schedule: 'daily' | 'weekly' | 'off' | string
  state: string
  kinds: BackupKindStatus[]
  // Absent on an older backend: the card falls back to a message.
  backups?: BackupSet[]
  volume_backups?: VolumeBackups
  runs: BackupRun[]
  next_backup_at: string | null
  last_backup_at: string | null
  last_success_at: string | null
  cap_bytes: number
  repo_bytes?: number
  admin_disabled?: boolean
  admin_disabled_reason?: string | null
  admin_disabled_message?: string | null
  max_held?: number
  held?: number
  manual_per_hour?: number
  export_per_hour?: number
  storage_full?: boolean
  cap_override?: boolean
}
export interface AdminBackupSets {
  app_id: number
  app_name: string
  owner_email: string | null
  deleted: boolean
  purge_after: string | null
  purged: boolean
  backups: BackupSet[]
}
export interface BackupExport {
  export_id: number
  run_id: number
  kind: string
  status: 'queued' | 'running' | 'ready' | 'failed' | 'expired'
  filename: string | null
  size_bytes: number | null
  url: string | null
  url_expires_in: number | null
  available_until: string | null
  error: string | null
  created_at: string
}

// ---- Admin settings (GET/PUT /admin/settings) ----
export interface PlatformSetting {
  key: string
  label: string
  description: string
  type: 'int' | 'bool' | 'str'
  unit: string
  value: number | boolean | string
  default: number | boolean | string
  placeholder?: string
  overridden: boolean
  ceiling_key?: string | null // on a Default setting: the Ceiling setting in the same row
  default_key?: string | null // on a Ceiling setting: its Default partner
  row?: string // one Settings row per tunable (Default and/or Ceiling column)
  row_label?: string
  column?: 'default' | 'ceiling'
  min: number | null
  max: number | null
  updated_at: string | null
  updated_by: string | null
}
export interface SettingsGroup { name: string; settings: PlatformSetting[] }

// ---- Admin health extras (GET /admin/health/backups, /admin/health/logs/pods) ----
export interface BackupTopApp {
  app_id: number; name: string; owner_email: string | null; deleted: boolean; purge_after?: string | null
  repo_bytes: number; db_bytes: number; volume_bytes: number; bucket_bytes: number
  cap_bytes?: number; full?: boolean; admin_disabled?: boolean
}
export interface BackupStorage {
  used_bytes: number; cap_bytes: number; used_pct: number | null; apps_with_backups: number
  top_apps: BackupTopApp[]; deleted_apps?: BackupTopApp[]; over_cap?: boolean; warning: string | null; note: string
}
export interface BackupFailure {
  run_id: number; app_id: number; app_name: string | null; app_deleted: boolean; owner_email: string | null
  kind: string; trigger: string; status: string; error: string | null; at: string | null; still_failing?: boolean; age_seconds?: number
}
export interface PlatformBackupRun {
  id: number; trigger: string; status: string; error: string | null; created_at: string; finished_at: string | null
  bytes_added: number | null; repo_bytes: number | null; snapshot_id: string | null
  downloadable?: boolean
  export?: { id: number; status: PlatformExportStatus; available_until: string | null } | null
}
export type PlatformExportStatus = 'queued' | 'running' | 'ready' | 'failed' | 'expired'
// POST /admin/platform-backups/{run_id}/download (202) and GET .../exports/{export_id}. url only on GET while ready.
export interface PlatformBackupExport {
  export_id: number
  run_id: number
  status: PlatformExportStatus
  created_at: string
  filename?: string | null
  available_until?: string | null
  url?: string | null
  size_bytes?: number | null
  error?: string | null
}
export interface PlatformDbBackup {
  enabled: boolean; active: boolean; interval_hours: number
  keep: { daily: number; weekly: number; monthly: number }
  last_success_at: string | null; repo_bytes: number | null; stale: boolean; runs: PlatformBackupRun[]
  download_per_hour?: number
  failed_download?: { id: number; snapshot_id: string | null; error: string | null; failed_at: string | null } | null
}
export interface BackupHealth {
  platform_db?: PlatformDbBackup
  enabled: boolean; configured: boolean; days: number
  storage: BackupStorage; failures: BackupFailure[]; stuck: BackupFailure[]
  sweeper?: { last_run_at: string | null; cleaned: Record<string, number>; errors: string[]; orphan_repos: (string | number)[] }
}
export interface PlatformPod { namespace: string; name: string; phase?: string; ready?: boolean; restarts?: number; containers: string[] }
export interface PlatformPods { namespaces: string[]; pods: PlatformPod[] }
export interface PlatformLogs { namespace: string; pod: string; container: string; previous: boolean; lines: string[]; truncated: boolean }

// GET /admin/users/{id}/api-keys (never includes the secret or hash).
export interface AdminApiKey {
  id: number
  prefix: string
  name: string | null
  scope: ApiKeyScope
  created_at: string
  last_used_at: string | null
  revoked_at: string | null
  disabled_at: string | null
  disabled_reason: string | null
}

// POST /admin/users/{id}/suspend-all (dry_run=true previews, changes nothing) and /restore-all.
export interface SuspendAllResult {
  dry_run: boolean
  user_id: number
  email: string
  projects: { id: number; name: string; is_personal: boolean; app_count: number; member_count: number; already_suspended: boolean }[]
  apps: { id: number; name: string; project_id: number | null }[]
  keys: { id: number; prefix: string; name: string | null; scope: string }[]
  projects_suspended: number
  apps_stopped: number
  keys_disabled: number
  kaisen_runs_signalled: number
}
export interface RestoreAllResult { user_id: number; email: string; projects_restored: number; apps_restored: number; keys_enabled: number }

export type ProjectRole = 'owner' | 'member'

export interface Project {
  id: number
  name: string
  slug: string
  is_personal: boolean
  role: ProjectRole
  member_count: number
  app_count: number
  app_limit: number | null
  app_limit_effective: number
  created_at: string
  status?: 'active' | 'suspended'
  suspended_at?: string | null
  suspended_reason?: string | null // owners only; null for other members
}

export interface ProjectMember {
  user_id: number
  email: string
  role: ProjectRole
  added_at: string
}

export interface ProjectInvite {
  id: number
  email: string | null
  role: ProjectRole
  created_at: string
  expires_at: string
}

export interface ProjectInviteCreated extends ProjectInvite {
  token: string
  path: string
}

export interface AdminProject {
  id: number
  name: string
  slug: string
  is_personal: boolean
  app_count: number
  member_count: number
  owner_emails: string[]
  app_limit: number | null
  app_limit_effective: number
  status: 'active' | 'suspended'
  suspended_reason: string | null
  suspended_at: string | null
  suspended_by_email: string | null
  kaisen_uploads_enabled?: boolean
  kaisen_web_search_enabled?: boolean
  kaisen_browser_errors_enabled?: boolean
}

export interface AdminProjectPage {
  items: AdminProject[]
  total: number
  limit: number
  offset: number
}

export interface ProjectFeatures {
  project_id: number
  name: string
  kaisen_web_search: boolean
  kaisen_uploads: boolean
  kaisen_browser_errors: boolean
}

// GET /admin/suspensions: flat list, newest first. Apps stopped by a project/user carry cause_type + cause_id.
export interface Suspension {
  type: 'user' | 'project' | 'app' | 'api_key'
  id: number
  name: string
  owner_email: string | null
  project_id: number | null
  project_name: string | null
  reason: string | null
  suspended_at: string | null
  suspended_by_id: number | null
  suspended_by_email: string | null
  cause_type: 'user' | 'project' | null
  cause_id: number | null
  app_count: number | null
  via: string | null
  is_personal: boolean | null
  user_id?: number | null // api_key: owner; id is the key id, name its prefix
  key_name?: string | null
  key_scope?: string | null
  suspend_all?: boolean | null // user: stopped by "suspend everything", so restore-all applies
}

// ---- Kaisen (Preview). Shapes per docs/design/kaisen-ui.md section 9; align with app/kaisen schemas. ----
// Mirrors app/kaisen: idle (never run) | queued | running | waiting (question) | done | stopped (cap, refusal,
// repeat detector) | error.
export type BuildStatus = 'idle' | 'queued' | 'running' | 'waiting' | 'done' | 'stopped' | 'error'

export interface KaisenBuild {
  id: number
  name: string
  status: BuildStatus
  app_id: number | null
  app_hostname: string | null
  app_status: string | null
  app?: { status?: string; updating?: boolean } | null
  file_count: number
  cost_usd: number
  last_run_at: string | null
  last_error: string | null
  open_questions: number
  created_by: { id: number; email: string }
  created_at: string
  forked_from_id?: number | null // list items: the build this one was forked from
  plan_first?: boolean
}

// Build detail of a fork: name null = the source build was deleted.
export interface KaisenForkedFrom { id: number; name: string | null; snapshot_id: number | null; secret_names: string[] }

export type KaisenRunMode = 'build' | 'discuss'

export interface KaisenInstructions {
  project: string
  project_updated_at: string | null
  project_updated_by: string | null
  build: string
  build_updated_at: string | null
  build_updated_by: string | null
  max: number
}

export interface KaisenRun {
  id: number
  kind: 'build' | 'feedback' | 'resume'
  mode?: KaisenRunMode // 'discuss': questions about the code, no files change
  status: BuildStatus
  summary: string | null
  request?: string | null // the full message that started a feedback run
  error: string | null
  cost_usd: number
  started_at: string
  finished_at: string | null
  step?: number | null
  last_tool?: string | null
  context_resets?: number | null
  transcript: { role: string; text: string }[] | null
  transcript_trimmed: boolean
  suggestions?: string[]
  review?: KaisenReview | null // null when only the package steward ran
  packages?: KaisenPackages | null
  has_diff?: boolean
  hang_retries?: number
  error_reason?: string | null
  notes?: { text: string; at: string }[] // hang / interrupt notices
}

export interface KaisenReview {
  verdict: 'approve' | 'changes' | 'skipped'
  model: string | null
  findings: string[]
  note: string | null
  response?: string[] // the builder's answer to the findings (fix round); present once it finished
  files_changed?: boolean // any file other than PLAN.md changed after the review
}

export interface KaisenPackages {
  verdict: 'current' | 'outdated' | 'skipped'
  model: string | null
  checked: number
  findings: string[]
  note: string | null
  requested?: string[] // kept at the version the request names (not upgraded)
  response?: string[]
  files_changed?: boolean
}

export interface KaisenTests {
  status: 'running' | 'pass' | 'fail' | 'timeout'
  ran_at: string | null
  tail: string | null
}

export interface KaisenInboxItem {
  id: number
  kind: 'question' | 'budget' | 'refusal' | 'error' | 'push' | 'deploy'
  text: string
  status: 'open' | 'answered' | 'dismissed'
  answer: string | null
  plan_confirm?: boolean // the one question that carries the plan to confirm
  created_at: string
}

export interface KaisenBuildDetail extends KaisenBuild {
  brief: string
  // Only on POST /kaisen/builds: why the first run did not start (no key, cap, paused); null when it started.
  start_error?: string | null
  project_id: number
  slug: string
  files: { path: string; size: number }[]
  runs: KaisenRun[]
  inbox: KaisenInboxItem[]
  spend: { build_usd: number; cap_build: number; month_usd: number; last30_usd: number; cap_month?: number }
  output: KaisenOutput
  can_run: boolean
  snapshots_kept?: number
  secrets?: KaisenBuildSecret[]
  tests?: KaisenTests | null
  uploads?: KaisenUploadsSummary
  push?: KaisenPushJob | null // newest push job
  moved?: KaisenMoved | null // set once the build has moved out of Kaisen: it's read-only then
  forked_from?: KaisenForkedFrom | null
  browser_errors?: KaisenBrowserErrors
  foundation?: KaisenFoundation | null // null/absent when the build doesn't use the app foundation
  instructions?: KaisenInstructions
}

// Never carries the password; GET reveal_path returns it once, to the build's creator.
export interface KaisenFoundation {
  enabled: boolean
  version: number | string | null
  signup: string | null
  roles: string[]
  admin_username: string
  password_ready: boolean
  reveal_path: string
}

export interface KaisenFoundationAdmin {
  username: string
  password: string
}

// GET/PUT /kaisen/builds/{id}/browser-errors. Static sites only; a change applies on the next preview deploy.
export interface KaisenBrowserErrors {
  browser_errors: boolean
  browser_errors_project_enabled: boolean
  browser_errors_enabled: boolean
  browser_errors_disabled_reason: string | null
  browser_errors_static_only: boolean
}

// docs/API.md: POST /kaisen/builds/{id}/push returns 202 with this job; poll GET .../push/{push_id}.
export interface KaisenPushJob {
  id: number
  build_id: number
  status: 'running' | 'done' | 'error'
  message: string
  error_code: string | null
  url: string | null
  pr_url: string | null
  created_at: string
  finished_at: string | null
}

// Matches docs/API.md 'Kaisen file uploads'.
export interface KaisenUploadsAvailability {
  uploads_enabled: boolean
  uploads_project_enabled: boolean
  uploads_platform_enabled: boolean
  uploads_disabled_reason: string | null
  uploads_not_enabled_label: string
  uploads_notice: string
}

export interface KaisenUploadsSummary extends KaisenUploadsAvailability {
  count: number
  asset_count: number
  reference_count: number
  asset_bytes: number
  ref_bytes: number
  max_files: number
  asset_limit_bytes: number
  ref_limit_bytes: number
  changed_since_deploy: boolean
}

export interface KaisenUpload {
  id: number
  kind: 'asset' | 'reference'
  path: string
  name: string
  name_orig: string
  mime: string
  ext: string
  size: number
  width: number | null
  height: number | null
  description: string
  version: number
  run_id?: number | null // the run that sent it with its message; null until the next run claims it
}

export interface KaisenUploadQuota {
  count: number
  max_files: number
  asset_bytes: number
  asset_limit_bytes: number
  ref_bytes: number
  ref_limit_bytes: number
  project_bytes: number
  project_limit_bytes: number
  user_bytes: number
  user_limit_bytes: number
  max_upload_bytes: number
}

export interface KaisenUploadList extends KaisenUploadsAvailability {
  uploads: KaisenUpload[]
  quota: KaisenUploadQuota
  notice: string
}

export interface KaisenUploadResult extends KaisenUpload {
  notes?: string[]
}

export interface KaisenUploadsFlag {
  project_id: number
  name: string
  kaisen_uploads_enabled: boolean
}

export interface KaisenUploadsPlatformSummary {
  platform_bytes: number
  platform_limit_bytes: number
  percent: number
  warn: boolean
  files: number
  blocklist_entries: number
}

export interface KaisenBuildSecret {
  name: string
  value: string // always masked by the API
  updated_at: string
}

export interface KaisenSecretsResult {
  secrets: KaisenBuildSecret[]
  applies_on_next_deploy: boolean
}

export interface KaisenMember {
  user_id: number
  email: string
  role: string
  cap_day: number | null
  cap_build: number | null
  spend_today_usd: number
}

export interface KaisenMembers {
  project_id: number
  can_edit: boolean
  members: KaisenMember[]
}

export interface KaisenMoved {
  reason: 'edited' | 'by_hand'
  message: string | null
  url: string | null // the change on GitHub
  app_id: number | null
  app_name: string | null
  stuck: string | null // why it can't return
}

// GET /apps/{id}/moved: an app that Kaisen made and doesn't update any more. build_id is null when the build was deleted or belongs to another project.
export interface KaisenMovedApp {
  build_id: number | null
  build_name: string | null
  on_runtime: boolean
  reason: 'edited' | 'by_hand' | null
  message: string | null
  url: string | null
  stuck: string | null
  repo: string | null
  branch: string | null
  health_path: string | null
  dockerfile: boolean | null
}

export interface KaisenOutput {
  mode: 'download' | 'github'
  repo: string | null
  branch: string | null
  push_on_finish: boolean
  open_pr: boolean
  auth: 'project' | 'build'
  token: KaisenSecretState
  project_token_set: boolean
  can_push: boolean
  pr_url?: string | null
}

// Editable output fields (build page and New build); outputPayload() maps them to the wire body.
export interface KaisenOutputForm {
  output_mode: 'download' | 'github'
  github_repo: string
  github_branch: string
  github_auth: 'project' | 'build'
  github_token: string
  clear_github_token: boolean
  push_on_finish: boolean
  open_pr: boolean
}

// Wire body of PUT /kaisen/builds/{id}/output and POST /kaisen/builds `output` (app/routers/kaisen.py OutputIn,
// extra fields are rejected).
export interface KaisenOutputPayload {
  mode: 'download' | 'github'
  repo: string
  branch: string
  auth: 'project' | 'build'
  github_token?: string
  clear_github_token?: boolean
  push_on_finish: boolean
  open_pr: boolean
}

export interface KaisenFile {
  path: string
  size: number
  content: string | null
  binary: boolean
  truncated: boolean
}

export interface KaisenSecretState {
  set: boolean
  last4: string | null
}

export interface KaisenSettings {
  anthropic_key: KaisenSecretState
  model: string
  improve_model?: string
  effort: string
  models: string[]
  efforts: string[]
  reviewer?: 'off' | 'on'
  reviewer_model?: string
  reviewer_modes?: string[]
  reviewer_default_model?: string
  package_steward?: 'off' | 'on'
  package_steward_modes?: string[]
  plan_first?: boolean
  cap_run: number
  cap_day: number
  cap_build: number
  github_token: KaisenSecretState
  uploads_enabled?: boolean
  uploads_disabled_reason?: string | null
  uploads_not_enabled_label?: string
  uploads_notice?: string
  web_access: boolean
  web_project_enabled?: boolean // false: a platform admin turned web search off for this project
  web_disabled_reason?: string | null
  web_allowed_domains: string[]
  web_supported: boolean
  web_models: string[]
  web_note: string
  web_search_usd: number
  web_domains_max: number
  brief_max?: number
  feedback_max?: number
  instructions?: string
  instructions_max?: number
  instructions_updated_at?: string | null
  instructions_updated_by?: string | null
  can_edit: boolean
  updated_at: string | null
}

export interface KaisenSettingsPayload {
  anthropic_key?: string
  clear_anthropic_key?: boolean
  model: string
  effort: string
  reviewer?: 'off' | 'on'
  reviewer_model?: string
  package_steward?: 'off' | 'on'
  plan_first?: boolean
  cap_run: number
  cap_day: number
  cap_build: number
  github_token?: string
  clear_github_token?: boolean
  web_access?: boolean
  web_allowed_domains?: string[]
  instructions?: string
}

export interface KaisenSpend {
  month_usd: number
  last30_usd: number
  cap_day: number
  today_usd: number
}

export type SpendWindow = '1d' | '7d' | '30d'
export interface ProjectSpend {
  project_id: number
  window: SpendWindow
  totals: Record<SpendWindow, number>
  builds: { build_id: number; build_title: string; build_deleted: boolean; app_id: number | null; app_name: string | null; usd: number; runs: number; last_run_at: string | null }[]
  project_level: { usd: number; calls: number; last_at: string | null }
  members: { user_id: number; email: string; usd: number }[]
  members_scope: 'all' | 'self'
  daily: { date: string; usd: number }[]
}

export interface KaisenTestResult {
  ok: boolean
  message: string
}

export interface KaisenSnapshot {
  id: number
  run_id: number | null
  run_number: number | null
  kind: 'run_start' | 'before_restore' | 'pre_foundation'
  created_at: string
  files_count: number
  bytes: number
}

export interface KaisenDiff {
  from: string
  to: string
  added: string[]
  removed: string[]
  changed: { path: string; diff: string }[]
  truncated: boolean
}

export interface KaisenRestoreResult {
  restored: boolean
  files_count: number
  before_restore_snapshot_id: number | null
  missing_uploads?: string[]
}

// GET /apps/{id}/advice and GET /admin/advice (health advisor, phase 1). Sorted critical, warning, info.
export type AdviceSeverity = 'critical' | 'warning' | 'info'
export type AdviceAction =
  | { kind: 'set_resource'; label: string; field: string; from: number; to: number; unit: string; restarts_app: boolean }
  | { kind: 'rollback'; label: string; digest: string; restarts_app: true }
  | { kind: 'link'; label: string; to: string }
export interface AdviceFinding {
  rule: string
  severity: AdviceSeverity
  title: string
  evidence: string
  action: AdviceAction | null
}
export interface AdminAdviceFinding extends AdviceFinding {
  app_id: number
  app_name: string
  project_id: number | null
  project_name: string | null
  owner_email: string | null
}

// GET /admin/security-alerts (platform admin, web login). Times are naive UTC; acknowledged_by is a user id.
export type SecurityAlertSeverity = 'high' | 'medium' | 'low'
export interface SecurityAlert {
  id: number
  kind: string
  severity: SecurityAlertSeverity
  subject_type: 'user' | 'api_key' | 'project' | 'app' | null
  subject_id: string | null
  message: string
  evidence: Record<string, unknown>
  first_seen: string
  last_seen: string
  count: number
  acknowledged_at: string | null
  acknowledged_by: number | null
}

// GET /apps/{id}/wiring (app/routers/wiring.py). The app itself is "app:<id>" in edges but not in nodes.
export interface WiringSeriesPoint { ts: string; cpu_m: number; memory_mb: number; pods: number }
export interface WiringApp {
  id: number
  name: string
  status: string
  health: 'healthy' | 'unhealthy' | 'suspended' | 'starting' | string
  image: string
  url: string
  replicas: number
  cpu_m_limit: number
  memory_mb_limit: number
  last_deploy_at: string | null
  latest_cpu_m: number | null
  latest_memory_mb: number | null
  latest_pods: number
  latest_cpu_m_per_pod: number | null
  latest_memory_mb_per_pod: number | null
  series: WiringSeriesPoint[]
  restarts: number
}
export interface WiringNode {
  id: string
  kind: 'db' | 'bucket' | 'volume' | 'backups' | 'domain' | 'service' | 'app' | string
  label: string
  status: string
  detail: Record<string, unknown>
  link: { page: 'settings' | 'health' | 'backups' | string; anchor: string | null; app_id: number } | null
}
export interface WiringEdge { from: string; to: string; kind: 'uses' | 'backed_up_to' | 'routes' | 'references' | string; label: string }
export interface Wiring { app: WiringApp; nodes: WiringNode[]; edges: WiringEdge[] }

// app/routers/notifications.py. The URL is write-only: only `url_masked` (https://host/...) comes back.
export type NotifyKind = 'slack' | 'discord' | 'webhook'
export interface NotificationChannel {
  id: number
  kind: NotifyKind
  name: string
  url_masked: string
  events: string[]
  enabled: boolean
  last_status: 'sent' | 'retrying' | 'failed' | null
  last_error: string | null
  last_attempt_at: string | null
  last_success_at: string | null
  created_at: string
  signing_secret?: string | null // webhook, create response only
}
export interface NotificationList {
  channels: NotificationChannel[]
  events: Record<string, string>
  max_channels: number
}
export interface NotificationInput {
  kind: NotifyKind
  name: string
  url: string
  events: string[]
  enabled: boolean
}

// Scheduled jobs and one-off runs (app/routers/jobs.py).
export type FiringStatus = 'pending' | 'running' | 'succeeded' | 'failed'
export interface JobFiring {
  name: string
  status: FiringStatus
  reason: string | null
  created_at: string | null
  started_at: string | null
  finished_at: string | null
}
export interface AppJob {
  id: number
  name: string
  schedule: string
  // What actually runs: the backend spreads minute-0 and */N schedules by a per-app offset. Absent on older servers.
  effective_schedule?: string
  command: string[]
  enabled: boolean
  state: 'active' | 'disabled' | 'paused'
  created_at: string
  last_run: JobFiring | null
  runs: JobFiring[]
}
export interface JobInput {
  name: string
  schedule: string
  command: string[]
  enabled: boolean
}
export type RunStatus = 'pending' | 'running' | 'succeeded' | 'failed' | 'expired'
export interface AppRun {
  id: number
  command: string[]
  timeout_seconds: number
  status: RunStatus
  reason: string | null
  created_at: string
  started_at: string | null
  finished_at: string | null
}
export interface JobLogs {
  lines: string[]
  truncated: boolean
  note: string | null
}

export interface DeployHook {
  enabled: boolean
  prefix: string | null
  created_at: string | null
  last_triggered_at: string | null
}
// Returned once by POST /apps/{id}/deploy-hook.
export interface DeployHookCreated extends DeployHook {
  token: string
  url: string
}

// GET /admin/abuse/* (app/routers/admin_abuse.py; platform admin, web login). Times are naive UTC.
export interface AbuseAlert {
  id: number
  kind: string
  severity: SecurityAlertSeverity
  message: string
  evidence: Record<string, unknown>
  first_seen: string
  last_seen: string
  count: number
  acknowledged_at: string | null
  acknowledged_by: number | null
}
export interface AbuseSummary {
  open: number
  by_kind: Record<string, { high: number; medium: number; low: number; total: number }>
  by_severity: Record<SecurityAlertSeverity, number>
  apps_flagged_24h: number
  apps_flagged_7d: number
}
export interface AbuseApp {
  app_id: number
  name: string
  hostname: string
  image: string
  owner_id: number
  owner_email: string
  owner_status: string
  project_id: number | null
  project: string | null
  status: string
  deleted: boolean
  open_kinds: { kind: string; severity: SecurityAlertSeverity }[]
  max_severity: SecurityAlertSeverity | null
  open_alerts: number
  first_seen: string
  last_seen: string
  alerts: AbuseAlert[]
}
export interface AbuseDetail extends Omit<AbuseApp, 'open_kinds' | 'max_severity' | 'open_alerts' | 'first_seen' | 'last_seen'> {
  denylist_match: string | null
  suspended_via: string | null
  suspended_reason: string | null
  owner_is_admin: boolean
  cpu_limit_m: number
  cpu_window_hours: number
  cpu: { ts: string; cpu_m: number; pods: number; limit_m: number }[]
  traffic_sampling_enabled: boolean
  traffic_window_hours: number
  traffic: { ts: string; rx_bytes: number; tx_bytes: number }[]
}
