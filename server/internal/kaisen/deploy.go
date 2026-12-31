package kaisen

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/cron"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/spec"
	"github.com/seaburr/picopaas/server/internal/store"
)

// What a build's app needs, and what a deployment leaves in the build's rows. Port of app/kaisen/deploy.py; the deployment itself
// is in internal/httpapi, since it goes the way of every other spec.

// DeployError says why a build can't be deployed. When it's Final, no change to the files helps.
type DeployError struct {
	Text   string
	Final  bool
	Status int // of the API's answer
}

func (e *DeployError) Error() string { return e.Text }

func noDeploy(text string) error { return &DeployError{text, false, 422} }

const (
	previewPort   = 8080
	bundleVar     = "KAISEN_BUNDLE_URL"
	browserVar    = "KAISEN_BROWSER_ERRORS_TOKEN" // a secret of the app, new with each deployment
	proxiesVar    = "FOUNDATION_TRUSTED_PROXIES"  // without it every visitor of the foundation shares an address (K203)
	maxTest       = 300                           // characters of the test command
	defaultVolume = "/data"
)

var (
	engines = pyjson.Obj{{K: "mysql", V: "mysql"}, {K: "postgres", V: "pg"}} // by their names in kaisen.json

	dbVars = pyjson.Obj{{K: "DB_HOST", V: "${{ db.host }}"}, {K: "DB_PORT", V: "${{ db.port }}"}, {K: "DB_NAME", V: "${{ db.name }}"}, {K: "DB_USER", V: "${{ db.user }}"},
		{K: "DB_PASSWORD", V: "${{ db.password }}"}, {K: "DB_CA_CERT", V: "${{ db.ca_cert }}"}, {K: "DATABASE_URL", V: "${{ db.url }}"}}
	bucketVars = pyjson.Obj{{K: "S3_ENDPOINT", V: "${{ storage.endpoint }}"}, {K: "S3_REGION", V: "${{ storage.region }}"}, {K: "S3_BUCKET", V: "${{ storage.bucket }}"},
		{K: "S3_ACCESS_KEY", V: "${{ storage.access_key }}"}, {K: "S3_SECRET_KEY", V: "${{ storage.secret_key }}"}}
)

// Wanted is what kaisen.json asks the platform for.
type Wanted struct {
	Database string // its name in kaisen.json, or ""
	Bucket   bool
	Volume   string // where it's mounted, or ""
	Jobs     []store.Job
}

func (w *Wanted) engine() string { return text(get(engines, w.Database)) }

func (w *Wanted) resources() bool { return w.Database != "" || w.Bucket || w.Volume != "" }

