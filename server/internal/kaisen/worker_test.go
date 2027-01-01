package kaisen

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// What Python's tests, which run against this worker too (parity/pytest.sh), can't reach: time running out, a second worker,
// and shutting down.

type model func(ctx context.Context, t *Talk) (*Reply, error)

func (m model) Ask(ctx context.Context, _ string, t *Talk) (*Reply, error) { return m(ctx, t) }

func (model) CheckKey(context.Context, string, string) error { return nil }

// page is a preview that always answers the same.
type page struct {
	log   string
	calls int
	fetch func(method, address, body string, h http.Header) *Page
}

func (*page) Status(context.Context, int64) (string, string, error) {
	return "running", "b.example.com", nil
}
func (p *page) Logs(context.Context, int64) (string, error) { return p.log, nil }
func (*page) Probe(context.Context, string) (int, string)   { return 200, "" }
func (p *page) Fetch(_ context.Context, method, address string, body []byte, h http.Header, _ int) *Page {
	p.calls++
	if p.fetch != nil {
		return p.fetch(method, address, string(body), h)
	}
	return &Page{200, http.Header{}, []byte("hello")}
}

type bench struct {
	*Worker
	t     *testing.T
	page  *page
	asked int
}

// newBench has build 1 with a queued run, and a model that says what answer returns for its nth call.
func newBench(t *testing.T, answer func(b *bench, n int, talk *Talk) *Reply) *bench {
	t.Helper()
	db := newBuilds(t, 1)
	cfg := devConfig(t, "0")
	box, err := fernet.New(cfg.FernetKey)
	if err != nil {
		t.Fatal(err)
	}
	key, err := box.Encrypt("not-a-key")
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{t: t, page: &page{}}
	b.Worker = &Worker{Config: cfg, Settings: settings.New(db, cfg), DB: db, Box: box, Previews: b.page, Registry: func() Registry { return &PublicRegistries{NPM: "http://127.0.0.1:1/", PyPI: "http://127.0.0.1:1/"} },
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }, Heartbeat: filepath.Join(t.TempDir(), "alive"), Watch: 10 * time.Millisecond,
		Deploy: func(context.Context, *Build) (int64, bool, error) {
			return 0, false, &DeployError{Text: "no previews here"}
		}}
	b.Model = model(func(_ context.Context, talk *Talk) (*Reply, error) { b.asked++; return answer(b, b.asked, talk), nil })
	b.exec("INSERT INTO kaisen_settings (project_id, anthropic_key_enc, model, effort, cap_run, cap_day, cap_build, package_steward, updated_at) VALUES (1, ?, ?, 'low', 2, 8, 30, 'off', ?)", key, DefaultModel, store.Now())
	b.exec("UPDATE users SET status = 'active'")
	b.exec("UPDATE kaisen_builds SET status = 'queued'")
	b.exec("INSERT INTO kaisen_runs (id, build_id, status, kind, messages, cost_usd, started_by, created_at) VALUES (1, 1, 'queued', 'build', ?, 0, 1, ?)", `[{"role": "user", "content": "Make it."}]`, store.Now())
	for i := 0; b.lock == nil && i < 100; i++ { // on MySQL the lock is the whole server's, and the last test may still have it
		if b.lock, err = db.TryLock(t.Context(), workerLock); err != nil {
			t.Fatal(err)
		} else if b.lock == nil {
			time.Sleep(50 * time.Millisecond)
		}
	}
	t.Cleanup(func() {
		if b.lock != nil {
			b.lock.Release()
		}
	})
	return b
}

func (b *bench) exec(q string, args ...any) {
	b.t.Helper()
	exec(b.t, b.DB, q, args...)
}

func (b *bench) step() {
	b.t.Helper()
	if busy, err := b.Step(b.t.Context()); err != nil || !busy {
		b.t.Fatal(busy, err)
	}
}

func (b *bench) run() *Run {
	b.t.Helper()
	r, err := RunByID(b.t.Context(), b.DB, 1)
	if err != nil {
		b.t.Fatal(err)
	}
	return r
}

// ended checks how the run stands. what is a part of its error.
func (b *bench) ended(status, what string) *Run {
	b.t.Helper()
	r := b.run()
	if r.Status != status || !strings.Contains(r.Error.String, what) || (what == "") != (r.Error.String == "") {
		b.t.Errorf("the run is %s: %q, want %s: %q", r.Status, r.Error.String, status, what)
	}
	if o, err := BuildByID(b.t.Context(), b.DB, 1); err != nil || o.Status != status {
		b.t.Errorf("its build is %s (%v), want %s", o.Status, err, status)
	}
	return r
}

func (b *bench) count(q string) (n int) {
	b.t.Helper()
	if err := b.DB.RawForTests().QueryRow(q).Scan(&n); err != nil {
		b.t.Fatal(q, err)
	}
	return n
}

