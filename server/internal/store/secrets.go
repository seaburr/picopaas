package store

import (
	"context"
	"database/sql"
	"log/slog"
)

// secrets are the encrypted columns: how to read one, and how to replace a value that is still the same.
var secrets = [][2]literal{
	{"SELECT id, value_encrypted FROM app_env_vars", "UPDATE app_env_vars SET value_encrypted = ? WHERE id = ? AND value_encrypted = ?"},
	{"SELECT id, admin_password_encrypted FROM db_servers", "UPDATE db_servers SET admin_password_encrypted = ? WHERE id = ? AND admin_password_encrypted = ?"},
	{"SELECT id, password_encrypted FROM app_databases", "UPDATE app_databases SET password_encrypted = ? WHERE id = ? AND password_encrypted = ?"},
	{"SELECT id, secret_key_encrypted FROM app_storage", "UPDATE app_storage SET secret_key_encrypted = ? WHERE id = ? AND secret_key_encrypted = ?"},
	{"SELECT id, token_encrypted FROM app_registry_logins", "UPDATE app_registry_logins SET token_encrypted = ? WHERE id = ? AND token_encrypted = ?"},
	{"SELECT app_id, repo_password_enc FROM app_backup_config WHERE repo_password_enc IS NOT NULL", "UPDATE app_backup_config SET repo_password_enc = ? WHERE app_id = ? AND repo_password_enc = ?"},
	{"SELECT project_id, anthropic_key_enc FROM kaisen_settings WHERE anthropic_key_enc IS NOT NULL", "UPDATE kaisen_settings SET anthropic_key_enc = ? WHERE project_id = ? AND anthropic_key_enc = ?"},
	{"SELECT project_id, github_token_enc FROM kaisen_settings WHERE github_token_enc IS NOT NULL", "UPDATE kaisen_settings SET github_token_enc = ? WHERE project_id = ? AND github_token_enc = ?"},
	{"SELECT id, github_token_enc FROM kaisen_builds WHERE github_token_enc IS NOT NULL", "UPDATE kaisen_builds SET github_token_enc = ? WHERE id = ? AND github_token_enc = ?"},
	{"SELECT id, value_enc FROM kaisen_secrets", "UPDATE kaisen_secrets SET value_enc = ? WHERE id = ? AND value_enc = ?"},
	{"SELECT id, url_encrypted FROM notification_channels", "UPDATE notification_channels SET url_encrypted = ? WHERE id = ? AND url_encrypted = ?"},
	{"SELECT id, secret_encrypted FROM notification_channels WHERE secret_encrypted IS NOT NULL", "UPDATE notification_channels SET secret_encrypted = ? WHERE id = ? AND secret_encrypted = ?"},
}

// Reencrypt has renew look at every stored secret, after the platform's key changed. It returns the value under the current
// key, the same one if that is what it was encrypted with, or an error if no key fits; such a value is left alone.
func (db *DB) Reencrypt(ctx context.Context, renew func(token string) (string, error)) (renewed, unreadable int, err error) {
	type row struct {
		id    int64
		token string
	}
	for _, s := range secrets {
		rows, err := List(ctx, db, func(r *row) []any { return []any{&r.id, &r.token} }, s[0])
		if err != nil {
			return renewed, unreadable, err
		}
		for _, r := range rows {
			token, err := renew(r.token)
			if err != nil {
				unreadable++
				continue
			}
			if token == r.token {
				continue
			}
			ok, err := one(db.ExecContext(ctx, s[1], token, r.id, r.token))
			if err != nil {
				return renewed, unreadable, err
			}
			if ok {
				renewed++
			}
		}
	}
	return renewed, unreadable, nil
}

// SyncDBServer makes the platform's own database server known, or updates it to what its environment says now. s.Token is
// the password encrypted anew, which is stored only if same says that the stored one is another. flavor updates that too.
func (db *DB) SyncDBServer(ctx context.Context, s DBServer, flavor bool, same func(token string) bool) error {
	found, err := DBServers(ctx, db, "s.name = ?", s.Name)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		if s.Engine == "mysql" { // an administrator may have added others and removed this one
			if any, err := db.EngineHasServer(ctx, "mysql"); err != nil || any {
				return err
			}
		}
		s.Status = "active"
		_, err := db.AddDBServer(ctx, &s)
		if err == nil {
			slog.Info("added the platform's database server", "name", s.Name)
		} else if IsIntegrity(err) { // another replica did
			err = nil
		}
		return err
	}
	old := *found[0]
	now := old
	now.Host, now.Port, now.User = s.Host, s.Port, s.User
	if s.CA.Valid && (s.Engine == "pg" || !old.CA.Valid) {
		now.CA = s.CA
	}
	if flavor {
		now.Flavor = s.Flavor
	}
	if !same(old.Token) {
		now.Token = s.Token
	}
	if now == old {
		return nil
	}
	_, err = db.ExecContext(ctx, "UPDATE db_servers SET host = ?, port = ?, admin_user = ?, admin_password_encrypted = ?, ca_cert = ?, flavor = ? WHERE id = ?",
		now.Host, now.Port, now.User, now.Token, now.CA, now.Flavor, old.ID)
	if err == nil {
		slog.Info("updated the platform's database server", "name", s.Name)
	}
	return err
}

// AddDBServer returns the new server's id. A name that is taken is an error that IsIntegrity knows.
func (db *DB) AddDBServer(ctx context.Context, s *DBServer) (int64, error) {
	return db.Insert(ctx, db, "INSERT INTO db_servers (name, engine, host, port, admin_user, admin_password_encrypted, max_databases, status, ca_cert, flavor, created_at) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", s.Name, s.Engine, s.Host, s.Port, s.User, s.Token, s.Room, s.Status, s.CA, s.Flavor, Now())
}

// ServerChange has what to change of a database server; nil stays as it is.
type ServerChange struct {
	Status, Flavor, Token *string
	Room                  *int64
	CA                    *sql.NullString
}

func (db *DB) ChangeDBServer(ctx context.Context, id int64, c ServerChange) error {
	return db.Tx(ctx, func(tx *Tx) (err error) {
		set := func(change bool, query literal, value any) {
			if change && err == nil {
				_, err = tx.ExecContext(ctx, query, value, id)
			}
		}
		set(c.Status != nil, "UPDATE db_servers SET status = ? WHERE id = ?", c.Status)
		set(c.Flavor != nil, "UPDATE db_servers SET flavor = ? WHERE id = ?", c.Flavor)
		set(c.Token != nil, "UPDATE db_servers SET admin_password_encrypted = ? WHERE id = ?", c.Token)
		set(c.Room != nil, "UPDATE db_servers SET max_databases = ? WHERE id = ?", c.Room)
		if c.CA != nil {
			set(true, "UPDATE db_servers SET ca_cert = ? WHERE id = ?", *c.CA)
		}
		return err
	})
}

// DeleteDBServer forgets a server, unless there are databases on it: then it returns how many.
func (db *DB) DeleteDBServer(ctx context.Context, id int64) (databases int, err error) {
	return databases, db.Tx(ctx, func(tx *Tx) error {
		if databases, err = Count(ctx, tx, "SELECT COUNT(*) FROM app_databases WHERE db_server_id = ?", id); err != nil || databases > 0 {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM db_servers WHERE id = ?", id)
		return err
	})
}
