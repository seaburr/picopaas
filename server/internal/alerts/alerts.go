// Package alerts watches for what an administrator should look at: accounts that act faster than people do, and apps that
// look like proxies, scanners or miners. Port of app/security_alerts.py, app/abuse_signals.py and app/abuse_flows.py.
//
// It only tells administrators. Nothing here stops an app or an account. What an alert says is made of counts, ids and
// times: never an address that an app connected to, and never somebody else's email address.
package alerts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	Every    = 5 * time.Minute   // how often the rules are checked
	lookback = 120 * time.Minute // how much of the audit log they read
	mostRows = 500               // alerts that are kept
	ackedFor = 30 * 24 * time.Hour

	adminActions, adminWindow      = 10, 10 * time.Minute
	rootFails, rootWindow          = 5, 15 * time.Minute
	newKeyActions, newKeyWindow    = 30, 30 * time.Minute
	newKeyRows                     = 20000
	loginFails, loginWindow        = 50, 15 * time.Minute
	lockedAfter, lockedEmails      = 10, 5
	invalidKeys                    = 100
	accountChanges, accountsWindow = 20, 60 * time.Minute

	spikeFactor, spikeUSD, hourUSD = 3.0, 2.0, 5.0
	spendDays                      = 14
)

var (
	// what administrators do to accounts and rules
	adminDoes = []string{"user.approve", "user.reject", "user.suspend", "user.unsuspend", "user.promote", "user.demote", "user.reset_password", "user.delete",
		"user.update", "settings.update", "banner.update", "kaisen.uploads_flag", "kaisen.web_search_flag", "project.update", "project.suspend", "project.unsuspend",
		"dbserver.create", "dbserver.update", "db_server.delete", "apikey.admin_revoke"}
	outsiders = []string{"manage-cli", "root-management-key"} // who can act without a web login
)

// Watch checks the rules.
type Watch struct {
	DB     *store.DB
	Config *config.Config
	Limits *resources.Rules
}

type rule struct {
	name string
	find func(*Watch, context.Context, store.Time) ([]store.Alert, error)
}

var rules = []rule{{"admin burst", (*Watch).adminBurst}, {"outside web", (*Watch).outsideWeb}, {"new keys", (*Watch).newKeys}, {"logins", (*Watch).logins},
	{"invalid keys", (*Watch).invalidKeys}, {"Kaisen spending", (*Watch).spending}, {"account changes", (*Watch).accountChanges}, {"images", (*Watch).images},
	{"traffic", (*Watch).traffic}, {"CPU", (*Watch).pinned}}

// Run checks every rule once, and returns how many alerts are new or have something new. One that fails doesn't stop the others.
func (w *Watch) Run(ctx context.Context, now store.Time) (changed int, err error) {
	err = store.ForgetSamples(ctx, w.DB)
	ctx = w.Limits.Settings.Hold(ctx)
	for _, r := range rules {
		found, bad := r.find(w, ctx, now)
		n, worse := w.raise(ctx, found)
		if changed += n; bad != nil || worse != nil {
			err = errors.Join(err, fmt.Errorf("the rule %q: %w", r.name, errors.Join(bad, worse)))
		}
	}
	return changed, errors.Join(err, w.DB.PurgeAlerts(ctx, now.Ago(ackedFor), mostRows))
}

func (w *Watch) raise(ctx context.Context, found []store.Alert) (n int, err error) {
	for _, a := range found {
		raised, bad := w.DB.RaiseAlert(ctx, a)
		if raised {
			n++
			slog.Info("security alert", "key", a.Key)
		}
		err = errors.Join(err, bad)
	}
	return n, err
}

// burst is a time in which something happened often.
type burst struct {
	n           int
	first, last time.Time
}

// newest returns the last window that has at least a number of the times, or nil. times are in order.
func newest(times []time.Time, least int, window time.Duration) (found *burst) {
	from := 0
	for i, t := range times {
		for t.Sub(times[from]) > window {
			from++
		}
		if n := i - from + 1; n >= least {
			found = &burst{n, times[from], t}
		}
	}
	return found
}

func minutes(d time.Duration) int { return int(d / time.Minute) }

func times(entries []*store.Entry) (out []time.Time) {
	for _, e := range entries {
		out = append(out, e.At.Time)
	}
	return out
}

// groups keeps the order in which its keys came.
type groups[K comparable, V any] struct {
	keys []K
	of   map[K][]V
}