// told is the text of the events of a kind.
func (b *bench) told(kind string) string {
	b.t.Helper()
	rows, err := b.DB.RawForTests().Query("SELECT text FROM kaisen_inbox WHERE kind = '" + kind + "' ORDER BY id")
	if err != nil {
		b.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			b.t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

var used = Usage{In: 1000, Out: 100}

func say(text string) *Reply {
	return &Reply{Content: []any{pyjson.Obj{{K: "type", V: "text"}, {K: "text", V: text}}}, Stop: "end_turn", Usage: used}
}

// calls is an answer with calls of tools: a name and an input, and so on.
func calls(all ...any) *Reply {
	r := &Reply{Stop: "tool_use", Usage: used}
	for i := 0; i < len(all); i += 2 {
		r.Content = append(r.Content, pyjson.Obj{{K: "type", V: "tool_use"}, {K: "id", V: fmt.Sprintf("t%d", i)}, {K: "name", V: all[i]}, {K: "input", V: all[i+1]}})
	}
	return r
}

func in(all ...any) (o pyjson.Obj) {
	for i := 0; i < len(all); i += 2 {
		o = append(o, pyjson.KV{K: all[i].(string), V: all[i+1]})
	}
	return o
}

func write(n int) *Reply {
	return calls("write_file", in("path", fmt.Sprintf("f%d.txt", n), "content", "x"))
}

func TestWorker(t *testing.T) {
	b := newBench(t, func(b *bench, n int, _ *Talk) *Reply {
		if n == 1 {
			return write(1)
		}
		return calls("finish", in("summary", "Done."))
	})
	b.step()
	if r := b.ended("done", ""); r.Summary.String != "Done." || !r.FinishedAt.Valid || r.Cost <= 0 {
		t.Errorf("%+v", r)
	}
	if n := b.count("SELECT COUNT(*) FROM kaisen_events"); n != 2 {
		t.Error("recorded", n, "calls of the model")
	}
	if s := b.told("deploy"); !strings.Contains(s, "no previews here") {
		t.Error("after the run:", s)
	}
	if busy, err := b.Step(t.Context()); busy || err != nil {
		t.Error("nothing is queued, but", busy, err)
	}
}

// A model or a tool that is late costs an attempt. The third time ends the run, and it says so.
func TestWorkerHangs(t *testing.T) {
	t.Run("model", func(t *testing.T) {
		b := newBench(t, nil)
		b.Model = model(func(context.Context, *Talk) (*Reply, error) { return nil, ErrSilent })
		for i := 1; i <= b.Config.Patience.Retries; i++ {
			b.step()
			if r := b.ended("queued", ""); r.Attempt != i || r.HangRetries != i {
				t.Errorf("attempt %d, retries %d", r.Attempt, r.HangRetries)
			}
		}
		b.step()
		if r := b.ended("error", "Hung 3 times; Resume to retry."); r.Reason.String != "hung" {
			t.Error("the reason is", r.Reason.String)
		}
		if s := b.told("hang"); strings.Count(s, "Model call timed out; interrupted, retrying") != b.Config.Patience.Retries {
			t.Error(s)
		}
	})
	t.Run("reviewer", func(t *testing.T) {
		b := newBench(t, nil)
		b.exec("UPDATE kaisen_settings SET reviewer = 'on'")
		b.Model = model(func(_ context.Context, talk *Talk) (*Reply, error) {
			if talk.Role == Reviewer {
				return nil, ErrSilent
			}
			return calls("finish", in("summary", "Done.")), nil
		})
		b.step()
		b.ended("queued", "")
		if s := b.told("hang"); !strings.Contains(s, "Review model call timed out") {
			t.Error(s)
		}
	})
}

// What comes too late, because somebody else has the run by then, changes nothing.
func TestWorkerTooLate(t *testing.T) {
	takeover := "UPDATE kaisen_runs SET attempt = attempt + 1"
	for name, during := range map[string]func(b *bench){
		"another attempt": func(b *bench) { b.exec(takeover) },
		"stopped":         func(b *bench) { b.exec("UPDATE kaisen_runs SET status = 'stopped'") },
		"build deleted":   func(b *bench) { b.exec("UPDATE kaisen_builds SET deleted_at = ?", store.Now()) },
		"another leader":  func(b *bench) { b.lock.Release(); b.lock = nil },
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, func(b *bench, _ int, _ *Talk) *Reply { during(b); return write(1) })
			before := b.run().Messages
			b.step()
			if n := b.count("SELECT COUNT(*) FROM kaisen_files"); n != 0 {
				t.Error("a late answer wrote a file")
			}
			if r := b.run(); len(r.Messages) != len(before) || r.Cost != 0 {
				t.Errorf("a late answer was stored: %d messages, $%f", len(r.Messages), r.Cost)
			}
		})
	}
	t.Run("in a deployment", func(t *testing.T) {
		b := newBench(t, func(*bench, int, *Talk) *Reply {
			return calls("deploy_preview", in(), "write_file", in("path", "a.txt", "content", "x"))
		})
		b.Deploy = func(context.Context, *Build) (int64, bool, error) { b.exec(takeover); return 7, true, nil }
		b.step()
		if r := b.run(); len(r.Messages) != 1 || b.count("SELECT COUNT(*) FROM kaisen_files") != 0 {
			t.Errorf("%d messages", len(r.Messages))
		}
	})
	t.Run("while the model writes", func(t *testing.T) { // the watcher ends the call; nobody has to wait for the model
		b := newBench(t, nil)
		b.Model = model(func(ctx context.Context, _ *Talk) (*Reply, error) {
			b.exec(takeover)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(20 * time.Second):
				return nil, errors.New("nobody ended this")
			}
		})
		b.step()
		if r := b.run(); r.Status != "running" || r.Error.Valid {
			t.Errorf("%s: %s", r.Status, r.Error.String)
		}
	})
}

func TestWorkerLimits(t *testing.T) {
	t.Run("turns", func(t *testing.T) {
		b := newBench(t, func(_ *bench, n int, _ *Talk) *Reply { return write(n) })
		b.step()
		if b.asked != stepTurns {
			t.Error("asked", b.asked, "times")
		}
		b.ended("running", "") // and the next step goes on from a summary
		b.step()
		b.step()
		b.step()
		b.ended("stopped", "Step turn limit (40) reached.")
	})
	t.Run("answers", func(t *testing.T) {
		b := newBench(t, func(_ *bench, n int, _ *Talk) *Reply { return calls("read_file", in("path", fmt.Sprint(n))) })
		b.exec("UPDATE kaisen_runs SET `mode` = 'discuss'")
		b.step()
		if b.asked != discussTurns {
			t.Error("asked", b.asked, "times")
		}
		b.ended("stopped", "Discuss turn limit (6) reached.")
	})
	t.Run("requests", func(t *testing.T) {
		b := newBench(t, func(_ *bench, n int, _ *Talk) *Reply {
			if n > 1 {
				return calls("finish", in("summary", "Done."))
			}
			var all []any
			for i := range maxRequests + 1 {
				all = append(all, "http_request", in("method", "GET", "path", fmt.Sprintf("/%d", i)))
			}
			return calls(all...)
		})
		b.exec("INSERT INTO apps (id, owner_id, project_id, kaisen_build_id, name, hostname, image, port, want_db, want_storage, status, created_at) VALUES (7, 1, 1, 1, 'a', 'b', 'i', 80, FALSE, FALSE, 'running', ?)", store.Now())
		b.exec("UPDATE kaisen_builds SET app_id = 7")
		b.step()
		if b.page.calls != maxRequests {
			t.Error("sent", b.page.calls, "requests")
		}
		b.ended("done", "")
	})
	t.Run("time", func(t *testing.T) {
		start, late := time.Now(), time.Duration(0)
		b := newBench(t, func(_ *bench, n int, _ *Talk) *Reply { late = stepTime + time.Second; return write(n) })
		b.Now = func() time.Time { return start.Add(late) }
		b.step()
		b.ended("stopped", "Step wall-clock limit (15 min) reached.")
	})
	t.Run("the same call", func(t *testing.T) {
		b := newBench(t, func(*bench, int, *Talk) *Reply { return calls("list_files", in()) })
		b.step()
		b.ended("stopped", "Repeat detector: the same call was made 3 times in a row.")
	})
	t.Run("money", func(t *testing.T) {
		b := newBench(t, func(_ *bench, n int, _ *Talk) *Reply { r := write(n); r.Usage.Out = 5_000_000; return r })
		b.step()
		b.ended("stopped", "Run cap $2.00 reached.")
		if b.asked != 1 {
			t.Error("asked", b.asked, "times")
		}
	})
}

