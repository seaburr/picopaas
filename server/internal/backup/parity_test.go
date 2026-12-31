package backup

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

// A step says what is asked for, and how the cluster and the bucket answer. server/parity/backups.py has the same runner.
type step struct {
	Reset, Over          bool
	Do                   string
	Now                  time.Time
	App, Run, Set, Admin int64
	Platform             int64
	Ends                 map[string]end
	Old, Broken          []string
	Uploads              int
	Orphans              [3]int
	Repositories         []int64
}

type end struct {
	State string
	Lines []string
}

type fake struct {
	step
	all   *end // of every job that Ends doesn't have
	calls []any
	image string
}

var errRefused = errors.New("refused")

func (f *fake) note(call ...any) error {
	f.calls = append(f.calls, call)
	last, _ := call[len(call)-1].(string)
	if slices.Contains(f.Broken, call[0].(string)) || (call[0] == "start" || call[0] == "status") && slices.Contains(f.Broken, last) {
		return errRefused
	}
	return nil
}

func (f *fake) Start(_ context.Context, j *Job) error {
	secret, job := manifestsOf(j, f.image)
	f.calls = append(f.calls, []any{"manifests", secret, job})
	return f.note("start", j.Name)
}

func (f *fake) Status(_ context.Context, namespace, name string) (Ended, error) {
	err := f.note("status", namespace, name)
	if e, ok := f.Ends[name]; ok {
		return endedOf(e.State, e.Lines, false), err
	} else if f.all != nil {
		return endedOf(f.all.State, f.all.Lines, false), err
	}
	return Ended{State: "missing"}, err
}

func (f *fake) Cleanup(_ context.Context, namespace, name string) error {
	return f.note("cleanup", namespace, name)
}
func (f *fake) AllowStore(context.Context) error { return nil }

func names(active map[string]bool) []string {
	return slices.AppendSeq([]string{}, slices.Values(slices.Sorted(maps.Keys(active))))
}

func (f *fake) SweepSecrets(_ context.Context, namespace string, active map[string]bool) (int, error) {
	return 0, f.note("sweep", namespace, names(active))
}

func (f *fake) SweepOrphans(_ context.Context, namespaces []string, active map[string]bool, age time.Duration, most int) (Swept, error) {
	if err := f.note("orphans", namespaces, names(active), int(age.Seconds()), most); err != nil {
		return Swept{}, err
	}
	return Swept{Jobs: f.Orphans[0], Pods: f.Orphans[1], Secrets: f.Orphans[2]}, nil
}

func (f *fake) Link(_ context.Context, key, name string, expires time.Duration) (string, error) {
	return "https://backups.example.com/" + key, f.note("link", key, name, int(expires.Seconds()))
}
func (f *fake) DeleteExports(_ context.Context, keys []string) error { return f.note("delete", keys) }

func (f *fake) SweepExports(_ context.Context, age time.Duration) ([]string, error) {
	if err := f.note("exports", int(age.Seconds())); err != nil {
		return nil, err
	}
	return f.Old, nil
}

func (f *fake) AbortUploads(_ context.Context, age time.Duration, most int) (int, error) {
	if err := f.note("uploads", int(age.Seconds()), most); err != nil {
		return 0, err
	}
	return f.Uploads, nil
}

func (f *fake) Repositories(context.Context) ([]int64, error) {
	if err := f.note("repositories"); err != nil {
		return nil, err
	}
	return f.step.Repositories, nil
}

func engine(t testing.TB, cfg *config.Config, db *store.DB, r Runner) *Engine {
	box, err := fernet.New(cfg.FernetKey)
	if err != nil {
		t.Fatal(err)
	}
	set := settings.New(db, cfg)
	return &Engine{DB: db, Config: cfg, Settings: set, Limits: &resources.Rules{Settings: set, Config: cfg}, Box: box, Runner: r}
}