func (g *groups[K, V]) add(k K, v V) {
	if g.of == nil {
		g.of = map[K][]V{}
	}
	if _, ok := g.of[k]; !ok {
		g.keys = append(g.keys, k)
	}
	g.of[k] = append(g.of[k], v)
}

func evidence(kv ...any) (o pyjson.Obj) {
	for i := 0; i < len(kv); i += 2 {
		o = append(o, pyjson.KV{K: kv[i].(string), V: kv[i+1]})
	}
	return o
}

func (w *Watch) adminBurst(ctx context.Context, now store.Time) (out []store.Alert, err error) {
	done, err := store.Done(ctx, w.DB, now.Ago(lookback), adminDoes...)
	var by groups[string, time.Time]
	for _, e := range done {
		switch {
		case e.ActorID.Valid:
			by.add(fmt.Sprintf("user:%d", e.ActorID.Int64), e.At.Time)
		case slices.Contains(outsiders, e.Actor.String):
			by.add("actor:"+e.Actor.String, e.At.Time)
		}
	}
	for _, who := range by.keys {
		b := newest(by.of[who], adminActions, adminWindow)
		if b == nil {
			continue
		}
		a := store.Alert{Kind: "admin_burst", Severity: "high", Key: "admin_burst:" + who, First: b.first, Last: b.last,
			Message:  fmt.Sprintf("One admin actor made %d identity or policy changes within %d minutes.", b.n, minutes(adminWindow)),
			Evidence: evidence("actions", b.n, "window_minutes", minutes(adminWindow))}
		if id, ok := strings.CutPrefix(who, "user:"); ok {
			a.SubjectType, a.SubjectID = "user", id
		} else {
			a.Evidence = append(a.Evidence, evidence("actor", strings.TrimPrefix(who, "actor:"))...)
		}
		out = append(out, a)
	}
	return out, err
}

func (w *Watch) outsideWeb(ctx context.Context, now store.Time) (out []store.Alert, err error) {
	done, err := store.Done(ctx, w.DB, now.Ago(lookback), "user.promote", "user.reset_password", "root.auth_failed")
	type what struct {
		action, actor, target string
		on                    bool
	}
	var by groups[what, time.Time]
	var fails []time.Time
	for _, e := range done {
		switch {
		case e.Action == "root.auth_failed":
			fails = append(fails, e.At.Time)
		case !e.ActorID.Valid && slices.Contains(outsiders, e.Actor.String):
			by.add(what{e.Action, e.Actor.String, e.Target.String, e.Target.Valid}, e.At.Time)
		}
	}
	for _, k := range by.keys {
		all, target := by.of[k], k.target
		if !k.on {
			target = "None"
		}
		a := store.Alert{Kind: "privilege_outside_web", Severity: "medium", Key: fmt.Sprintf("privilege_outside_web:%s:%s", k.action, target), First: all[0], Last: all[len(all)-1],
			Message:  fmt.Sprintf("%s was run by %s (outside the web admin flow) on a user.", k.action, k.actor),
			Evidence: evidence("action", k.action, "actor", k.actor, "events", len(all))}
		if k.on {
			a.SubjectType, a.SubjectID = "user", k.target
		}
		out = append(out, a)
	}
	if len(fails) == 0 {
		return out, err
	}
	a := store.Alert{Kind: "root_auth_failed", Severity: "medium", Key: "root_auth_failed", First: fails[0], Last: fails[len(fails)-1]}
	n, during := len(fails), "."
	if b := newest(fails, rootFails, rootWindow); b != nil {
		a.Severity, a.First, n, during = "high", b.first, b.n, fmt.Sprintf(" within %d minutes.", minutes(rootWindow))
	}
	a.Message = fmt.Sprintf("The root management key was rejected %d time(s)", n) + during
	a.Evidence = evidence("failures", n, "window_minutes", minutes(rootWindow))
	return append(out, a), err
}