func TestWorkerAnswers(t *testing.T) {
	for _, c := range []struct {
		name, status, what string
		reply              func(n int) *Reply
		asked              int
	}{
		{"cut off twice", "error", "Model hit max_tokens twice", func(int) *Reply { return &Reply{Stop: "max_tokens", Usage: used} }, 2},
		{"refused", "stopped", "refused this request", func(int) *Reply { return &Reply{Stop: "refusal", Usage: used} }, 1},
		{"no valid call", "error", "schema enforcement failed", func(int) *Reply { return &Reply{Stop: "schema_enforcement_failed", Usage: used} }, 1},
		{"a search goes on", "done", "", func(n int) *Reply {
			if n == 1 {
				r := say("Searching.")
				r.Stop = "pause_turn"
				return r
			}
			return calls("finish", in("summary", "Done."))
		}, 2},
		{"only talk", "done", "", func(n int) *Reply {
			if n == 1 {
				return say("I'm done, I think.")
			}
			return calls("finish", in("summary", "Done."))
		}, 2},
		{"a question", "waiting", "", func(int) *Reply {
			return calls("write_file", in("path", "a.txt", "content", "x"), "ask_human", in("question", "Blue?"), "ask_human", in("question", "Or red?"))
		}, 1},
		{"a question and the end", "done", "", func(int) *Reply {
			return calls("ask_human", in("question", "Blue?"), "finish", in("summary", "Done."))
		}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBench(t, func(_ *bench, n int, _ *Talk) *Reply { return c.reply(n) })
			b.step()
			r := b.ended(c.status, c.what)
			if b.asked != c.asked {
				t.Error("asked", b.asked, "times")
			}
			if c.status == "waiting" {
				if !strings.Contains(dumps(r.Pending.V), "Only one question at a time.") || b.told("question") != "Blue?" {
					t.Error(dumps(r.Pending.V), b.told("question"))
				}
				return
			}
			if s := unanswered(r.Messages); s != "" {
				t.Error("a call without a result:", s)
			}
		})
	}
	for want, err := range map[string]error{"Overloaded": ModelError("Overloaded"), "Unexpected model client failure": errors.New("private detail")} {
		t.Run(want, func(t *testing.T) {
			b := newBench(t, nil)
			b.Model = model(func(context.Context, *Talk) (*Reply, error) { return nil, err })
			b.step()
			b.ended("error", want)
		})
	}
	t.Run("no record", func(t *testing.T) { // what isn't recorded isn't counted against the limits either
		b := newBench(t, func(b *bench, n int, _ *Talk) *Reply {
			b.exec("ALTER TABLE kaisen_events RENAME TO gone")
			return write(n)
		})
		b.step()
		b.ended("error", "Metering failed; run stopped.")
	})
}

// A run whose people are gone ends, also when that happens while the model writes.
func TestWorkerGone(t *testing.T) {
	for query, want := range map[string]string{
		"UPDATE projects SET status = 'suspended'": "suspended by an administrator",
		"UPDATE users SET status = 'rejected'":     "was rejected",
		"UPDATE users SET status = 'pending'":      "is not approved yet",
		"UPDATE users SET status = 'suspended'":    "was suspended",
		"UPDATE users SET status = 'deleted'":      "no longer has an account",
		"DELETE FROM project_members":              "no longer a member",
	} {
		t.Run(want, func(t *testing.T) {
			b := newBench(t, func(b *bench, n int, _ *Talk) *Reply { b.exec(query); return write(n) })
			b.step()
			b.ended("stopped", want)
			if b.count("SELECT COUNT(*) FROM kaisen_files") != 0 {
				t.Error("a file was written after", query)
			}
		})
	}
}

func TestWorkerWeb(t *testing.T) {
	for _, c := range []struct {
		change string
		want   bool
	}{
		{"UPDATE kaisen_settings SET web_access = TRUE", true},
		{"UPDATE kaisen_settings SET web_access = FALSE", false},
		{"UPDATE projects SET kaisen_web_search_enabled = FALSE", false},
		{"INSERT INTO kaisen_secrets (build_id, name, value_enc, updated_at) VALUES (1, 'A', 'x', '2026-01-01')", false},
		{"INSERT INTO kaisen_files (build_id, path, content, size) VALUES (1, 'kaisen.json', '{\"database\": \"mysql\"}', 21)", false},
		{"UPDATE kaisen_builds SET app_id = 7", false},
	} {
		t.Run(c.change, func(t *testing.T) {
			var web bool
			b := newBench(t, func(_ *bench, _ int, talk *Talk) *Reply {
				web = talk.Web
				return calls("finish", in("summary", "Done."))
			})
			b.exec("UPDATE kaisen_settings SET web_access = TRUE, model = ?", webModels[0])
			b.exec("INSERT INTO apps (id, owner_id, project_id, kaisen_build_id, name, hostname, image, port, want_db, want_storage, status, created_at) VALUES (7, 1, 1, 1, 'a', 'b', 'i', 80, TRUE, FALSE, 'running', ?)", store.Now())
			b.exec("UPDATE apps SET kaisen_build_id = NULL")
			if strings.Contains(c.change, "app_id") {
				b.exec("UPDATE apps SET kaisen_build_id = 1")
			}
			b.exec(c.change)
			b.step()
			if web != c.want {
				t.Errorf("web access is %v after %s", web, c.change)
			}
		})
	}
	// Once the model has read a page, the build has no password that the page could ask for.
	b := newBench(t, func(_ *bench, _ int, _ *Talk) *Reply {
		r := calls("finish", in("summary", "Done."))
		r.Content = append([]any{in("type", "server_tool_use", "id", "s", "name", "web_search", "input", in())}, r.Content...)
		return r
	})
	b.exec("INSERT INTO kaisen_secrets (build_id, name, value_enc, updated_at) VALUES (1, ?, 'x', ?)", TestSecret, store.Now())
	b.step()
	if b.count("SELECT COUNT(*) FROM kaisen_secrets") != 0 || b.count("SELECT COUNT(*) FROM kaisen_builds WHERE used_web") != 1 {
		t.Error("the test account's password is still there")
	}
}