func isTrue(v any) bool {
	n, ok := number(v)
	return ok && n == 1
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

// Want reads kaisen.json. A broken one asks for nothing: the preview reports it when it starts.
func Want(files map[string]string, cfg *config.Config) (*Wanted, error) {
	w := &Wanted{}
	m, err := manifest(files[manifestPath])
	if err != nil {
		return w, nil
	}
	if v := get(m, "database"); !off(v) && v != "" {
		if w.Database = text(v); w.engine() == "" {
			return nil, noDeploy(`kaisen.json "database" must be one of mysql, postgres (got ` + repr(v) + ").")
		}
	}
	bucket := get(m, "bucket")
	if w.Bucket = isTrue(bucket); !w.Bucket && !off(bucket) {
		return nil, noDeploy(`kaisen.json "bucket" must be true or false (got ` + repr(bucket) + ").")
	}
	if v := get(m, "volume"); !off(v) {
		o, ok := v.(pyjson.Obj)
		if !ok || slices.ContainsFunc(o, func(kv pyjson.KV) bool { return kv.K != "path" }) {
			return nil, noDeploy(`kaisen.json "volume" must look like {"path": "/data"}.`)
		}
		path := defaultVolume
		if len(o) > 0 {
			path = text(get(o, "path"))
		}
		if w.Volume, err = spec.MountPath(path); err != nil {
			return nil, noDeploy(`kaisen.json "volume" path: ` + err.Error())
		}
		if !cfg.VolumesEnabled {
			return nil, &DeployError{"Persistent volumes are not enabled on this platform, so kaisen.json can't ask for a " +
				`"volume". Remove it and keep data in the database or a bucket.`, true, 422}
		}
	}
	if w.Jobs, err = wantedJobs(get(m, "jobs"), cfg); err != nil {
		return nil, &DeployError{"kaisen.json " + err.Error(), true, 422}
	}
	if v := get(m, "test"); v != nil && v != "" {
		if s, ok := v.(string); !ok || len([]rune(s)) > maxTest {
			return nil, noDeploy(fmt.Sprintf(`kaisen.json "test" must be a command string of at most %d characters.`, maxTest))
		}
	}
	if get(m, "runtime") == "static" && w.resources() {
		return nil, noDeploy(`A "static" runtime has no server code, so it can't use a database, bucket or volume. Use "python" or "node", or remove those keys from kaisen.json.`)
	}
	return w, nil
}

func wantedJobs(v any, cfg *config.Config) (out []store.Job, err error) {
	list, ok := v.([]any)
	switch {
	case off(v):
		return nil, nil
	case !ok:
		return nil, refusal(`"jobs" must be a list of {"name", "schedule", "command"} objects.`)
	case len(list) > cfg.JobsMax:
		return nil, refusal(fmt.Sprintf(`"jobs" can declare at most %d jobs.`, cfg.JobsMax))
	}
	for _, v := range list {
		o, ok := v.(pyjson.Obj)
		if !ok || slices.ContainsFunc(o, func(kv pyjson.KV) bool { return !slices.Contains([]string{"name", "schedule", "command"}, kv.K) }) {
			return nil, refusal(`Each job must look like {"name": "cleanup", "schedule": "0 3 * * *", "command": ["python", "jobs/cleanup.py"]}.`)
		}
		j := store.Job{Name: text(get(o, "name")), Enabled: true}
		if !spec.JobName(j.Name) {
			return nil, refusal(fmt.Sprintf("Job name %s: use 1-%d lowercase letters, digits and hyphens, starting and ending with a letter or digit.", repr(get(o, "name")), spec.JobNameMax))
		}
		if slices.ContainsFunc(out, func(x store.Job) bool { return x.Name == j.Name }) {
			return nil, refusal(`Job name "` + j.Name + `" is declared twice.`)
		}
		wrong := func(err error) error { return refusal(`Job "` + j.Name + `": ` + err.Error()) }
		schedule, ok := get(o, "schedule").(string)
		if !ok || len([]rune(schedule)) > cron.Max {
			return nil, wrong(refusal("The schedule is too long."))
		}
		if j.Schedule, err = cron.Validate(schedule, cfg.JobMinMinutes); err != nil {
			return nil, wrong(err)
		}
		args, _ := get(o, "command").([]any)
		for _, a := range args {
			j.Command = append(j.Command, text(a)) // what isn't a text is as wrong as an empty one
		}
		if err := spec.Command(j.Command); err != nil {
			return nil, wrong(err)
		}
		out = append(out, j)
	}
	return out, nil
}

// owned reports whether a variable of the app belongs to the deployment, which writes it anew. The others are the user's.
func owned(key string) bool {
	return strings.HasPrefix(key, "KAISEN_") || strings.HasPrefix(key, "DB_") || key == "DATABASE_URL" || key == proxiesVar || get(bucketVars, key) != nil
}

// Preview is a build's app as it is now, or an empty one, and what its next deployment takes from the build.
type Preview struct {
	App *store.App // ID is 0 when there is none
	Env []store.EnvVar

	Build       *Build
	Want        *Wanted
	Own         []*Secret // the build's
	Secrets     []Named   // those that can be read, and the foundation's
	Browser     bool      // report the browser's errors
	Foundation  bool
	LockVersion int64
}

// Named is a secret in the clear.
type Named struct{ Name, Value string }

func (p *Preview) secret(name string) (string, bool) {
	for _, s := range p.Secrets {
		if s.Name == name {
			return s.Value, true
		}
	}
	return "", false
}

// handmade reports whether somebody gave the app a secret variable by hand.
func (p *Preview) handmade() bool {
	return slices.ContainsFunc(p.Env, func(e store.EnvVar) bool {
		return e.Secret && !owned(e.Key) && !slices.ContainsFunc(p.Own, func(s *Secret) bool { return s.Name == e.Key })
	})
}

// Check refuses a deployment that the app or the rules for the web don't allow. blockWeb is the administrators' setting.
func (p *Preview) Check(blockWeb bool, hasServer func(engine string) (bool, error)) error {
	w := p.Want
	if p.Build.UsedWeb { // text from a page may have shaped the files (K185, K190)
		conflict := func(text string) error { return &DeployError{text, true, 409} }
		if slices.ContainsFunc(p.Own, func(s *Secret) bool { _, ok := p.secret(s.Name); return ok }) {
			return conflict("This build used web search or fetch, so it can't deploy with build secrets. Remove the secrets or start a new build without web access.")
		}
		switch {
		case !blockWeb:
		case w.resources():
			return conflict("This run used web access, so its preview can't have a database, bucket or volume. Start a new build without web access (an admin can change this in Settings).")
		case p.handmade():
			return conflict("This run used web access, and its preview has secret environment variables, so it can't deploy. Remove those variables or start a new build without web access (an admin can change this in Settings).")
		}
	}
	a := p.App
	if a.WantDB {
		have := a.Engine
		for _, kv := range engines {
			if kv.V == a.Engine {
				have = kv.K
			}
		}
		if w.Database == "" {
			return noDeploy(fmt.Sprintf(`This app already has a %s database and it cannot be removed. Put "database": "%s" back into kaisen.json.`, have, have))
		}
		if w.engine() != a.Engine {
			return noDeploy(fmt.Sprintf(`This app already uses %s and the database engine cannot change. Put "database": "%s" back into kaisen.json, or take the build offline and build a new app.`, have, have))
		}
	}
	if a.WantStorage && !w.Bucket {
		return noDeploy(`This app already has a bucket and it cannot be removed. Put "bucket": true back into kaisen.json.`)
	}
	if a.VolumeGi.Valid && w.Volume == "" {
		return noDeploy(`This app already has a volume and it cannot be removed. Put "volume": {"path": "` + a.VolumeMount.String + `"} back into kaisen.json.`)
	}
	if w.engine() != "pg" || a.WantDB {
		return nil
	}
	if ok, err := hasServer("pg"); ok || err != nil {
		return err
	}
	if ok, err := hasServer("mysql"); err != nil {
		return err
	} else if ok {
		return noDeploy(`PostgreSQL is not available on this platform. Set "database": "mysql" in kaisen.json and deploy again; mysql is available and no database has been created for this app yet.`)
	}
	return noDeploy(`PostgreSQL is not available on this platform and neither is any other database. Remove "database" from kaisen.json and keep data in a volume or a bucket instead.`)
}

// CheckJobs refuses jobs that don't fit beside those that people made by hand.
func CheckJobs(ctx context.Context, q store.Q, app int64, want []store.Job, most int) error {
	mine, err := store.HandMadeJobs(ctx, q, app)
	if err != nil {
		return err
	}
	for _, j := range want {
		if slices.Contains(mine, j.Name) {
			return &DeployError{`This app already has a job named "` + j.Name + `" that you created. Rename the one in kaisen.json or delete yours.`, true, 422}
		}
	}
	if len(mine)+len(want) > most {
		return &DeployError{fmt.Sprintf("An app can have at most %d scheduled jobs and %d of them were created by hand. Remove some from kaisen.json or delete one of yours.", most, len(mine)), true, 422}
	}
	return nil
}

// Stale reports whether the app differs from what the build asks for, so that the same files have to be deployed again.
func (p *Preview) Stale(box *fernet.Box) bool {
	a, w := p.App, p.Want
	if a.WantDB != (w.Database != "") || a.WantDB && a.Engine != w.engine() || a.WantStorage != w.Bucket || a.VolumeGi.Valid != (w.Volume != "") || w.Volume != "" && a.VolumeMount.String != w.Volume {
		return true
	}
	have := map[string]string{}
	for _, e := range p.Env {
		if e.Key == bundleVar && !e.Secret { // from before the address was a secret
			return true
		}
		if e.Secret || e.Key == browserVar {
			have[e.Key] = reveal(box, sql.NullString{String: e.Token, Valid: true})
		}
	}
	return (have[browserVar] != "") != p.Browser || slices.ContainsFunc(p.Secrets, func(s Named) bool { return have[s.Name] != s.Value })
}

// scalar is a YAML string.
func scalar(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r >= ' ' && r <= '~':
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// Spec writes the app's spec for a bundle with this hash, and lists the values of its secrets. The bundle's address opens it to
// anyone, so it's a secret as well.
func (p *Preview) Spec(name, image, project, address, hash string, box *fernet.Box) (string, map[string]string) {
	w := p.Want
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: picopaas/v1\nname: %s\nimage: %s\nport: %d\nproject: %s\nhealthCheck:\n  enabled: false\n", scalar(name), scalar(image), previewPort, scalar(project))
	if w.resources() {
		b.WriteString("resources:\n")
	}
	if w.Database != "" {
		b.WriteString("  db: true\n  db_engine: " + w.engine() + "\n")
	}
	if w.Bucket {
		b.WriteString("  storage: true\n")
	}
	if w.Volume != "" {
		fmt.Fprintf(&b, "  volume:\n    sizeGi: %d\n    mountPath: %s\n", config.VolumeDefaultGi, scalar(w.Volume))
	}
	env := pyjson.Obj{{K: "KAISEN_BUNDLE_SHA256", V: hash}, {K: "KAISEN_TEST_TIMEOUT_SECONDS", V: "120"}, {K: "KAISEN_TEST_OUTPUT_BYTES", V: "4096"}}
	if w.Database != "" {
		env = append(env, dbVars...)
	}
	if w.engine() == "pg" {
		env = append(env, pyjson.KV{K: "DB_TLS", V: "${{ db.tls }}"})
	}
	if w.Bucket {
		env = append(env, bucketVars...)
	}
	secrets, values := []string{bundleVar}, map[string]string{bundleVar: address}
	if p.Browser {
		env = append(env, pyjson.KV{K: "KAISEN_BROWSER_ERRORS", V: "1"})
		secrets, values[browserVar] = append(secrets, browserVar), secretText(32)
	}
	if p.Foundation {
		env = append(env, pyjson.KV{K: proxiesVar, V: "1"}, pyjson.KV{K: "KAISEN_FOUNDATION_SHA256", V: LockHash(p.LockVersion)})
	}
	for _, e := range p.Env {
		if _, ours := p.secret(e.Key); ours || owned(e.Key) {
			continue
		}
		if e.Secret { // it keeps its value
			secrets = append(secrets, e.Key)
		} else if v, err := box.Decrypt(e.Token); err == nil {
			env = with(env, e.Key, v)
		}
	}
	for _, s := range p.Secrets {
		secrets, values[s.Name] = append(secrets, s.Name), s.Value
	}
	b.WriteString("env:\n")
	for _, kv := range env {
		b.WriteString("  " + scalar(kv.K) + ": " + scalar(kv.V.(string)) + "\n")
	}
	b.WriteString("secrets:\n")
	for _, s := range secrets {
		b.WriteString("  - " + scalar(s) + "\n")
	}
	return b.String(), values
}

func secretText(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Read fills in what the build asks for and keeps ready.
func (p *Preview) Read(ctx context.Context, db *store.DB, tx *store.Tx, box *fernet.Box, files map[string]string, project *store.Project) (err error) {
	if p.Own, err = Secrets(ctx, tx, p.Build.ID); err != nil {
		return err
	}
	p.Browser = p.Build.BrowserErrors && project.BrowserErrors && Runtime(files[manifestPath]) == "static"
	for _, s := range p.Own {
		if v := reveal(box, sql.NullString{String: s.Value, Valid: true}); v != "" {
			p.Secrets = append(p.Secrets, Named{s.Name, v})
		}
	}
	if p.Foundation = ParseFoundation(files[manifestPath]).On; !p.Foundation {
		return nil
	}
	if p.LockVersion = LaidVersion(files[lockPath]); p.LockVersion == 0 {
		p.LockVersion = library.version
	}
	names := []string{AdminSecret, TestSecret}
	if p.Build.UsedWeb { // then there is no test account (K196, K206)
		names = names[:1]
		if _, err := tx.ExecContext(ctx, "DELETE FROM kaisen_secrets WHERE build_id = ? AND name = ?", p.Build.ID, TestSecret); err != nil {
			return err
		}
	}
	for _, name := range names {
		v, err := OwnSecret(ctx, tx, box, p.Build.ID, name)
		if err == nil && v == "" {
			v, err = newSecret(ctx, db, tx, box, p.Build.ID, name)
		}
		if err != nil {
			return err
		}
		p.Secrets = append(p.Secrets, Named{name, v})
	}
	return nil
}

func newSecret(ctx context.Context, db *store.DB, tx *store.Tx, box *fernet.Box, build int64, name string) (string, error) {
	v := secretText(24)
	enc, err := box.Encrypt(v)
	if err != nil {
		return "", err
	}
	if n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM kaisen_secrets WHERE build_id = ? AND name = ?", build, name); err != nil {
		return "", err
	} else if n > 0 { // one that can't be read any more
		_, err = tx.ExecContext(ctx, "UPDATE kaisen_secrets SET value_enc = ?, updated_at = ? WHERE build_id = ? AND name = ?", enc, store.Now(), build, name)
		return v, err
	}
	_, err = db.Insert(ctx, tx, "INSERT INTO kaisen_secrets (build_id, name, value_enc, updated_at) VALUES (?, ?, ?, ?)", build, name, enc, store.Now())
	return v, err
}

// MakeBundle stores a build's files for its app, in place of the ones before, and returns the last part of their address and their
// hash. With reuse, the same files as before are left alone, and the address is "".
func MakeBundle(ctx context.Context, db *store.DB, tx *store.Tx, b *Build, files map[string]string, reuse bool) (token, hash string, err error) {
	var all []File
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if !HoldsSecrets(p) { // an old build may have such a file, and the preview is public
			all = append(all, File{p, []byte(files[p])})
		}
	}
	if len(all) == 0 {
		return "", "", noDeploy("The build has no files yet.")
	}
	images, err := ImageFiles(ctx, tx, b.ID)
	if err != nil {
		return "", "", err
	}
	at := time.Unix(0, 0) // not when it was last changed: the same files have to give the same hash
	if b.CreatedAt.Valid {
		at = b.CreatedAt.Time
	}
	data, err := Archive(b.Slug, all, images, at)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(data)
	hash = hex.EncodeToString(sum[:])
	if reuse {
		last, err := one(store.List(ctx, tx, func(s *sql.NullString) []any { return []any{s} }, "SELECT sha256 FROM kaisen_bundles WHERE build_id = ? ORDER BY id DESC LIMIT 1", b.ID))
		if err != nil || last != nil && last.String == hash {
			return "", hash, err
		}
	}
	token = secretText(32)
	id, err := db.Insert(ctx, tx, "INSERT INTO kaisen_bundles (build_id, token_hash, sha256, `data`, created_at) VALUES (?, ?, ?, ?, ?)", b.ID, Hash([]byte(token)), hash, data, store.Now())
	if err == nil {
		_, err = tx.ExecContext(ctx, "DELETE FROM kaisen_bundles WHERE build_id = ? AND id != ?", b.ID, id)
	}
	return token, hash, err
}

// Deployed records in the build that its app has a new version. notes are about files that the foundation replaced.
func (p *Preview) Deployed(ctx context.Context, db *store.DB, tx *store.Tx, files map[string]string, notes []string) error {
	b := p.Build
	if _, err := tx.ExecContext(ctx, "UPDATE apps SET kaisen_build_id = ? WHERE id = ?", b.ID, p.App.ID); err != nil {
		return err
	}
	if len(notes) > 0 {
		if err := Tell(ctx, db, tx, b.ID, sql.NullInt64{}, "deploy", strings.Join(notes, " "), "closed"); err != nil {
			return err
		}
	}
	var status sql.NullString
	var at store.Time
	if m, err := manifest(files[manifestPath]); err == nil && pyval.Strip(text(get(m, "test"))) != "" {
		status, at = sql.NullString{String: "pending", Valid: true}, store.Now()
	}
	_, err := tx.ExecContext(ctx, "UPDATE kaisen_builds SET app_id = ?, test_status = ?, test_ran_at = ?, test_tail = NULL WHERE id = ?", p.App.ID, status, at, b.ID)
	return err
}

// CloseNotices puts away what the inbox says about deployments that failed before.
func CloseNotices(ctx context.Context, q store.Q, build int64) error {
	_, err := q.ExecContext(ctx, "UPDATE kaisen_inbox SET status = 'closed' WHERE build_id = ? AND kind = 'deploy' AND status = 'open'", build)
	return err
}
