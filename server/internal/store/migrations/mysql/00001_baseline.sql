-- +goose Up
CREATE TABLE audit_log (
	id INTEGER NOT NULL AUTO_INCREMENT,
	at DATETIME NOT NULL,
	actor_id INTEGER,
	actor_email VARCHAR(255),
	action VARCHAR(64) NOT NULL,
	target_type VARCHAR(32),
	target_id VARCHAR(64),
	detail VARCHAR(255),
	PRIMARY KEY (id)
);
CREATE INDEX ix_audit_log_at ON audit_log (at);
CREATE TABLE auth_throttle (
	`key` VARCHAR(64) NOT NULL,
	window_start DATETIME NOT NULL,
	count INTEGER NOT NULL,
	PRIMARY KEY (`key`)
);
CREATE INDEX ix_auth_throttle_window_start ON auth_throttle (window_start);
CREATE TABLE db_servers (
	id INTEGER NOT NULL AUTO_INCREMENT,
	name VARCHAR(255) NOT NULL,
	host VARCHAR(255) NOT NULL,
	port INTEGER NOT NULL,
	admin_user VARCHAR(255) NOT NULL,
	admin_password_encrypted TEXT NOT NULL,
	max_databases INTEGER NOT NULL,
	status VARCHAR(16) NOT NULL,
	engine VARCHAR(8) NOT NULL DEFAULT 'mysql',
	ca_cert TEXT,
	flavor VARCHAR(16) NOT NULL DEFAULT 'do-managed',
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id)
);
CREATE UNIQUE INDEX ix_db_servers_name ON db_servers (name);
CREATE TABLE platform_init (
	id INTEGER NOT NULL,
	PRIMARY KEY (id)
);
CREATE TABLE platform_settings (
	`key` VARCHAR(64) NOT NULL,
	value VARCHAR(255) NOT NULL,
	updated_at DATETIME NOT NULL,
	updated_by VARCHAR(255),
	PRIMARY KEY (`key`)
);
CREATE TABLE security_alerts (
	id INTEGER NOT NULL AUTO_INCREMENT,
	kind VARCHAR(48) NOT NULL,
	severity VARCHAR(8) NOT NULL,
	subject_type VARCHAR(16),
	subject_id VARCHAR(64),
	message VARCHAR(255) NOT NULL,
	evidence JSON,
	first_seen DATETIME NOT NULL,
	last_seen DATETIME NOT NULL,
	count INTEGER NOT NULL,
	dedupe_key VARCHAR(160) NOT NULL,
	acknowledged_at DATETIME,
	acknowledged_by INTEGER,
	PRIMARY KEY (id),
	CONSTRAINT uq_security_alerts_dedupe_key UNIQUE (dedupe_key)
);
CREATE INDEX ix_security_alerts_last_seen ON security_alerts (last_seen);
CREATE TABLE users (
	id INTEGER NOT NULL AUTO_INCREMENT,
	email VARCHAR(255) NOT NULL,
	password_hash VARCHAR(255) NOT NULL,
	`role` VARCHAR(16) NOT NULL,
	app_limit INTEGER NOT NULL,
	status VARCHAR(16) NOT NULL DEFAULT 'active',
	created_at DATETIME NOT NULL,
	terms_accepted_at DATETIME,
	must_change_password BOOL NOT NULL DEFAULT '0',
	timezone VARCHAR(64),
	theme VARCHAR(8) NOT NULL DEFAULT 'dark',
	onboarding_dismissed BOOL NOT NULL DEFAULT false,
	suspended_reason VARCHAR(500),
	suspended_at DATETIME,
	suspended_by INTEGER,
	suspended_from VARCHAR(16),
	PRIMARY KEY (id)
);
CREATE UNIQUE INDEX ix_users_email ON users (email);
CREATE INDEX ix_users_status_created ON users (status, created_at);
CREATE TABLE api_keys (
	id INTEGER NOT NULL AUTO_INCREMENT,
	user_id INTEGER NOT NULL,
	hashed VARCHAR(64) NOT NULL,
	prefix VARCHAR(32) NOT NULL,
	name VARCHAR(64),
	scope VARCHAR(16) NOT NULL DEFAULT 'full',
	created_at DATETIME NOT NULL,
	last_used_at DATETIME,
	revoked_at DATETIME,
	disabled_at DATETIME,
	disabled_by INTEGER,
	disabled_reason VARCHAR(500),
	disabled_via VARCHAR(16),
	PRIMARY KEY (id),
	FOREIGN KEY(user_id) REFERENCES users (id)
);
CREATE UNIQUE INDEX ix_api_keys_hashed ON api_keys (hashed);
CREATE INDEX ix_api_keys_user_id ON api_keys (user_id);
CREATE TABLE kaisen_upload_blocklist (
	id INTEGER NOT NULL AUTO_INCREMENT,
	sha256 VARCHAR(64) NOT NULL,
	reason VARCHAR(200) NOT NULL,
	added_by INTEGER,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	UNIQUE (sha256),
	FOREIGN KEY(added_by) REFERENCES users (id)
);
CREATE TABLE platform_backup_runs (
	id INTEGER NOT NULL AUTO_INCREMENT,
	`trigger` VARCHAR(12) NOT NULL,
	status VARCHAR(12) NOT NULL,
	created_at DATETIME NOT NULL,
	started_at DATETIME,
	finished_at DATETIME,
	bytes_added BIGINT,
	repo_bytes BIGINT,
	snapshot_id VARCHAR(64),
	error VARCHAR(255),
	job_name VARCHAR(63),
	requested_by INTEGER,
	PRIMARY KEY (id),
	CONSTRAINT fk_platform_backup_runs_requested_by_users FOREIGN KEY(requested_by) REFERENCES users (id)
);
CREATE TABLE projects (
	id INTEGER NOT NULL AUTO_INCREMENT,
	name VARCHAR(255) NOT NULL,
	slug VARCHAR(80) NOT NULL,
	is_personal BOOL NOT NULL DEFAULT false,
	app_limit INTEGER,
	created_by INTEGER NOT NULL,
	created_at DATETIME NOT NULL,
	deleted_at DATETIME,
	status VARCHAR(16) NOT NULL DEFAULT 'active',
	suspended_at DATETIME,
	suspended_by INTEGER,
	suspended_reason VARCHAR(500),
	suspended_by_user BOOL NOT NULL DEFAULT false,
	suspended_kill_user_id INTEGER,
	kaisen_uploads_enabled BOOL NOT NULL DEFAULT false,
	kaisen_browser_errors_enabled BOOL NOT NULL DEFAULT false,
	kaisen_web_search_enabled BOOL NOT NULL DEFAULT true,
	PRIMARY KEY (id),
	UNIQUE (slug),
	FOREIGN KEY(created_by) REFERENCES users (id)
);
CREATE INDEX ix_projects_created_by ON projects (created_by);
CREATE TABLE apps (
	id INTEGER NOT NULL AUTO_INCREMENT,
	owner_id INTEGER NOT NULL,
	project_id INTEGER,
	kaisen_build_id INTEGER,
	name VARCHAR(255) NOT NULL,
	hostname VARCHAR(255) NOT NULL,
	image VARCHAR(512) NOT NULL,
	run_as_uid INTEGER,
	image_digest VARCHAR(80),
	auto_update BOOL NOT NULL DEFAULT true,
	image_checked_at DATETIME,
	image_update_error VARCHAR(255),
	image_update_error_dismissed BOOL NOT NULL DEFAULT false,
	rejected_digest VARCHAR(80),
	port INTEGER NOT NULL,
	want_db BOOL NOT NULL,
	db_engine VARCHAR(8) NOT NULL DEFAULT 'mysql',
	want_storage BOOL NOT NULL,
	allow_sensitive_paths BOOL NOT NULL DEFAULT false,
	health_check_enabled BOOL NOT NULL DEFAULT false,
	health_check_path VARCHAR(255) NOT NULL DEFAULT '/healthz',
	status VARCHAR(32) NOT NULL,
	status_detail VARCHAR(255),
	status_reason VARCHAR(32),
	deploying_since DATETIME,
	restart_nonce VARCHAR(32),
	rendered_hash VARCHAR(64),
	suspended_via VARCHAR(16),
	suspended_at DATETIME,
	suspended_by INTEGER,
	suspended_reason VARCHAR(500),
	error_count INTEGER NOT NULL DEFAULT '0',
	last_attempt_at DATETIME,
	error_retryable BOOL NOT NULL DEFAULT true,
	custom_domain VARCHAR(255),
	platform_subdomain VARCHAR(63),
	custom_domain_status VARCHAR(16),
	custom_domain_token VARCHAR(64),
	custom_domain_error VARCHAR(255),
	custom_domain_verified_at DATETIME,
	cpu_request_m INTEGER,
	cpu_limit_m INTEGER,
	mem_request_mi INTEGER,
	mem_limit_mi INTEGER,
	db_max_connections INTEGER,
	ephemeral_limit_mi INTEGER,
	db_quota_mb INTEGER,
	storage_quota_mb INTEGER,
	image_size_mb INTEGER,
	egress_mbit INTEGER,
	owner_cpu_limit_m INTEGER,
	owner_mem_limit_mi INTEGER,
	owner_ephemeral_limit_mi INTEGER,
	owner_storage_quota_mb INTEGER,
	health_check_timeout_seconds INTEGER,
	replicas INTEGER NOT NULL DEFAULT '1',
	volume_size_gi INTEGER,
	volume_mount_path VARCHAR(255),
	volume_phase VARCHAR(16),
	volume_used_bytes BIGINT,
	volume_used_at DATETIME,
	volume_stat_job VARCHAR(63),
	volume_stat_at DATETIME,
	deploy_hook_hash VARCHAR(64),
	deploy_hook_prefix VARCHAR(16),
	deploy_hook_created_at DATETIME,
	deploy_hook_created_by INTEGER,
	deploy_hook_last_at DATETIME,
	sleeping BOOL NOT NULL DEFAULT false,
	slept_at DATETIME,
	created_at DATETIME NOT NULL,
	deleted_at DATETIME,
	PRIMARY KEY (id),
	FOREIGN KEY(owner_id) REFERENCES users (id),
	CONSTRAINT fk_apps_project_id FOREIGN KEY(project_id) REFERENCES projects (id),
	CONSTRAINT uq_apps_custom_domain UNIQUE (custom_domain),
	CONSTRAINT uq_apps_platform_subdomain UNIQUE (platform_subdomain),
	CONSTRAINT uq_apps_deploy_hook_hash UNIQUE (deploy_hook_hash)
);
CREATE INDEX ix_apps_deleted_status ON apps (deleted_at, status);
CREATE UNIQUE INDEX ix_apps_hostname ON apps (hostname);
CREATE INDEX ix_apps_kaisen_build_id ON apps (kaisen_build_id);
CREATE INDEX ix_apps_owner_deleted ON apps (owner_id, deleted_at);
CREATE INDEX ix_apps_project_id ON apps (project_id);
CREATE TABLE kaisen_builds (
	id INTEGER NOT NULL AUTO_INCREMENT,
	project_id INTEGER NOT NULL,
	created_by INTEGER NOT NULL,
	name VARCHAR(255) NOT NULL,
	slug VARCHAR(80) NOT NULL,
	brief MEDIUMTEXT NOT NULL,
	app_id INTEGER,
	status VARCHAR(16) NOT NULL,
	created_at DATETIME NOT NULL,
	deleted_at DATETIME,
	output_mode VARCHAR(16) NOT NULL DEFAULT 'download',
	github_repo VARCHAR(255) NOT NULL DEFAULT '',
	github_branch VARCHAR(255) NOT NULL DEFAULT '',
	push_on_finish BOOL NOT NULL DEFAULT true,
	open_pr BOOL NOT NULL DEFAULT false,
	github_auth VARCHAR(16) NOT NULL DEFAULT 'project',
	github_token_enc TEXT,
	test_status VARCHAR(16),
	test_ran_at DATETIME,
	test_tail TEXT,
	forked_from_id INTEGER,
	forked_from_snapshot_id INTEGER,
	plan_first BOOL NOT NULL DEFAULT false,
	browser_errors BOOL NOT NULL DEFAULT false,
	used_web BOOL NOT NULL DEFAULT false,
	instructions TEXT,
	instructions_by INTEGER,
	instructions_at DATETIME,
	PRIMARY KEY (id),
	CONSTRAINT kaisen_builds_ibfk_2 FOREIGN KEY(project_id) REFERENCES projects (id),
	CONSTRAINT kaisen_builds_ibfk_1 FOREIGN KEY(created_by) REFERENCES users (id),
	UNIQUE (slug)
);
CREATE INDEX ix_kaisen_builds_created_by ON kaisen_builds (created_by);
CREATE INDEX ix_kaisen_builds_project_deleted ON kaisen_builds (project_id, deleted_at);
CREATE TABLE kaisen_member_limits (
	project_id INTEGER NOT NULL,
	user_id INTEGER NOT NULL,
	cap_day FLOAT,
	cap_build FLOAT,
	updated_by INTEGER,
	updated_at DATETIME NOT NULL,
	PRIMARY KEY (project_id, user_id),
	FOREIGN KEY(project_id) REFERENCES projects (id),
	FOREIGN KEY(user_id) REFERENCES users (id),
	FOREIGN KEY(updated_by) REFERENCES users (id)
);
CREATE TABLE kaisen_settings (
	project_id INTEGER NOT NULL,
	anthropic_key_enc TEXT,
	model VARCHAR(64) NOT NULL,
	effort VARCHAR(16) NOT NULL,
	cap_run FLOAT NOT NULL,
	cap_day FLOAT NOT NULL,
	cap_build FLOAT NOT NULL,
	github_token_enc TEXT,
	web_access BOOL NOT NULL DEFAULT false,
	web_allowed_domains JSON,
	reviewer VARCHAR(8) NOT NULL DEFAULT 'off',
	reviewer_model VARCHAR(64),
	package_steward VARCHAR(8) NOT NULL DEFAULT 'on',
	plan_first BOOL NOT NULL DEFAULT false,
	updated_by INTEGER,
	updated_at DATETIME NOT NULL,
	instructions TEXT,
	instructions_by INTEGER,
	instructions_at DATETIME,
	PRIMARY KEY (project_id),
	FOREIGN KEY(project_id) REFERENCES projects (id),
	FOREIGN KEY(updated_by) REFERENCES users (id)
);
CREATE TABLE project_invites (
	id INTEGER NOT NULL AUTO_INCREMENT,
	project_id INTEGER NOT NULL,
	email VARCHAR(255),
	token_hash VARCHAR(64) NOT NULL,
	`role` VARCHAR(16) NOT NULL,
	invited_by INTEGER NOT NULL,
	created_at DATETIME NOT NULL,
	expires_at DATETIME NOT NULL,
	accepted_at DATETIME,
	revoked_at DATETIME,
	PRIMARY KEY (id),
	FOREIGN KEY(project_id) REFERENCES projects (id),
	UNIQUE (token_hash),
	FOREIGN KEY(invited_by) REFERENCES users (id)
);
CREATE INDEX ix_project_invites_project_id ON project_invites (project_id);
CREATE TABLE project_members (
	id INTEGER NOT NULL AUTO_INCREMENT,
	project_id INTEGER NOT NULL,
	user_id INTEGER NOT NULL,
	`role` VARCHAR(16) NOT NULL,
	added_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT uq_project_member UNIQUE (project_id, user_id),
	FOREIGN KEY(project_id) REFERENCES projects (id),
	FOREIGN KEY(user_id) REFERENCES users (id)
);
CREATE INDEX ix_project_members_project_id ON project_members (project_id);
CREATE INDEX ix_project_members_user_id ON project_members (user_id);
CREATE TABLE app_backup_config (
	app_id INTEGER NOT NULL,
	enabled BOOL NOT NULL DEFAULT true,
	schedule VARCHAR(8) NOT NULL DEFAULT 'daily',
	admin_disabled BOOL NOT NULL DEFAULT false,
	admin_disabled_reason VARCHAR(255),
	max_bytes_override BIGINT,
	repo_password_enc TEXT,
	next_backup_at DATETIME,
	last_backup_at DATETIME,
	last_success_at DATETIME,
	last_status VARCHAR(16),
	last_error VARCHAR(255),
	db_last_backup_at DATETIME,
	db_last_status VARCHAR(16),
	db_last_error VARCHAR(255),
	db_last_bytes BIGINT,
	db_repo_bytes BIGINT NOT NULL DEFAULT '0',
	vol_last_backup_at DATETIME,
	vol_last_status VARCHAR(16),
	vol_last_error VARCHAR(255),
	vol_last_bytes BIGINT,
	vol_repo_bytes BIGINT NOT NULL DEFAULT '0',
	bucket_last_backup_at DATETIME,
	bucket_last_status VARCHAR(16),
	bucket_last_error VARCHAR(255),
	bucket_last_bytes BIGINT,
	bucket_repo_bytes BIGINT NOT NULL DEFAULT '0',
	deleted_retention_until DATETIME,
	purged_at DATETIME,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (app_id),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE INDEX ix_app_backup_config_next_backup_at ON app_backup_config (next_backup_at);
CREATE TABLE app_databases (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	db_server_id INTEGER NOT NULL,
	db_name VARCHAR(64) NOT NULL,
	db_user VARCHAR(32) NOT NULL,
	password_encrypted TEXT NOT NULL,
	size_bytes BIGINT NOT NULL,
	over_quota BOOL NOT NULL,
	db_conn_limit_applied INTEGER,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	UNIQUE (app_id),
	FOREIGN KEY(app_id) REFERENCES apps (id),
	FOREIGN KEY(db_server_id) REFERENCES db_servers (id)
);
CREATE INDEX ix_app_databases_db_server_id ON app_databases (db_server_id);
CREATE TABLE app_env_vars (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	`key` VARCHAR(255) NOT NULL,
	value_encrypted TEXT NOT NULL,
	is_secret BOOL NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT uq_app_env_vars_app_id_key UNIQUE (app_id, `key`),
	FOREIGN KEY(app_id) REFERENCES apps (id)
);
CREATE INDEX ix_app_env_vars_app_id ON app_env_vars (app_id);
CREATE TABLE app_events (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	at DATETIME NOT NULL,
	kind VARCHAR(16) NOT NULL,
	message VARCHAR(255) NOT NULL,
	dedupe_key VARCHAR(160) NOT NULL,
	dismissed_at DATETIME,
	PRIMARY KEY (id),
	CONSTRAINT uq_app_events_dedupe UNIQUE (app_id, dedupe_key),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE INDEX ix_app_events_app_at ON app_events (app_id, at, id);
CREATE TABLE app_image_history (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	digest VARCHAR(80) NOT NULL,
	image_ref VARCHAR(512) NOT NULL,
	run_as_uid INTEGER,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE INDEX ix_app_image_history_app_id ON app_image_history (app_id);
CREATE TABLE app_jobs (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	name VARCHAR(40) NOT NULL,
	schedule VARCHAR(100) NOT NULL,
	command JSON NOT NULL,
	enabled BOOL NOT NULL DEFAULT true,
	pending_delete BOOL NOT NULL DEFAULT false,
	applied_hash VARCHAR(64),
	source VARCHAR(12) NOT NULL DEFAULT 'user',
	created_by INTEGER,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT uq_app_jobs_app_name UNIQUE (app_id, name),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE TABLE app_metric_samples (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	ts DATETIME NOT NULL,
	cpu_m INTEGER NOT NULL,
	mem_mi INTEGER NOT NULL,
	pods INTEGER NOT NULL DEFAULT '1',
	per_pod TEXT,
	PRIMARY KEY (id),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE INDEX ix_app_metric_samples_app_ts ON app_metric_samples (app_id, ts);
CREATE TABLE app_runs (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	command JSON NOT NULL,
	deadline_seconds INTEGER NOT NULL,
	active_slot INTEGER,
	created_by INTEGER,
	stop_reason VARCHAR(120),
	exit_code INTEGER,
	result_reason VARCHAR(120),
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT uq_app_runs_active UNIQUE (app_id, active_slot),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE INDEX ix_app_runs_app_created ON app_runs (app_id, created_at);
CREATE TABLE app_storage (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	bucket VARCHAR(255) NOT NULL,
	endpoint VARCHAR(255) NOT NULL,
	region VARCHAR(64) NOT NULL,
	access_key VARCHAR(128) NOT NULL,
	secret_key_encrypted TEXT NOT NULL,
	size_bytes BIGINT NOT NULL,
	over_quota BOOL NOT NULL,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	UNIQUE (app_id),
	FOREIGN KEY(app_id) REFERENCES apps (id)
);
CREATE TABLE app_traffic_samples (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	ts DATETIME NOT NULL,
	rx_bytes BIGINT NOT NULL,
	tx_bytes BIGINT NOT NULL,
	PRIMARY KEY (id),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE INDEX ix_app_traffic_samples_app_ts ON app_traffic_samples (app_id, ts);
CREATE TABLE backup_sets (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	`trigger` VARCHAR(12) NOT NULL,
	created_at DATETIME NOT NULL,
	delete_status VARCHAR(8),
	image VARCHAR(512),
	image_digest VARCHAR(80),
	PRIMARY KEY (id),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE INDEX ix_backup_sets_app_created ON backup_sets (app_id, created_at, id);
CREATE TABLE kaisen_assets (
	id INTEGER NOT NULL AUTO_INCREMENT,
	build_id INTEGER NOT NULL,
	kind VARCHAR(16) NOT NULL,
	path VARCHAR(120) NOT NULL,
	name_orig VARCHAR(100) NOT NULL,
	mime VARCHAR(32) NOT NULL,
	ext VARCHAR(8) NOT NULL,
	size INTEGER NOT NULL,
	sha256 VARCHAR(64) NOT NULL,
	orig_sha256 VARCHAR(64) NOT NULL,
	width INTEGER,
	height INTEGER,
	description VARCHAR(200) NOT NULL,
	version INTEGER NOT NULL DEFAULT '1',
	run_id INTEGER,
	data LONGBLOB NOT NULL,
	created_by INTEGER,
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT uq_kaisen_asset_path UNIQUE (build_id, path),
	FOREIGN KEY(build_id) REFERENCES kaisen_builds (id),
	FOREIGN KEY(created_by) REFERENCES users (id)
);
CREATE INDEX ix_kaisen_assets_build_id ON kaisen_assets (build_id);
CREATE INDEX ix_kaisen_assets_orig_sha256 ON kaisen_assets (orig_sha256);
CREATE INDEX ix_kaisen_assets_sha256 ON kaisen_assets (sha256);
CREATE TABLE kaisen_bundles (
	id INTEGER NOT NULL AUTO_INCREMENT,
	build_id INTEGER NOT NULL,
	token_hash VARCHAR(64) NOT NULL,
	sha256 VARCHAR(64) NOT NULL,
	data LONGBLOB NOT NULL,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	FOREIGN KEY(build_id) REFERENCES kaisen_builds (id),
	UNIQUE (token_hash)
);
CREATE INDEX ix_kaisen_bundles_build_id ON kaisen_bundles (build_id);
CREATE TABLE kaisen_files (
	id INTEGER NOT NULL AUTO_INCREMENT,
	build_id INTEGER NOT NULL,
	path VARCHAR(200) NOT NULL,
	content MEDIUMTEXT NOT NULL,
	size INTEGER NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT uq_kaisen_file_path UNIQUE (build_id, path),
	FOREIGN KEY(build_id) REFERENCES kaisen_builds (id)
);
CREATE TABLE kaisen_inbox (
	id INTEGER NOT NULL AUTO_INCREMENT,
	build_id INTEGER NOT NULL,
	run_id INTEGER,
	kind VARCHAR(16) NOT NULL,
	text TEXT NOT NULL,
	answer TEXT,
	status VARCHAR(16) NOT NULL,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	FOREIGN KEY(build_id) REFERENCES kaisen_builds (id)
);
CREATE INDEX ix_kaisen_inbox_build_id ON kaisen_inbox (build_id);
CREATE TABLE kaisen_preview_logs (
	app_id INTEGER NOT NULL,
	text MEDIUMTEXT NOT NULL,
	captured_at DATETIME NOT NULL,
	PRIMARY KEY (app_id),
	FOREIGN KEY(app_id) REFERENCES apps (id)
);
CREATE TABLE kaisen_pushes (
	id INTEGER NOT NULL AUTO_INCREMENT,
	build_id INTEGER NOT NULL,
	started_by INTEGER,
	status VARCHAR(16) NOT NULL,
	message TEXT,
	error_code VARCHAR(32),
	url VARCHAR(500),
	pr_url VARCHAR(500),
	created_at DATETIME NOT NULL,
	finished_at DATETIME,
	PRIMARY KEY (id),
	FOREIGN KEY(build_id) REFERENCES kaisen_builds (id)
);
CREATE INDEX ix_kaisen_pushes_build_id ON kaisen_pushes (build_id);
CREATE TABLE kaisen_runs (
	id INTEGER NOT NULL AUTO_INCREMENT,
	build_id INTEGER NOT NULL,
	status VARCHAR(16) NOT NULL,
	kind VARCHAR(16) NOT NULL,
	mode VARCHAR(8) NOT NULL DEFAULT 'build',
	messages JSON NOT NULL,
	pending JSON,
	summary TEXT,
	suggestions JSON,
	review JSON,
	error TEXT,
	cost_usd FLOAT NOT NULL,
	lease_token VARCHAR(64),
	last_progress_at DATETIME,
	hang_retries INTEGER NOT NULL DEFAULT '0',
	attempt INTEGER NOT NULL DEFAULT '0',
	error_reason VARCHAR(16),
	started_by INTEGER,
	created_at DATETIME NOT NULL,
	finished_at DATETIME,
	PRIMARY KEY (id),
	FOREIGN KEY(build_id) REFERENCES kaisen_builds (id)
);
CREATE INDEX ix_kaisen_runs_build_id ON kaisen_runs (build_id);
CREATE INDEX ix_kaisen_runs_status ON kaisen_runs (status);
CREATE TABLE kaisen_secrets (
	id INTEGER NOT NULL AUTO_INCREMENT,
	build_id INTEGER NOT NULL,
	name VARCHAR(64) NOT NULL,
	value_enc TEXT NOT NULL,
	updated_by INTEGER,
	updated_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT uq_kaisen_secret_name UNIQUE (build_id, name),
	FOREIGN KEY(build_id) REFERENCES kaisen_builds (id),
	FOREIGN KEY(updated_by) REFERENCES users (id)
);
CREATE INDEX ix_kaisen_secrets_build_id ON kaisen_secrets (build_id);
CREATE TABLE kaisen_snapshots (
	id INTEGER NOT NULL AUTO_INCREMENT,
	build_id INTEGER NOT NULL,
	run_id INTEGER,
	kind VARCHAR(16) NOT NULL,
	created_at DATETIME NOT NULL,
	files_count INTEGER NOT NULL,
	bytes INTEGER NOT NULL,
	sha256 VARCHAR(64) NOT NULL,
	`blob` LONGBLOB NOT NULL,
	PRIMARY KEY (id),
	FOREIGN KEY(build_id) REFERENCES kaisen_builds (id) ON DELETE CASCADE
);
CREATE INDEX ix_kaisen_snapshots_build_id ON kaisen_snapshots (build_id);
CREATE TABLE notification_channels (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	kind VARCHAR(16) NOT NULL,
	name VARCHAR(64) NOT NULL,
	url_encrypted TEXT NOT NULL,
	url_host VARCHAR(255) NOT NULL,
	secret_encrypted TEXT,
	events JSON NOT NULL,
	enabled BOOL NOT NULL DEFAULT true,
	last_status VARCHAR(16),
	last_error VARCHAR(255),
	last_attempt_at DATETIME,
	last_success_at DATETIME,
	created_by INTEGER,
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
CREATE INDEX ix_notification_channels_app_id ON notification_channels (app_id);
CREATE TABLE backup_runs (
	id INTEGER NOT NULL AUTO_INCREMENT,
	app_id INTEGER NOT NULL,
	kind VARCHAR(8) NOT NULL,
	`trigger` VARCHAR(12) NOT NULL,
	status VARCHAR(12) NOT NULL,
	created_at DATETIME NOT NULL,
	started_at DATETIME,
	finished_at DATETIME,
	bytes_added BIGINT,
	repo_bytes BIGINT,
	snapshot_id VARCHAR(64),
	snapshot_expired_at DATETIME,
	error VARCHAR(255),
	job_name VARCHAR(63),
	source_run_id INTEGER,
	export_key VARCHAR(255),
	set_id INTEGER,
	PRIMARY KEY (id),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE,
	CONSTRAINT fk_backup_runs_set_id FOREIGN KEY(set_id) REFERENCES backup_sets (id) ON DELETE SET NULL
);
CREATE INDEX ix_backup_runs_app_created ON backup_runs (app_id, created_at, id);
CREATE INDEX ix_backup_runs_set_id ON backup_runs (set_id);
CREATE INDEX ix_backup_runs_status ON backup_runs (status);
CREATE TABLE kaisen_events (
	id INTEGER NOT NULL AUTO_INCREMENT,
	run_id INTEGER,
	build_id INTEGER,
	project_id INTEGER NOT NULL,
	model VARCHAR(64) NOT NULL,
	input_tokens INTEGER NOT NULL,
	cache_write_tokens INTEGER NOT NULL,
	cache_read_tokens INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL,
	web_searches INTEGER NOT NULL DEFAULT '0',
	user_id INTEGER,
	usd FLOAT NOT NULL,
	kind VARCHAR(16),
	at DATETIME NOT NULL,
	PRIMARY KEY (id),
	FOREIGN KEY(run_id) REFERENCES kaisen_runs (id)
);
CREATE INDEX ix_kaisen_events_build_id ON kaisen_events (build_id);
CREATE INDEX ix_kaisen_events_project_at ON kaisen_events (project_id, at);
CREATE INDEX ix_kaisen_events_run_id ON kaisen_events (run_id);
CREATE INDEX ix_kaisen_events_user_id ON kaisen_events (user_id);
CREATE TABLE notification_outbox (
	id INTEGER NOT NULL AUTO_INCREMENT,
	channel_id INTEGER NOT NULL,
	app_id INTEGER NOT NULL,
	event VARCHAR(24) NOT NULL,
	message VARCHAR(400) NOT NULL,
	status VARCHAR(12) NOT NULL,
	attempts INTEGER NOT NULL,
	next_attempt_at DATETIME NOT NULL,
	last_error VARCHAR(255),
	created_at DATETIME NOT NULL,
	PRIMARY KEY (id),
	FOREIGN KEY(channel_id) REFERENCES notification_channels (id) ON DELETE CASCADE
);
CREATE INDEX ix_notification_outbox_chan_event ON notification_outbox (channel_id, event, created_at);
CREATE INDEX ix_notification_outbox_due ON notification_outbox (status, next_attempt_at);
ALTER TABLE apps ADD CONSTRAINT fk_apps_kaisen_build FOREIGN KEY(kaisen_build_id) REFERENCES kaisen_builds (id);