func TestSweepAndTrim(t *testing.T) {
	b := newBench(t, nil)
	now := time.Now()
	b.exec("UPDATE kaisen_runs SET status = 'running', last_progress_at = ?", store.At(now.Add(-b.Config.Patience.Hang+time.Minute)))
	if err := Sweep(t.Context(), b.DB, b.Config.Patience, now); err != nil || b.run().Attempt != 0 {
		t.Error("a run that works was interrupted", err)
	}
	b.exec("UPDATE kaisen_runs SET last_progress_at = ?", store.At(now.Add(-b.Config.Patience.Hang-time.Minute)))
	if err := Sweep(t.Context(), b.DB, b.Config.Patience, now); err != nil {
		t.Fatal(err)
	}
	b.ended("queued", "")
	if s := b.told("hang"); !strings.Contains(s, "No progress for 11 min; interrupted, retrying (1/2).") {
		t.Error(s)
	}
	if err := Sweep(t.Context(), b.DB, b.Config.Patience, now); err != nil || b.run().Attempt != 1 { // it's queued now
		t.Error("swept twice", err)
	}

	long := now.AddDate(0, 0, -max(transcriptDays, eventDays)-1)
	b.exec("UPDATE kaisen_runs SET status = 'done', finished_at = ?", store.At(long))
	for _, at := range []time.Time{long, now} {
		b.exec("INSERT INTO kaisen_events (project_id, model, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, web_searches, usd, `at`) VALUES (1, 'm', 0, 0, 0, 0, 0, 0, ?)", store.At(at))
	}
	if err := Trim(t.Context(), b.DB, now); err != nil {
		t.Fatal(err)
	}
	if n := b.count("SELECT COUNT(*) FROM kaisen_events"); n != 1 || len(b.run().Messages) != 0 {
		t.Errorf("%d events and %d messages are left", n, len(b.run().Messages))
	}
}

// Told to stop, the worker lets the model finish its answer, stores it, and leaves the rest to the next worker.
func TestWorkerStops(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	b := newBench(t, func(_ *bench, n int, _ *Talk) *Reply { stop(); time.Sleep(20 * time.Millisecond); return write(n) })
	over := make(chan struct{})
	go func() { b.Run(ctx, time.Minute); close(over) }()
	select {
	case <-over:
	case <-time.After(30 * time.Second):
		t.Fatal("the worker doesn't stop")
	}
	b.lock = nil // it has let go of it
	if n := b.count("SELECT COUNT(*) FROM kaisen_files"); b.asked != 1 || n != 1 {
		t.Errorf("asked %d times, wrote %d files", b.asked, n)
	}
	b.ended("running", "")
	if at, err := LastBeat(b.Heartbeat); err != nil || time.Since(at) > time.Minute {
		t.Error("the last sign of life was at", at, err)
	}

	// Without any patience left, the call itself ends, and nothing of it is stored.
	ctx, stop = context.WithCancel(t.Context())
	b = newBench(t, nil)
	b.Model = model(func(ctx context.Context, _ *Talk) (*Reply, error) { stop(); <-ctx.Done(); return nil, ctx.Err() })
	b.Run(ctx, time.Millisecond)
	b.lock = nil
	if r := b.ended("running", ""); len(r.Messages) != 1 {
		t.Error(len(r.Messages), "messages")
	}
}

func TestHeartbeat(t *testing.T) {
	w := &Worker{Config: devConfig(t, "0"), Heartbeat: filepath.Join(t.TempDir(), "alive")}
	w.seen.Store(time.Now().Add(-w.Config.Patience.Hang - hangMargin - time.Minute).UnixNano())
	w.beat()
	if _, err := LastBeat(w.Heartbeat); !errors.Is(err, os.ErrNotExist) {
		t.Error("a loop that is stuck says that it's alive:", err)
	}
	w.bump()
	w.beat()
	if _, err := LastBeat(w.Heartbeat); err != nil {
		t.Error(err)
	}
	w.Heartbeat = t.TempDir() // a folder can't be written; that isn't a reason to stop
	w.beat()
}

// A pass keeps going whatever fails.
// A bug that a run brings to light ends that run. The worker, which would only take it up again, goes on.
func TestWorkerSurvives(t *testing.T) {
	b := newBench(t, func(*bench, int, *Talk) *Reply { panic("a bug") })
	b.Pass(t.Context())
	b.ended("error", "Kaisen ran into a bug of its own. Resume to retry.")
	if b.Pass(t.Context()) {
		t.Error("it's tried again")
	}
}

func TestPass(t *testing.T) {
	b := newBench(t, func(*bench, int, *Talk) *Reply { return calls("finish", in("summary", "Done.")) })
	if !b.Pass(t.Context()) || b.Pass(t.Context()) {
		t.Error("the first pass has a run, the second hasn't")
	}
	b.lookAt, b.trimAt = time.Time{}, time.Time{}
	b.exec("ALTER TABLE kaisen_runs RENAME TO gone")
	if b.Pass(t.Context()) {
		t.Error("a pass without a table was busy")
	}
}

// A build that was deleted while its run waited ends the run, without a call of the model.
func TestDeletedBuild(t *testing.T) {
	b := newBench(t, nil)
	b.exec("UPDATE kaisen_builds SET deleted_at = ?", store.Now())
	b.step()
	if r := b.run(); r.Status != "stopped" || !r.FinishedAt.Valid {
		t.Error(r.Status)
	}
}