func (w *Watch) newKeys(ctx context.Context, now store.Time) (out []store.Alert, err error) {
	all, err := store.NewKeyUsers(ctx, w.DB, now.Ago(lookback), newKeyRows)
	acts, limited := map[int64][]*store.Entry{}, map[string][]time.Time{}
	for _, e := range all {
		if e.Action == "api_key.rate_limited" && e.Target.Valid { // the owner of the key
			limited[e.Target.String] = append(limited[e.Target.String], e.At.Time)
		}
		if e.ActorID.Valid {
			acts[e.ActorID.Int64] = append(acts[e.ActorID.Int64], e)
		}
	}
	for _, e := range all {
		if e.Action != "apikey.create" || !e.ActorID.Valid {
			continue
		}
		until, last, n, slowed := e.At.Add(newKeyWindow), e.At.Time, 0, false
		saw := func(t time.Time) {
			if t.After(last) {
				last = t
			}
		}
		mine := acts[e.ActorID.Int64]
		from, _ := slices.BinarySearchFunc(mine, e.At.Time, func(a *store.Entry, t time.Time) int { return a.At.Compare(t) })
		for _, a := range mine[from:] {
			if a.At.After(until) {
				break
			}
			if a.At.After(e.At.Time) {
				n++
				saw(a.At.Time)
			}
		}
		for _, t := range limited[fmt.Sprint(e.ActorID.Int64)] {
			if !t.Before(e.At.Time) && !t.After(until) {
				slowed = true
				saw(t)
			}
		}
		if n < newKeyActions && !slowed {
			continue
		}
		reason, target := fmt.Sprintf("%d audited actions", n), "None"
		if slowed {
			reason = "rate limited"
		}
		if e.Target.Valid {
			target = e.Target.String
		}
		out = append(out, store.Alert{Kind: "new_key_burst", Severity: "medium", Key: "new_key_burst:" + target, First: e.At.Time, Last: last,
			Message:     fmt.Sprintf("A new API key was created and its user then showed machine-speed activity (%s) within %d minutes.", reason, minutes(newKeyWindow)),
			SubjectType: "api_key", SubjectID: target,
			Evidence: evidence("user_id", e.ActorID.Int64, "actions", n, "rate_limited", slowed, "window_minutes", minutes(newKeyWindow))})
	}
	return out, err
}

func (w *Watch) logins(ctx context.Context, now store.Time) (out []store.Alert, err error) {
	failed, err := store.Done(ctx, w.DB, now.Ago(lookback), "login.failed")
	window := minutes(loginWindow)
	if b := newest(times(failed), loginFails, loginWindow); b != nil {
		out = append(out, store.Alert{Kind: "login_pressure", Severity: "medium", Key: "login_pressure", First: b.first, Last: b.last,
			Message:  fmt.Sprintf("%d failed logins across all accounts within %d minutes.", b.n, window),
			Evidence: evidence("failures", b.n, "window_minutes", window)})
	}
	var by groups[string, time.Time]
	for _, e := range failed {
		by.add(strings.ToLower(e.Actor.String), e.At.Time)
	}
	locked, all := 0, burst{}
	for _, who := range by.keys {
		b := newest(by.of[who], lockedAfter, loginWindow)
		if b == nil {
			continue
		}
		if locked++; locked == 1 || b.first.Before(all.first) {
			all.first = b.first
		}
		if b.last.After(all.last) {
			all.last = b.last
		}
	}
	if locked >= lockedEmails {
		out = append(out, store.Alert{Kind: "login_lockouts", Severity: "medium", Key: "login_lockouts", First: all.first, Last: all.last,
			Message:  fmt.Sprintf("%d different accounts hit the failed-login lockout within %d minutes.", locked, window),
			Evidence: evidence("locked_emails", locked, "per_email_fails", lockedAfter, "window_minutes", window)})
	}
	return out, err
}

func (w *Watch) invalidKeys(ctx context.Context, now store.Time) ([]store.Alert, error) {
	over, err := store.Throttles(ctx, w.DB, "invalid-api-key:global:", now.Ago(lookback), invalidKeys)
	if err != nil || len(over) == 0 {
		return nil, err
	}
	first, last, most := over[0].Start, over[0].Start, int64(0)
	for _, t := range over {
		most = max(most, t.Count)
		if t.Start.Before(first.Time) {
			first = t.Start
		}
		if t.Start.After(last.Time) {
			last = t.Start
		}
	}
	return []store.Alert{{Kind: "invalid_api_keys", Severity: "medium", Key: "invalid_api_keys", First: first.Time, Last: last.Time,
		Message:  fmt.Sprintf("%d invalid API keys were presented in one minute.", most),
		Evidence: evidence("invalid_keys", most, "window_minutes", 1, "minutes_over", len(over))}}, nil
}

// sum adds as Python does since 3.12, where a hundred times 0.1 is 10 (Neumaier's method).
func sum(all []*store.Spent) float64 {
	total, lost := 0.0, 0.0
	for _, s := range all {
		t := total + s.USD
		if math.Abs(total) >= math.Abs(s.USD) {
			lost += (total - t) + s.USD
		} else {
			lost += (s.USD - t) + total
		}
		total = t
	}
	return total + lost
}

// cents rounds as Python's round(x, 2) does.
func cents(x float64) float64 {
	v, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', 2, 64), 64)
	return v
}

