package store

import "context"

// RegistryLogin is an app's account at a registry, for images that aren't public. An app has at most one for each, so that
// going back to an image in another registry still works. Token is encrypted.
type RegistryLogin struct {
	AppID             int64
	Host, User, Token string
	SavedAt           Time
}

// RegistryLogins lists the logins that match a condition.
func RegistryLogins(ctx context.Context, q Q, where literal, args ...any) ([]*RegistryLogin, error) {
	return List(ctx, q, func(l *RegistryLogin) []any { return []any{&l.AppID, &l.Host, &l.User, &l.Token, &l.SavedAt} },
		"SELECT app_id, host, username, token_encrypted, created_at FROM app_registry_logins WHERE "+where+" ORDER BY app_id, host", args...)
}

// LoginFor picks the login for a registry, or nil.
func LoginFor(all []*RegistryLogin, host string) *RegistryLogin {
	for _, l := range all {
		if l.Host == host {
			return l
		}
	}
	return nil
}

// SaveRegistryLogin stores a login in place of an earlier one for the same registry. The caller holds the app's lock.
func SaveRegistryLogin(ctx context.Context, tx *Tx, l *RegistryLogin) error {
	if _, err := ForgetRegistryLogin(ctx, tx, l.AppID, l.Host); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO app_registry_logins (app_id, host, username, token_encrypted, created_at) VALUES (?, ?, ?, ?, ?)",
		l.AppID, l.Host, l.User, l.Token, Now())
	return err
}

// ForgetRegistryLogin reports whether there was one.
func ForgetRegistryLogin(ctx context.Context, q Q, appID int64, host string) (bool, error) {
	return one(q.ExecContext(ctx, "DELETE FROM app_registry_logins WHERE app_id = ? AND host = ?", appID, host))
}