// Without one of the tables a step reports the trouble or ends the run. It never takes anything for done.
func TestWorkerTroubles(t *testing.T) {
	for _, table := range []string{"kaisen_builds", "kaisen_files", "kaisen_settings", "kaisen_secrets", "kaisen_events", "kaisen_inbox", "kaisen_bundles", "projects", "users", "project_members", "apps", "platform_settings"} {
		t.Run(table, func(t *testing.T) {
			b := newBench(t, func(_ *bench, n int, _ *Talk) *Reply {
				switch n {
				case 1:
					return calls("write_file", in("path", "kaisen.json", "content", "{}"), "http_request", in("method", "GET", "path", "/"), "deploy_preview", in())
				case 2:
					return calls("read_reference", in("name", "a.txt"), "list_files", in())
				}
				return calls("finish", in("summary", "Done."))
			})
			b.exec("UPDATE kaisen_settings SET web_access = TRUE, reviewer = 'on', package_steward = 'on', model = ?", webModels[0])
			b.exec("ALTER TABLE " + table + " RENAME TO gone")
			_, err := b.Step(t.Context())
			if r := b.run(); err == nil && r.Status != "error" && r.Status != "stopped" && table != "platform_settings" && table != "kaisen_bundles" && table != "kaisen_inbox" {
				t.Errorf("without %s the run is %s, and nobody heard of it", table, r.Status)
			}
		})
	}
}

type podLogs func(ns string) (*kube.Logs, error)

func (f podLogs) PodLogs(_ context.Context, ns string, _ int, _ string) (*kube.Logs, error) {
	return f(ns)
}

func TestKeepLogs(t *testing.T) {
	b := newBench(t, nil)
	now := time.Now()
	secret, err := b.Box.Encrypt("not/the/password")
	if err != nil {
		t.Fatal(err)
	}
	for i, status := range []string{"running", "suspended"} {
		b.exec("INSERT INTO apps (id, owner_id, project_id, kaisen_build_id, name, hostname, image, port, want_db, want_storage, status, created_at) VALUES (?, 1, 1, 1, 'a', ?, 'i', 80, FALSE, FALSE, ?, ?)", 7+i, fmt.Sprint("h", i), status, store.At(now))
	}
	b.exec("INSERT INTO app_env_vars (app_id, `key`, value_encrypted, is_secret) VALUES (7, 'A', ?, TRUE)", secret)
	b.exec("INSERT INTO kaisen_preview_logs (app_id, text, captured_at) VALUES (8, 'old', ?)", store.At(now))
	log, no := &kube.Logs{Lines: []string{"key not/the/password\x1b[0m", "url not%2Fthe%2Fpassword", strings.Repeat("x", 390) + "not/the/password", testsBegin, "ok", "KAISEN_TESTS_RESULT pass exit=0"}}, error(nil)
	keep := func() string {
		t.Helper()
		if err := KeepLogs(t.Context(), b.DB, b.Box, podLogs(func(ns string) (*kube.Logs, error) {
			if ns != "app-7" {
				t.Error("asked for", ns)
			}
			return log, no
		}), []string{"platform-key"}, now); err != nil {
			t.Fatal(err)
		}
		s, err := logTail(t.Context(), b.DB, 7)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := keep()
	if strings.Contains(s, "not") || strings.Contains(s, "\x1b") || !strings.Contains(s, "key [REDACTED]") {
		t.Error(s)
	}
	if b.count("SELECT COUNT(*) FROM kaisen_preview_logs") != 1 {
		t.Error("the log of an app that is off is still there")
	}
	log = &kube.Logs{Note: "No pod yet."}
	if s := keep(); !strings.HasSuffix(s, "\nNo pod yet.") {
		t.Error(s)
	}
	log = &kube.Logs{}
	if s := keep(); !strings.Contains(s, "printed nothing") {
		t.Error(s)
	}
	b.exec("UPDATE kaisen_preview_logs SET text = 'before'")
	no = errors.New("busy")
	if s := keep(); !strings.HasSuffix(s, "before") {
		t.Error("the log is lost:", s)
	}

	// The run is over, but its tests aren't: they are watched for a while.
	no, log = nil, &kube.Logs{Lines: []string{testsBegin, "ok", "KAISEN_TESTS_RESULT pass exit=0"}}
	b.exec("UPDATE kaisen_builds SET status = 'done', test_status = 'pending', test_ran_at = ?", store.At(now.Add(-time.Minute)))
	keep()
	if o, err := BuildByID(t.Context(), b.DB, 1); err != nil || o.TestStatus.String != "pass" || o.TestTail.String != "ok" {
		t.Errorf("%+v %v", o.TestStatus, err)
	}
	if s := keep(); s != "" { // now nobody waits for anything
		t.Error("still kept:", s)
	}
}

func TestLivePreviews(t *testing.T) {
	db := newBuilds(t, 1)
	live, ctx := LivePreviews{DB: db, Domain: "example.com"}, t.Context()
	exec(t, db, "INSERT INTO apps (id, owner_id, project_id, name, hostname, image, port, want_db, want_storage, status, created_at) VALUES (7, 1, 1, 'a', 'h', 'i', 80, FALSE, FALSE, 'running', ?)", store.Now())
	if status, host, err := live.Status(ctx, 7); status != "running" || host != "h.example.com" || err != nil {
		t.Error(status, host, err)
	}
	if status, _, err := live.Status(ctx, 8); status != "deleted" || err != nil {
		t.Error(status, err)
	}
	if s, err := live.Logs(ctx, 7); s != "" || err != nil {
		t.Error(s, err)
	}
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.RequestURI+" "+r.Header.Get("Cookie")+" "+r.Header.Get("Accept-Encoding"))
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer server.Close()
	if n, to := live.Probe(ctx, server.URL+"/a%2Fb/../c?x=1#y"); n != 302 || to != "/elsewhere" {
		t.Error(n, to)
	}
	p := live.Fetch(ctx, "POST", server.URL+"/\u00e9 \"", []byte("x"), http.Header{"Cookie": {"a=1"}}, 4)
	if p == nil || p.Status != 302 || string(p.Body) != "01234" { // one more, so that the reader sees that there is more
		t.Errorf("%+v", p)
	}
	if want := []string{"GET /a%2Fb/../c?x=1  identity", "POST /%C3%A9%20%22 a=1 identity"}; !slices.Equal(got, want) {
		t.Errorf("the server saw %q", got)
	}
	if n, _ := live.Probe(ctx, "http://127.0.0.1:1/"); n != 0 {
		t.Error("an answer from nobody:", n)
	}
	if p := live.Fetch(ctx, "GET", "http://[::1/", nil, nil, 1); p != nil {
		t.Error("an answer from nowhere")
	}
}

