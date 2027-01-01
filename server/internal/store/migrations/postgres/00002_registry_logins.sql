-- +goose Up
CREATE TABLE app_registry_logins (
	id SERIAL NOT NULL,
	app_id INTEGER NOT NULL,
	host VARCHAR(255) NOT NULL,
	username VARCHAR(255) NOT NULL,
	token_encrypted TEXT NOT NULL,
	created_at TIMESTAMP WITHOUT TIME ZONE NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT uq_app_registry_login UNIQUE (app_id, host),
	FOREIGN KEY(app_id) REFERENCES apps (id) ON DELETE CASCADE
);
