package store

import (
	"context"
	"database/sql"
	"time"
)

// Notification channels, their messages, and deploy hooks.

// Channel is where an app's notifications go. URL and Secret are encrypted.
type Channel struct {
	ID, AppID              int64
	Kind, Name, URL, Host  string
	Secret                 sql.NullString // that messages are signed with
	Events                 Command
	Enabled                bool
	Status, Error          sql.NullString // of the last message
	Tried, Sent, CreatedAt Time
}

const channelsOf = "SELECT id, app_id, kind, name, url_encrypted, url_host, secret_encrypted, events, enabled, last_status, last_error, last_attempt_at, " +
	"last_success_at, created_at FROM notification_channels WHERE "

func (c *Channel) fields() []any {
	return []any{&c.ID, &c.AppID, &c.Kind, &c.Name, &c.URL, &c.Host, &c.Secret, &c.Events, &c.Enabled, &c.Status, &c.Error, &c.Tried, &c.Sent, &c.CreatedAt}
}

func Channels(ctx context.Context, q Q, appID int64) ([]*Channel, error) {
	return List(ctx, q, (*Channel).fields, channelsOf+"app_id = ? ORDER BY id", appID)
}

// FindChannel returns nil when there is no such channel.
func FindChannel(ctx context.Context, q Q, id int64) (*Channel, error) {
	c := &Channel{}
	return none(c, q.QueryRowContext(ctx, channelsOf+"id = ?", id).Scan(c.fields()...))
}

// AddChannel returns how many channels the app already has, and adds one when that is less than most (K231).
func (db *DB) AddChannel(ctx context.Context, c *Channel, by int64, most int) (had int, err error) {
	events, err := jsonList(c.Events)
	if err != nil {
		return 0, err
	}
	err = db.Locked(ctx, Locks{App: c.AppID}, func(tx *Tx) error {
		if had, err = Count(ctx, tx, "SELECT COUNT(*) FROM notification_channels WHERE app_id = ?", c.AppID); err != nil || had >= most {
			return err
		}
		c.ID, err = db.Insert(ctx, tx, "INSERT INTO notification_channels (app_id, kind, name, url_encrypted, url_host, secret_encrypted, events, enabled, created_by, "+
			"created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", c.AppID, c.Kind, c.Name, c.URL, c.Host, c.Secret, events, c.Enabled, by, Now())
		return err
	})
	return had, err
}

// SaveChannel stores what a channel's owner can change.
func SaveChannel(ctx context.Context, q Q, c *Channel) error {
	events, err := jsonList(c.Events)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, "UPDATE notification_channels SET name = ?, url_encrypted = ?, url_host = ?, events = ?, enabled = ? WHERE id = ?",
		c.Name, c.URL, c.Host, events, c.Enabled, c.ID)
	return err
}

func (db *DB) DeleteChannel(ctx context.Context, id int64) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM notification_outbox WHERE channel_id = ?", id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM notification_channels WHERE id = ?", id)
		return err
	})
}

// Notice is a message on its way to a channel.
type Notice struct {
	ID, ChannelID, AppID, Attempts int64
	Event, Message, Status         string
	Next                           Time
	Error                          sql.NullString
	App                            sql.NullString // the app's name
}

// DueNotices returns messages to send now, the oldest first.
func DueNotices(ctx context.Context, q Q, now Time, most int) ([]*Notice, error) {
	return List(ctx, q, func(n *Notice) []any {
		return []any{&n.ID, &n.ChannelID, &n.AppID, &n.Attempts, &n.Event, &n.Message, &n.Status, &n.Next, &n.Error, &n.App}
	}, "SELECT o.id, o.channel_id, o.app_id, o.attempts, o.event, o.message, o.status, o.next_attempt_at, o.last_error, a.name FROM notification_outbox o "+
		"LEFT JOIN apps a ON a.id = o.app_id WHERE o.status = 'pending' AND o.next_attempt_at <= ? ORDER BY o.id LIMIT ?", now, most)
}