func TestPublicRegistries(t *testing.T) {
	asked := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		switch r.RequestURI {
		case "/n/@vue%2Fcore":
			_, _ = w.Write([]byte(`{"versions": {"3.5.0": {"engines": {"node": ">=18"}}}}`))
		case "/p/flask/json":
			_, _ = w.Write([]byte(`{"releases": {"3.1": [{"requires_python": ">=3.9", "upload_time_iso_8601": "2026-01-02T00:00:00Z"}]}}`))
		case "/p/moved/json":
			http.Redirect(w, r, "/p/flask/json", http.StatusFound)
		case "/p/broken/json":
			_, _ = w.Write([]byte("{"))
		case "/p/large/json":
			_, _ = w.Write(make([]byte, maxAnswerSize+1))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	r := &PublicRegistries{NPM: server.URL + "/n/", PyPI: server.URL + "/p/"}
	for _, want := range []Package{
		{Ecosystem: "npm", Name: "@vue/core", Status: "ok", Latest: "3.5.0", Newest: "3.5.0", Fits: true},
		{Ecosystem: "pypi", Name: "flask", Status: "ok", Latest: "3.1", Newest: "3.1", Published: "2026-01-02", Fits: true},
		{Ecosystem: "pypi", Name: "typo", Status: "unknown"},
		{Ecosystem: "pypi", Name: "moved", Status: "unavailable"},
		{Ecosystem: "pypi", Name: "broken", Status: "unavailable"},
		{Ecosystem: "pypi", Name: "large", Status: "unavailable"},
	} {
		for range 2 {
			if got := r.Look(t.Context(), want.Ecosystem, want.Name); got != want {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
		}
	}
	if asked != 9 { // the first three are remembered
		t.Error("asked", asked, "times")
	}
	server.Close()
	if p := r.Look(t.Context(), "npm", "x"); p.Status != "unavailable" {
		t.Error(p)
	}
}

type hub struct {
	pushed  []Commit
	err     error
	outside error
}

func (h *hub) CheckOutside(context.Context, string, Commit) error { return h.outside }

func (h *hub) FreeBranch(_ context.Context, _ string, c Commit) (string, error) {
	return c.target() + "-2", nil
}

func (*hub) CheckRepo(context.Context, string, string) (string, error) { return "", nil }
func (h *hub) Push(_ context.Context, token string, c Commit) (*Pushed, error) {
	h.pushed = append(h.pushed, c)
	return &Pushed{URL: "https://github.com/a/b with " + token}, h.err
}

const (
	session, password = "session-of-the-admin", "not-the-password"
	staticSite        = `{"runtime": "static", "test": "node --test"}` // browser errors are for these, and sign-ins for the other kind
	pythonApp         = `{"runtime": "python", "database": "mysql", "foundation": {}, "test": "python -m unittest"}`
)

// oldVue is a registry whose newest vue is 3.5.0.
type oldVue struct{}

func (oldVue) Look(_ context.Context, ecosystem, name string) Package {
	return Package{Ecosystem: ecosystem, Name: name, Status: "ok", Latest: "3.5.0", Newest: "3.5.0", Fits: true}
}

// builds is a model that knows from the conversation alone what comes next, as the real one does. So it can be asked twice.
func builds(talk *Talk) *Reply {
	turn := 0
	for _, m := range talk.Messages {
		if get(m.(pyjson.Obj), "role") == "assistant" {
			turn++
		}
	}
	switch talk.Role {
	case Steward:
		return []*Reply{
			calls("read_file", in("path", "package.json"), "latest_versions", in("packages", []any{in("ecosystem", "npm", "name", "vue"), in("ecosystem", "npm", "name", "left-pad")}), "deploy_preview", in()),
			calls("submit_package_report", in("verdict", "outdated", "findings", []any{in("kind", "outdated", "ecosystem", "npm", "name", "vue", "current", "2.0.0")})),
		}[min(turn, 1)]
	case Reviewer:
		return []*Reply{
			calls("http_get", in("path", "/me"), "preview_status", in(), "read_file", in("path", "index.html"), "write_file", in("path", "x", "content", "x")),
			say("Looks good."),
			calls("submit_review", in("verdict", "approve", "findings", []any{})),
		}[min(turn, 2)]
	}
	finish := calls("finish", in("summary", "Done."))
	return []*Reply{
		calls("write_file", in("path", "index.html", "content", "hello there"), "write_file", in("path", "kaisen.json", "content", staticSite), "write_file", in("path", "package.json", "content", `{"dependencies": {"vue": "2.0.0"}}`)),
		calls("deploy_preview", in()),
		calls("write_file", in("path", "kaisen.json", "content", pythonApp), "http_request", in("method", "GET", "path", "/me", "as_admin", true), "http_request", in("method", "POST", "path", "/me", "body", "x"),
			"http_request", in("method", "GET", "path", "/away", "as_admin", true, "reset_cookies", true)),
		calls("write_file", in("path", "index.html", "content", "hello there!"), "http_request", in("method", "GET", "path", "/"), "http_request", in("method", "GET", "path", "/", "reset_cookies", true),
			"http_request", in("method", "GET", "path", "/", "as_admin", true)),
		finish,
		calls("edit_file", in("path", "package.json", "old_str", "2.0.0", "new_str", "3.5.0"), "read_reference", in("name", "none"), "delete_file", in("path", "none")),
		finish, // refused: it doesn't answer the findings
		calls("finish", in("summary", "Done.", "package_response", []any{"upgraded: vue"})),
	}[min(turn, 7)]
}

// furnish gives a bench everything that a long run uses, and returns the number of sign-ins so far.
func (b *bench) furnish() (h *hub, signIns *int) {
	t := b.t
	seal := func(s string) string {
		t.Helper()
		s, err := b.Box.Encrypt(s)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	h, signIns = &hub{}, new(int)
	b.GitHub, b.Registry = h, func() Registry { return oldVue{} }
	b.exec("UPDATE kaisen_settings SET reviewer = 'on', package_steward = 'on', web_access = TRUE, github_token_enc = ?, cap_run = 90, cap_day = 90, cap_build = 90", seal("not-a-github-token"))
	b.exec("UPDATE projects SET kaisen_browser_errors_enabled = TRUE")
	b.exec("UPDATE kaisen_builds SET browser_errors = TRUE, output_mode = 'github', github_repo = 'a/b'")
	b.exec("INSERT INTO kaisen_secrets (build_id, name, value_enc, updated_at) VALUES (1, ?, ?, ?)", TestSecret, seal(password), store.Now())
	b.exec("INSERT INTO apps (id, owner_id, project_id, name, hostname, image, port, want_db, want_storage, status, created_at) VALUES (7, 1, 1, 'a', 'b', 'i', 80, FALSE, FALSE, 'running', ?)", store.Now())
	b.exec("INSERT INTO app_env_vars (app_id, `key`, value_encrypted, is_secret) VALUES (7, ?, ?, TRUE)", browserVar, seal("errors-token"))
	b.page.log = "starting\n" + testsBegin + "\nok\nKAISEN_TESTS_RESULT pass exit=0\n"
	b.Deploy = func(ctx context.Context, o *Build) (int64, bool, error) {
		return 7, true, b.DB.LockProjects(ctx, []int64{1}, func(tx *store.Tx) error {
			files, err := Files(ctx, tx, 1)
			if err != nil {
				return err
			}
			if _, _, err = MakeBundle(ctx, b.DB, tx, o, files, true); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE apps SET kaisen_build_id = 1"); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "UPDATE kaisen_builds SET app_id = 7, test_status = 'pending', test_ran_at = ?", store.Now())
			return err
		})
	}
	b.page.fetch = func(method, address, body string, header http.Header) *Page {
		who := "nobody"
		if strings.Contains(header.Get("Cookie"), session) {
			who = "admin"
		}
		switch strings.TrimPrefix(address, "https://b.example.com") {
		case "/__kaisen/errors":
			if header.Get("Authorization") != "Bearer errors-token" {
				return &Page{403, http.Header{}, nil}
			}
			return &Page{200, http.Header{}, []byte(`{"events": [{"type": "error", "message": "x is not defined"}]}`)}
		case signInPath:
			*signIns++
			if method != "POST" || !strings.Contains(body, "password="+password) || header.Get("Origin") != "https://b.example.com" {
				t.Error("signed in with", method, body, header)
			}
			return &Page{signedIn, http.Header{"Set-Cookie": {"sid=" + session + "; Path=/; HttpOnly"}}, nil}
		case "/me":
			return &Page{200, http.Header{"Set-Cookie": {"seen=1"}}, []byte("as " + who + " with origin " + header.Get("Origin") + " and " + header.Get("Cookie"))}
		}
		return &Page{200, http.Header{}, []byte("home of " + who)}
	}
	return h, signIns
}

// A run from the first file to the push, with a sign-in as the test account, a package that is too old, and a reviewer who looks
// at the preview.
func TestWholeRun(t *testing.T) {
	read := map[Role]string{}
	b := newBench(t, func(_ *bench, _ int, talk *Talk) *Reply { read[talk.Role] = dumps(talk.Messages); return builds(talk) })
	h, signIns := b.furnish()
	b.step()
	b.ended("done", "")
	for role, all := range map[Role][]string{
		Builder: {"TESTS: PASSED", "Browser errors since the last check", "x is not defined", "signed in as the platform test admin", "as admin", "cookies kept for later requests: seen, sid", "with origin https://b.example.com",
			"Use either as_admin or reset_cookies", "files changed since the last deploy_preview", "cookies cleared", "as_admin signs in once per step", "2.0.0 -> 3.5.0", "package_response"},
		Reviewer: {"as nobody", "status: running", "hello there", "write_file is not available to the reviewer", "Call submit_review with your verdict.", "Upgraded on purpose"},
		Steward:  {"3.5.0", `\"status\":\"invalid\"`, "deploy_preview is not available to the package steward"},
	} {
		for _, want := range all {
			if !strings.Contains(read[role], want) {
				t.Errorf("the %s doesn't read %q in %s", role, want, read[role])
			}
		}
		for _, secret := range []string{session, password, "errors-token"} {
			if strings.Contains(read[role], secret) {
				t.Errorf("the %s reads %q", role, secret)
			}
		}
	}
	if *signIns != 1 {
		t.Error("signed in", *signIns, "times")
	}
	if s := b.told("deploy"); !strings.Contains(s, "Preview deployed: ") {
		t.Error(s)
	}
	if s := b.told("push"); len(h.pushed) != 1 || len(h.pushed[0].Files) == 0 || !strings.HasPrefix(s, "Pushed to https://github.com/a/b") || strings.Contains(s, "not-a-github-token") {
		t.Errorf("pushed %d times: %s", len(h.pushed), s)
	}
	h.err = &GitHubError{Text: "no such repository"}
	o, err := BuildByID(t.Context(), b.DB, 1)
	if err == nil {
		err = b.pushAfter(t.Context(), 1, o)
	}
	if s := b.told("push"); err != nil || !strings.Contains(s, "Automatic push failed: no such repository.") {
		t.Error(err, s)
	}
	h.err = editedOutside("a/b", "kaisen/x", "c1")
	if err := b.pushAfter(t.Context(), 1, o); err != nil {
		t.Fatal(err)
	}
	p, err := LatestPush(t.Context(), b.DB, 1, time.Now())
	if s := b.told("push"); err != nil || p == nil || p.Code.String != EditedOutside || p.URL.String != "https://github.com/a/b/commit/c1" || !strings.Contains(s, "Not pushed. The code on the branch kaisen/x was changed outside Kaisen, and Kaisen's next push would undo those changes. So the build has moved out of Kaisen.") {
		t.Errorf("%v %+v %s", err, p, s)
	}
}

// Every statement of that run fails once. The run then goes on from where it was, or it ends and says so; what the model reads
// always has a result for every call, and nothing is taken for done that isn't.
func TestEveryStatement(t *testing.T) {
	storetest.SQLiteOnly(t)
	b := newBench(t, func(_ *bench, _ int, talk *Talk) *Reply { return builds(talk) })
	b.furnish()
	b.Watch = time.Hour // it would take a turn at the counter now and then
	var path string
	if err := b.DB.RawForTests().QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	b.DB.Close()
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ends := map[string]int{}
	for n := 1; ; n++ {
		if err := errors.Join(os.WriteFile(path, file, 0o600), os.RemoveAll(path+"-journal")); err != nil {
			t.Fatal(err)
		}
		left := n
		b.DB = storetest.Faulty(path, &left)
		b.Settings, b.lock = settings.New(b.DB, b.Config), nil
		busy, err := b.Step(t.Context())
		reached := left <= 0
		left = -1
		r := b.run()
		if err == nil && busy && !r.Ended() {
			t.Errorf("statement %d: the run is %s, and nobody heard of the trouble", n, r.Status)
		}
		for range 3 {
			if r = b.run(); !r.Ended() {
				b.step()
			}
		}
		if r = b.run(); r.Status != "done" && !(r.Status == "error" && r.Error.String == "Metering failed; run stopped.") {
			t.Errorf("statement %d: the run ended as %s: %s", n, r.Status, r.Error.String)
		}
		ends[r.Status]++
		if s := unanswered(r.Messages); s != "" {
			t.Errorf("statement %d: %s has no result", n, s)
		}
		// a check whose cost can't be recorded is left out, and the run says so
		note := Text(get(r.packages(), "note"))
		if vue, err := FileText(t.Context(), b.DB, 1, "package.json"); r.Status == "done" && (err != nil || !strings.Contains(vue.String, "3.5.0") && !strings.Contains(note, "metering failed")) {
			t.Errorf("statement %d: done with %q, %q, %v", n, vue.String, note, err)
		}
		b.DB.Close()
		if !reached {
			t.Log(n-1, "statements", ends)
			if n < 200 {
				t.Error("too few")
			}
			return
		}
	}
}

// unanswered is a call of a tool without a result. With one, the provider refuses the conversation for good.
func unanswered(all Messages) string {
	open := map[string]bool{}
	for _, m := range all {
		blocks := Blocks(m.(pyjson.Obj))
		for _, x := range blocks {
			if get(x, "type") == "tool_result" {
				delete(open, Text(get(x, "tool_use_id")))
			}
		}
		for id := range open {
			return id
		}
		for _, x := range blocks {
			if get(x, "type") == "tool_use" {
				open[Text(get(x, "id"))] = true
			}
		}
	}
	for id := range open {
		return id
	}
	return ""
}

// The reviewer can send a finished run back once, and nothing that goes wrong with a check keeps a run from ending.
func TestChecks(t *testing.T) {
	broken := in("verdict", "changes", "findings", []any{"The page is empty."})
	for _, c := range []struct {
		name   string
		before string // runs before the step
		check  func(b *bench, n int) *Reply
		asked  int // the reviewer
		note   string
	}{
		{"sent back", "", func(_ *bench, n int) *Reply {
			return []*Reply{calls("submit_review", broken), calls("submit_review", in("verdict", "approve", "findings", []any{}))}[min(n-1, 1)]
		}, 1, ""},
		{"nothing to say", "", func(*bench, int) *Reply { return say("Hm.") }, reviewTurns, fmt.Sprintf("no verdict after %d turns", reviewTurns)},
		{"refused", "", func(*bench, int) *Reply { return &Reply{Stop: "refusal"} }, 1, "the reviewer model stopped (refusal)"},
		{"an unknown model", "UPDATE kaisen_settings SET reviewer_model = 'gone'", nil, 0, "unknown reviewer model gone"},
		{"the build's cap", "", func(b *bench, _ int) *Reply {
			b.exec("UPDATE kaisen_settings SET cap_build = 0.01")
			b.exec("INSERT INTO kaisen_events (run_id, build_id, project_id, user_id, model, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, web_searches, usd, `at`) VALUES (1, 1, 1, 1, 'm', 1, 1, 0, 0, 0, 1, '2020-01-01 00:00:00')")
			return calls("list_files", in())
		}, 1, "Build cap $0.01 reached."},
	} {
		t.Run(c.name, func(t *testing.T) {
			asked, heard := 0, ""
			b := newBench(t, func(b *bench, _ int, talk *Talk) *Reply {
				if talk.Role == Reviewer {
					asked++
					return c.check(b, asked)
				}
				heard = dumps(talk.Messages)
				return calls("finish", in("summary", "Done.", "review_response", []any{"fixed: it says hello now"}))
			})
			b.exec("UPDATE kaisen_settings SET reviewer = 'on'")
			b.exec("INSERT INTO kaisen_files (build_id, path, content, size) VALUES (1, 'index.html', 'hello', 5)")
			if c.before != "" {
				b.exec(c.before)
			}
			b.step()
			b.ended("done", "")
			r := b.run()
			if note := Text(get(r.reviewed(), "note")); asked != c.asked || !strings.Contains(note, c.note) {
				t.Errorf("the reviewer was asked %d times: %s", asked, dumps(r.reviewed()))
			}
			if c.note != "" && get(r.reviewed(), "verdict") != "skipped" {
				t.Error(dumps(r.reviewed()))
			}
			if c.note == "" && (!strings.Contains(heard, "The page is empty.") || !strings.Contains(dumps(r.reviewed()), "fixed: it says hello now")) {
				t.Error("the builder reads", heard, "and the review is", dumps(r.reviewed()))
			}
		})
	}
}

// What the builder reads about errors in its page when there is no list of them.
func TestNoBrowserErrors(t *testing.T) {
	b := newBench(t, nil)
	static, _ := manifest(staticSite)
	python, _ := manifest(pythonApp)
	for _, c := range []struct {
		on     bool
		m      pyjson.Obj
		token  string
		answer *Page
		want   string
	}{
		{false, static, "t", nil, ""},
		{true, python, "t", nil, "only collected for static builds"},
		{true, static, "", nil, "could not be read"},
		{true, static, "t", nil, "could not be read"},
		{true, static, "t", &Page{Status: 404}, "could not be read"},
		{true, static, "t", &Page{Status: 200, Body: []byte("<html>")}, "could not be read"},
	} {
		b.page.fetch = func(string, string, string, http.Header) *Page { return c.answer }
		if got := b.browserErrors(t.Context(), c.on, c.m, "x.example.com", c.token, nil); !strings.Contains(got, c.want) || c.want == "" && got != "" {
			t.Errorf("%+v: %q", c, got)
		}
	}
}
