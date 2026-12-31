package s3_test

import (
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/objectstore"
	"github.com/seaburr/picopaas/server/internal/s3"
)

// What only backups use, on a real store: Garage, from scripts/dev/garage-up.sh. server/test.sh starts it.
func TestBackupsInGarage(t *testing.T) {
	admin := os.Getenv("GARAGE_TEST_ADMIN_URL")
	if admin == "" {
		t.Skip("needs Garage; server/test.sh runs it")
	}
	ctx, id := t.Context(), 1_000_000+rand.Int64N(1_000_000_000)
	g := objectstore.NewGarage(admin, os.Getenv("GARAGE_TEST_ADMIN_TOKEN"), os.Getenv("GARAGE_TEST_S3_ENDPOINT"), os.Getenv("GARAGE_TEST_REGION"), os.Getenv("GARAGE_TEST_ACCESS_KEY_ID"), os.Getenv("GARAGE_TEST_SECRET_ACCESS_KEY"))
	made, err := g.Create(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Delete(ctx, id)
	c := &s3.Client{Endpoint: made.Endpoint, Region: made.Region, KeyID: made.KeyID, Secret: made.Secret, PathStyle: true, HTTP: http.DefaultClient}
	for _, key := range []string{"backups/apps/7/db/config", "backups/apps/7/db/keys/a", "backups/apps/12/x", "exports/1/3.sql.gz"} {
		to, err := c.Presign(http.MethodPut, made.Bucket, key, 5, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := http.NewRequest(http.MethodPut, to, strings.NewReader("12345"))
		if resp, err := http.DefaultClient.Do(r); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatal(key, resp, err)
		}
	}
	if names, err := c.Folders(ctx, made.Bucket, "backups/apps/"); err != nil || !slices.Equal(names, []string{"12", "7"}) {
		t.Errorf("folders %q, %v", names, err)
	}
	to, err := c.PresignFile(made.Bucket, "exports/1/3.sql.gz", "My_app-db-backup1.sql.gz", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(to)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "12345" || resp.Header.Get("Content-Disposition") != `attachment; filename="My_app-db-backup1.sql.gz"` {
		t.Errorf("%s, %q", b, resp.Header)
	}
	for _, key := range []string{"exports/1/9.sql.gz", "other"} {
		if err := c.StartUpload(ctx, made.Bucket, key); err != nil {
			t.Fatal(err)
		}
	}
	all, err := c.Uploads(ctx, made.Bucket, "exports/")
	if err != nil || len(all) != 1 || all[0].Key != "exports/1/9.sql.gz" || time.Since(all[0].Initiated).Abs() > time.Hour {
		t.Fatalf("uploads %+v, %v", all, err)
	}
	if err := c.Abort(ctx, made.Bucket, all[0]); err != nil {
		t.Error(err)
	}
	if all, err := c.Uploads(ctx, made.Bucket, ""); err != nil || len(all) != 1 || all[0].Key != "other" {
		t.Errorf("after one is dropped: %+v, %v", all, err)
	} else if err := c.Abort(ctx, made.Bucket, all[0]); err != nil {
		t.Error(err)
	}
}
