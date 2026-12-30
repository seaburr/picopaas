package alerts

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

func watch(db *store.DB, cfg *config.Config) *Watch {
	return &Watch{DB: db, Config: cfg, Limits: &resources.Rules{Settings: settings.New(db, cfg), Config: cfg}}
}

// TestParity answers server/parity/alerts.py, one run of the rules for each line of input.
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
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<26)
	var flows *Flows
	for in.Scan() {
		var s struct {
			Reset bool
			Now   time.Time
			Ack   []int64
			Flows []Flow
		}
		if err := json.Unmarshal(in.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		if s.Reset {
			flows = NewFlows()
		}
		for _, f := range s.Flows {
			flows.Add(f)
		}
		w := watch(db, cfg)
		if _, err := w.Run(t.Context(), store.At(s.Now)); err != nil {
			t.Fatal(err)
		}
		if _, err := w.CheckFlows(t.Context(), flows, store.At(s.Now)); err != nil {
			t.Fatal(err)
		}
		in, args := store.In(s.Ack)
		acked, err := store.Alerts(t.Context(), db, "id IN "+in, args...)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range acked {
			if ok, err := store.AckAlert(t.Context(), db, a, 6); !ok || err != nil {
				t.Fatal(ok, err)
			}
		}
		fmt.Println("ok")
	}
}