func ids(runs []*store.BackupRun) []int64 {
	out := []int64{}
	for _, r := range runs {
		out = append(out, r.ID)
	}
	return out
}

// answer does what a step says, and returns what Python's answer looks like.
func (f *fake) answer(ctx context.Context, e *Engine) (any, error) {
	at := store.At(f.Now)
	run, err := store.OneBackupRun(ctx, e.DB, "id = ?", f.Run)
	if err != nil {
		return nil, err
	}
	apps, err := store.AnyApps(ctx, e.DB, "id = ?", f.App)
	if err != nil {
		return nil, err
	}
	if run == nil && slices.Contains([]string{"into", "restore", "delete", "export"}, f.Do) {
		return nil, nil
	}
	switch f.Do {
	case "tick":
		return nil, e.Tick(ctx, f.Now)
	case "sweep":
		_, err := e.Sweep(ctx, f.Now)
		return nil, err
	case "final":
		all, err := store.Deploys(ctx, e.DB, apps)
		if err != nil {
			return nil, err
		}
		return e.Final(ctx, all[0], f.Now)
	case "into":
		r, err := e.RestoreInto(ctx, run, apps[0], f.Over, f.Now)
		if err != nil {
			return nil, err
		}
		return r.ID, nil
	case "restore":
		r, safety, err := e.Restore(ctx, f.App, f.Run, f.Now)
		if err != nil {
			return nil, err
		}
		return []int64{r.ID, safety.ID}, nil
	case "delete":
		r, gone, err := e.Delete(ctx, f.App, f.Run, at)
		if err != nil {
			return nil, err
		}
		return []any{r.ID, ids(gone)}, nil
	case "delete set", "export set":
		if f.Set == 0 {
			return nil, nil
		}
		if f.Do == "delete set" {
			queued, gone, err := e.DeleteSet(ctx, f.App, f.Set, at)
			return []any{ids(queued), ids(gone)}, err
		}
	case "platform":
		r, err := e.BackUpPlatform(ctx, "manual", at)
		if r == nil {
			return 0, err
		}
		return r.ID, err
	case "platform export":
		src, err := store.OnePlatformBackup(ctx, e.DB, "id = ?", f.Platform)
		if err != nil || src == nil {
			return nil, err
		}
		r, made, err := e.ExportPlatform(ctx, src, f.Admin, at)
		if err != nil {
			return nil, err
		}
		return []any{r.ID, made, PlatformExportState(r, f.Now)}, nil
	}
	var r *store.BackupRun
	made := false
	if f.Do == "export" {
		r, made, err = e.Export(ctx, f.App, run, at)
	} else {
		r, made, err = e.ExportSet(ctx, f.App, f.Set, at)
	}
	if err != nil {
		return nil, err
	}
	return []any{r.ID, made, FileName(apps[0].Name, r), e.ExportState(r, f.Now)}, nil
}

// TestParity answers server/parity/backups.py, one step for each line of input.
func TestParity(t *testing.T) {
	if os.Getenv("PARITY") == "" {
		t.Skip("run server/parity/run.sh")
	}
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.NotifyThrottle = time.Duration(cfg.NotifyThrottleMinutes) * time.Minute
	cfg.DatabaseURL = "mysql+pymysql://pico:p%40ss%2Fw@db.example.com:25060/platform" // what the jobs for it are told
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<26)
	f := &fake{image: cfg.Work.Backup.Image}
	var e *Engine
	for in.Scan() {
		f.step, f.calls = step{}, nil
		if err := json.Unmarshal(in.Bytes(), &f.step); err != nil {
			t.Fatal(err)
		}
		if f.Reset {
			e = engine(t, cfg, db, f)
		}
		said, err := f.answer(t.Context(), e)
		if r, ok := errors.AsType[*Refusal](err); ok {
			said, err = []any{r.Status, r.Text, r.Wait}, nil
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(map[string]any{"said": said, "calls": f.calls})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println(string(out))
	}
}