func plain(x float64) string { return strconv.FormatFloat(x, 'g', 6, 64) }

func (w *Watch) spending(ctx context.Context, now store.Time) (out []store.Alert, err error) {
	today := now.Truncate(24 * time.Hour)
	all, err := store.KaisenSpending(ctx, w.DB, store.At(today.AddDate(0, 0, -spendDays)))
	var projects groups[int64, *store.Spent]
	for _, s := range all {
		projects.add(s.Project, s)
	}
	for _, id := range projects.keys {
		spent := projects.of[id]
		from, _ := slices.BinarySearchFunc(spent, today, func(s *store.Spent, t time.Time) int { return s.At.Compare(t) })
		before, since := spent[:from], spent[from:]
		subject := fmt.Sprint(id)
		usd, daily := sum(since), sum(before)/spendDays
		if len(since) > 0 && usd >= spikeUSD && usd >= spikeFactor*daily {
			out = append(out, store.Alert{Kind: "kaisen_spend_spike", Severity: "medium", Key: "kaisen_spend_spike:" + subject, First: since[0].At.Time, Last: since[len(since)-1].At.Time,
				Message:     fmt.Sprintf("Kaisen spend today is $%.2f, at least %sx the $%.2f daily average of the previous %d days.", usd, plain(spikeFactor), daily, spendDays),
				SubjectType: "project", SubjectID: subject, Evidence: evidence("today_usd", cents(usd), "avg_daily_usd", cents(daily), "baseline_days", spendDays)})
		}
		type hourOf struct {
			hour time.Time
			user int64
		}
		var hours groups[time.Time, *store.Spent]
		var members groups[hourOf, *store.Spent]
		for _, s := range spent {
			if s.At.Before(now.Add(-24 * time.Hour)) {
				continue
			}
			h := s.At.Truncate(time.Hour)
			hours.add(h, s)
			if s.User.Valid && !s.Owner {
				members.add(hourOf{h, s.User.Int64}, s)
			}
		}
		if h, usd, ok := hottest(&hours, func(h time.Time) time.Time { return h }); ok {
			b := hours.of[h]
			out = append(out, store.Alert{Kind: "kaisen_hour_spend", Severity: "medium", Key: "kaisen_hour_spend:" + subject, First: b[0].At.Time, Last: b[len(b)-1].At.Time,
				Message:     fmt.Sprintf("Kaisen spend reached $%.2f in a single hour (threshold $%s).", usd, plain(hourUSD)),
				SubjectType: "project", SubjectID: subject, Evidence: evidence("hour_usd", cents(usd), "threshold_usd", hourUSD)})
		}
		if h, usd, ok := hottest(&members, func(h hourOf) time.Time { return h.hour }); ok {
			b := members.of[h]
			out = append(out, store.Alert{Kind: "kaisen_member_spend", Severity: "medium", Key: fmt.Sprintf("kaisen_member_spend:%s:%d", subject, h.user), First: b[0].At.Time, Last: b[len(b)-1].At.Time,
				Message:     fmt.Sprintf("A project member who is not the owner spent $%.2f on Kaisen in a single hour (threshold $%s).", usd, plain(hourUSD)),
				SubjectType: "project", SubjectID: subject, Evidence: evidence("member_user_id", h.user, "hour_usd", cents(usd), "threshold_usd", hourUSD)})
		}
	}
	return out, err
}

// hottest returns the last hour in which too much was spent.
func hottest[K comparable](g *groups[K, *store.Spent], at func(K) time.Time) (best K, usd float64, ok bool) {
	for _, k := range g.keys {
		if n := sum(g.of[k]); n >= hourUSD && (!ok || at(k).After(at(best))) {
			best, usd, ok = k, n, true
		}
	}
	return best, usd, ok
}

func (w *Watch) accountChanges(ctx context.Context, now store.Time) ([]store.Alert, error) {
	done, err := store.Done(ctx, w.DB, now.Ago(accountsWindow+lookback), "user.approve", "user.delete", "user.reject")
	b := newest(times(done), accountChanges, accountsWindow)
	if b == nil {
		return nil, err
	}
	return []store.Alert{{Kind: "mass_account_changes", Severity: "high", Key: "mass_account_changes", First: b.first, Last: b.last,
		Message:  fmt.Sprintf("%d account approvals, rejections or deletions within %d minutes.", b.n, minutes(accountsWindow)),
		Evidence: evidence("changes", b.n, "window_minutes", minutes(accountsWindow))}}, nil
}