// SaveNotice stores how sending went. A new message, one with id 0, is only ever stored like this.
func (db *DB) SaveNotice(ctx context.Context, q Q, n *Notice, now Time) (err error) {
	if n.ID == 0 {
		n.ID, err = db.Insert(ctx, q, "INSERT INTO notification_outbox (channel_id, app_id, event, message, status, attempts, next_attempt_at, last_error, created_at) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)", n.ChannelID, n.AppID, n.Event, n.Message, n.Status, n.Attempts, n.Next, n.Error, now)
		return err
	}
	_, err = q.ExecContext(ctx, "UPDATE notification_outbox SET status = ?, attempts = ?, next_attempt_at = ?, last_error = ? WHERE id = ?", n.Status, n.Attempts, n.Next,
		n.Error, n.ID)
	return err
}

// ChannelTried stores how the last message to a channel went.
func ChannelTried(ctx context.Context, q Q, c *Channel) error {
	_, err := q.ExecContext(ctx, "UPDATE notification_channels SET last_status = ?, last_error = ?, last_attempt_at = ?, last_success_at = ? WHERE id = ?",
		c.Status, c.Error, c.Tried, c.Sent, c.ID)
	return err
}

// HoldNotices has a channel's messages wait, because its address doesn't answer (K230).
func HoldNotices(ctx context.Context, q Q, channelID int64, until Time) error {
	_, err := q.ExecContext(ctx, "UPDATE notification_outbox SET next_attempt_at = ? WHERE channel_id = ? AND status = 'pending' AND next_attempt_at < ?",
		until, channelID, until)
	return err
}

// PurgeNotices deletes old messages that were sent or given up.
func PurgeNotices(ctx context.Context, q Q, age time.Duration) error {
	_, err := q.ExecContext(ctx, "DELETE FROM notification_outbox WHERE status != 'pending' AND created_at < ?", At(time.Now().Add(-age)))
	return err
}

// Hook is an app's deploy hook. Only a hash of its token is stored.
type Hook struct {
	Hash, Prefix    sql.NullString // Prefix is the start of the token, for people to tell tokens apart
	CreatedAt, Last Time
	By              sql.NullInt64
}

// HookOf returns the deploy hook of an app; one without a hash means that it has none.
func HookOf(ctx context.Context, q Q, appID int64) (*Hook, error) {
	h := &Hook{}
	return none(h, q.QueryRowContext(ctx, "SELECT deploy_hook_hash, deploy_hook_prefix, deploy_hook_created_at, deploy_hook_last_at, deploy_hook_created_by "+
		"FROM apps WHERE id = ? AND deleted_at IS NULL", appID).Scan(&h.Hash, &h.Prefix, &h.CreatedAt, &h.Last, &h.By))
}

// SetHook replaces an app's deploy hook. The zero Hook takes it away.
func SetHook(ctx context.Context, q Q, appID int64, h *Hook) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET deploy_hook_hash = ?, deploy_hook_prefix = ?, deploy_hook_created_at = ?, deploy_hook_last_at = NULL, "+
		"deploy_hook_created_by = ? WHERE id = ?", h.Hash, h.Prefix, h.CreatedAt, h.By, appID)
	return err
}

// HookUsed notes the time of a deploy.
func HookUsed(ctx context.Context, q Q, appID int64, hash string) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET deploy_hook_last_at = ? WHERE id = ? AND deploy_hook_hash = ?", Now(), appID, hash)
	return err
}

// HookDeploy has an app run another image. It returns false when meanwhile, as the registry was asked, the hook was replaced
// or the app was put to sleep, suspended or deleted.
func HookDeploy(ctx context.Context, q Q, appID int64, hash, image string, digest sql.NullString, runAs sql.NullInt64) (bool, error) {
	checked := Time{}
	if digest.Valid {
		checked = Now()
	}
	return one(q.ExecContext(ctx, "UPDATE apps SET image = ?, image_digest = ?, run_as_uid = ?, image_update_error = NULL, rejected_digest = NULL, "+
		"image_checked_at = COALESCE(?, image_checked_at), "+Requeue+", status_detail = NULL, status_reason = NULL WHERE id = ? AND deploy_hook_hash = ? "+
		"AND sleeping = FALSE AND status != 'suspended' AND deleted_at IS NULL", image, digest, runAs, checked, appID, hash))
}
