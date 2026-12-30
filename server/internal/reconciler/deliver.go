package reconciler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/seaburr/picopaas/server/internal/notify"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Sending the messages that wait in notification_outbox (app/notifications.py). A request never waits for that, except when
// someone tests a channel.

const (
	noticesAtOnce  = 50
	noticesFor     = 20 * time.Second // then the rest waits for the next round (K230)
	noticeAttempts = 4
	silentFor      = 5 * time.Minute // how long a channel's messages wait after one timed out (K230)
)

var noticeWaits = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute} // before the 2nd, 3rd and 4th attempt

// Deliver sends what is due.
func (r *Reconciler) Deliver(ctx context.Context) error {
	due, err := store.DueNotices(ctx, r.db, store.Now(), noticesAtOnce)
	if err != nil {
		return err
	}
	began, silent := time.Now(), map[int64]bool{}
	for _, n := range due {
		if time.Since(began) > noticesFor {
			break
		}
		if silent[n.ChannelID] {
			continue
		}
		c, err := store.FindChannel(ctx, r.db, n.ChannelID)
		if err != nil {
			return err
		}
		if c == nil || !c.Enabled {
			n.Status, n.Error = "failed", text("channel removed or disabled")
			if err := r.db.SaveNotice(ctx, r.db, n, store.Now()); err != nil {
				return err
			}
			continue
		}
		if silent[c.ID], err = r.send(ctx, n, c, noticeAttempts); err != nil {
			return err
		}
	}
	return nil
}

// TestChannel sends one message now and returns it with the outcome. It isn't tried again.
func (r *Reconciler) TestChannel(ctx context.Context, a *store.App, c *store.Channel) (*store.Notice, error) {
	n := &store.Notice{ChannelID: c.ID, AppID: a.ID, App: text(a.Name), Event: notify.Test, Message: notify.TestMessage, Status: "pending", Next: store.Now()}
	_, err := r.send(ctx, n, c, 1)
	return n, err
}

// send tries a message once and stores how it went. It reports whether the channel's address didn't answer in time.
func (r *Reconciler) send(ctx context.Context, n *store.Notice, c *store.Channel, most int64) (silent bool, err error) {
	now := store.Now()
	failed, final := r.post(ctx, n, c, now.Time)
	if ctx.Err() != nil {
		return false, ctx.Err() // we are stopping, and that isn't the channel's fault
	}
	silent = errors.Is(failed, notify.ErrTimeout)
	c.Tried = now
	n.Attempts++
	switch {
	case failed == nil:
		n.Status, c.Status, c.Error, c.Sent = "sent", text("sent"), sql.NullString{}, now
	case final || n.Attempts >= most:
		n.Status, c.Status = "failed", text("failed")
	default:
		wait := noticeWaits[min(int(n.Attempts), len(noticeWaits))-1]
		if silent {
			wait = max(wait, silentFor)
		}
		n.Next, c.Status = store.At(now.Add(wait)), text("retrying")
	}
	if failed != nil {
		n.Error = text(store.Cut(failed.Error(), 200))
		c.Error = n.Error
	}
	return silent, r.db.Tx(ctx, func(tx *store.Tx) error {
		if err := r.db.SaveNotice(ctx, tx, n, now); err != nil {
			return err
		}
		if err := store.ChannelTried(ctx, tx, c); err != nil || !silent {
			return err
		}
		return store.HoldNotices(ctx, tx, c.ID, store.At(now.Add(silentFor)))
	})
}

// post returns what is wrong, in words for the channel's owner, and whether another attempt would be useless.
func (r *Reconciler) post(ctx context.Context, n *store.Notice, c *store.Channel, now time.Time) (failed error, final bool) {
	address, err := r.box.Decrypt(c.URL)
	secret := ""
	if err == nil && c.Secret.String != "" {
		secret, err = r.box.Decrypt(c.Secret.String)
	}
	if err != nil {
		return errors.New("could not decrypt value"), true
	}
	if _, err := notify.Host(ctx, c.Kind, address, r.Notify.Resolve); err != nil { // its name may lead somewhere else by now
		return err, true
	}
	m := notify.Message{App: n.AppID, Name: n.App.String, Event: n.Event, Text: n.Message, Link: fmt.Sprintf("%s/apps/%d", r.cfg.PublicURL, n.AppID), At: now}
	if !n.App.Valid {
		m.Name = fmt.Sprintf("app %d", n.AppID)
	}
	body, err := m.Body(c.Kind)
	if err != nil {
		return err, true
	}
	status, err := r.Notify.Post(ctx, address, body, notify.Headers(secret, body, now))
	switch {
	case err != nil:
		return err, false
	case status >= 200 && status < 300:
		return nil, false
	}
	return fmt.Errorf("HTTP %d", status), status != 408 && status != 429 && status < 500
}
