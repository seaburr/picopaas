package kaisen

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Files that people upload to a build. Port of app/kaisen/uploads.py. An image goes into the project ("asset"), a text only to
// the model ("reference"). Nothing here decodes an image: the image service does that, which knows no secrets.

const (
	// MaxUpload is the most that a request can bring.
	MaxUpload = 4 << 20
	// MaxDescription is in characters.
	MaxDescription = 200

	maxReference       = 100 << 10 // one text
	maxProjectUploads  = 40 << 20
	maxUserUploads     = 100 << 20
	maxPlatformUploads = 2 << 30
	warnPercent        = 80
	maxStem            = 40 // of a stored name
	maxOriginal        = 100
)

// UploadKinds are what a file can be for.
var UploadKinds = []string{"asset", "reference"}

// Refused is an upload that broke a rule. Reason is its class for the audit log; Quiet ones don't get there.
type Refused struct {
	Status       int
	Text, Reason string
}

func (e *Refused) Error() string { return e.Text }

// Quiet reports whether the audit log should leave this out: nothing was wrong with the file itself.
func (e *Refused) Quiet() bool {
	return e.Reason == "busy" || e.Reason == "quota" || e.Reason == "rule"
}

// Blocked is the answer to a file that an administrator took down before.
func Blocked() error { return &Refused{422, "This file can't be uploaded.", "blocklist"} }

// Asset is an uploaded file.
type Asset struct {
	ID, Build        int64
	Kind, Path       string
	Original         string // the name it came with, only to show
	MIME, Ext        string
	Size             int64
	SHA256, Received string // of what is stored, and of what was sent
	Width, Height    sql.NullInt64
	Description      string
	Version          int64
	RunID, CreatedBy sql.NullInt64
	CreatedAt        store.Time
	UpdatedAt        store.Time
	Data             []byte // only set to store it, or by AssetData
}

func (a *Asset) fields() []any {
	return []any{&a.ID, &a.Build, &a.Kind, &a.Path, &a.Original, &a.MIME, &a.Ext, &a.Size, &a.SHA256, &a.Received, &a.Width, &a.Height, &a.Description, &a.Version, &a.RunID,
		&a.CreatedBy, &a.CreatedAt, &a.UpdatedAt}
}

const assetCols = "id, build_id, kind, path, name_orig, mime, ext, size, sha256, orig_sha256, width, height, description, version, run_id, created_by, created_at, updated_at"

// Assets lists a build's uploads.
func Assets(ctx context.Context, q store.Q, build int64) ([]*Asset, error) {
	return store.List(ctx, q, (*Asset).fields, "SELECT "+assetCols+" FROM kaisen_assets WHERE build_id = ? ORDER BY kind, path", build)
}

// AssetByID finds an upload of a build, or returns nil.
func AssetByID(ctx context.Context, q store.Q, build, id int64) (*Asset, error) {
	return one(store.List(ctx, q, (*Asset).fields, "SELECT "+assetCols+" FROM kaisen_assets WHERE id = ? AND build_id = ?", id, build))
}

// FindAssets lists the newest uploads of all builds. An empty hash matches all; one with content is that of the file as stored or
// as received. Only one build's come when that is asked for.
func FindAssets(ctx context.Context, q store.Q, hash string, build int64, ofBuild bool, most int) ([]*Asset, error) {
	return store.List(ctx, q, (*Asset).fields, "SELECT "+assetCols+" FROM kaisen_assets WHERE (? = '' OR sha256 = ? OR orig_sha256 = ?) AND (? OR build_id = ?) ORDER BY id DESC LIMIT ?",
		hash, hash, hash, !ofBuild, build, most)
}

// AssetData is an upload's content.
func AssetData(ctx context.Context, q store.Q, id int64) ([]byte, error) {
	f, err := one(store.List(ctx, q, func(f *File) []any { return []any{&f.Data} }, "SELECT `data` FROM kaisen_assets WHERE id = ?", id))
	if f == nil {
		return nil, err
	}
	return f.Data, err
}

// View is what people see of it.
func (a *Asset) View() pyjson.Obj {
	return pyjson.Obj{{K: "id", V: a.ID}, {K: "kind", V: a.Kind}, {K: "path", V: a.Path}, {K: "name", V: a.Name()}, {K: "name_orig", V: a.Original}, {K: "mime", V: a.MIME}, {K: "ext", V: a.Ext},
		{K: "size", V: a.Size}, {K: "width", V: orNull(a.Width)}, {K: "height", V: orNull(a.Height)}, {K: "description", V: a.Description}, {K: "version", V: a.Version}, {K: "run_id", V: orNull(a.RunID)},
		{K: "sha256", V: a.SHA256}, {K: "created_by", V: orNull(a.CreatedBy)}, {K: "created_at", V: a.CreatedAt.JSON()}, {K: "updated_at", V: a.UpdatedAt.JSON()}}
}

// Name is the file's name without its folder.
func (a *Asset) Name() string { return a.Path[strings.LastIndex(a.Path, "/")+1:] }

// Short is enough of the hash to tell files apart in the audit log.
func (a *Asset) Short() string { return a.SHA256[:min(12, len(a.SHA256))] }

// Add stores a new upload under a name that is free. The caller holds the project's lock.
func (a *Asset) Add(ctx context.Context, db *store.DB, tx *store.Tx, filename string) error {
	all, err := Assets(ctx, tx, a.Build)
	if err != nil {
		return err
	}
	a.Path = freePath(all, a.Kind, filename, a.Ext)
	if a.Kind == "asset" {
		if f, err := FileOf(ctx, tx, a.Build, a.Path); err != nil {
			return err
		} else if f != nil {
			return &Refused{409, "A generated file already uses " + a.Path + ". Ask Kaisen to remove or rename it, then upload again.", "rule"}
		}
	}
	a.Version, a.CreatedAt = 1, store.Now()
	a.UpdatedAt = a.CreatedAt
	a.ID, err = db.Insert(ctx, tx, "INSERT INTO kaisen_assets (build_id, kind, path, name_orig, mime, ext, size, sha256, orig_sha256, width, height, description, version, `data`, created_by, created_at, updated_at) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", a.Build, a.Kind, a.Path, a.Original, a.MIME, a.Ext, a.Size, a.SHA256, a.Received, a.Width, a.Height, a.Description, a.Version, a.Data,
		a.CreatedBy, a.CreatedAt, a.UpdatedAt)
	return err
}

// Replace stores another content for an upload, which keeps its name.
func (a *Asset) Replace(ctx context.Context, tx *store.Tx) error {
	a.Version, a.UpdatedAt = a.Version+1, store.Now()
	_, err := tx.ExecContext(ctx, "UPDATE kaisen_assets SET mime = ?, size = ?, sha256 = ?, orig_sha256 = ?, width = ?, height = ?, `data` = ?, name_orig = ?, description = ?, version = ?, updated_at = ? WHERE id = ?",
		a.MIME, a.Size, a.SHA256, a.Received, a.Width, a.Height, a.Data, a.Original, a.Description, a.Version, a.UpdatedAt, a.ID)
	return err
}

// Delete removes an upload, and the bundles that hold it. The next deploy makes a new one.
func (a *Asset) Delete(ctx context.Context, tx *store.Tx) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM kaisen_assets WHERE id = ?", a.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM kaisen_bundles WHERE build_id = ?", a.Build)
	return err
}

// TakeDown deletes an upload and refuses the same file from now on, whoever sends it.
func (a *Asset) TakeDown(ctx context.Context, db *store.DB, tx *store.Tx, admin int64, reason string) error {
	for _, hash := range slices.Compact([]string{a.SHA256, a.Received}) {
		if blocked, err := IsBlocked(ctx, tx, hash); err != nil {
			return err
		} else if blocked {
			continue
		}
		if _, err := db.Insert(ctx, tx, "INSERT INTO kaisen_upload_blocklist (sha256, reason, added_by, created_at) VALUES (?, ?, ?, ?)", hash, clip(reason, 200, ""), admin, store.Now()); err != nil {
			return err
		}
	}
	return a.Delete(ctx, tx)
}

// IsBlocked reports whether an administrator took this very file down.
func IsBlocked(ctx context.Context, q store.Q, hash string) (bool, error) {
	n, err := store.Count(ctx, q, "SELECT COUNT(*) FROM kaisen_upload_blocklist WHERE sha256 = ?", hash)
	return n > 0, err
}

// Hash is the SHA-256 of a file.
func Hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// --- sizes ---

// Quota is what a build's uploads take, and those of its project and of the person.
type Quota struct{ Files, Images, References, Project, User int64 }

// QuotaOf adds them up. A deleted build's files no longer count.
func QuotaOf(ctx context.Context, q store.Q, b *Build, user int64) (u Quota, err error) {
	const sum = "SELECT COALESCE(SUM(a.size), 0) FROM kaisen_assets a JOIN kaisen_builds b ON b.id = a.build_id WHERE b.deleted_at IS NULL AND "
	get := func(n int, e error) int64 { err = cmp.Or(err, e); return int64(n) }
	u.Files = get(store.Count(ctx, q, "SELECT COUNT(*) FROM kaisen_assets WHERE build_id = ?", b.ID))
	u.Images = get(store.Count(ctx, q, sum+"a.build_id = ? AND a.kind = 'asset'", b.ID))
	u.References = get(store.Count(ctx, q, sum+"a.build_id = ? AND a.kind = 'reference'", b.ID))
	u.Project = get(store.Count(ctx, q, sum+"b.project_id = ?", b.ProjectID))
	u.User = get(store.Count(ctx, q, sum+"a.created_by = ?", user))
	return u, err
}

// View is the quota with its limits.
func (u Quota) View() pyjson.Obj {
	return pyjson.Obj{{K: "count", V: u.Files}, {K: "max_files", V: MaxUploads}, {K: "asset_bytes", V: u.Images}, {K: "asset_limit_bytes", V: MaxImageBytes}, {K: "ref_bytes", V: u.References}, {K: "ref_limit_bytes", V: MaxReferenceBytes},
		{K: "project_bytes", V: u.Project}, {K: "project_limit_bytes", V: maxProjectUploads}, {K: "user_bytes", V: u.User}, {K: "user_limit_bytes", V: maxUserUploads}, {K: "max_upload_bytes", V: MaxUpload}}
}

func platformBytes(ctx context.Context, q store.Q) (int64, error) {
	n, err := store.Count(ctx, q, "SELECT COALESCE(SUM(size), 0) FROM kaisen_assets")
	return int64(n), err
}

// Allow refuses a file of this size when a limit is reached. instead is the upload that it replaces, or nil. The caller holds
// the project's lock.
func (u Quota) Allow(ctx context.Context, q store.Q, kind string, size, user int64, instead *Asset) error {
	all, err := platformBytes(ctx, q)
	if err != nil {
		return err
	}
	return u.allow(all, kind, size, user, instead)
}

func (u Quota) allow(all int64, kind string, size, user int64, instead *Asset) error {
	var old, mine int64
	if instead != nil {
		if old = instead.Size; instead.CreatedBy.Valid && instead.CreatedBy.Int64 == user {
			mine = old
		}
	} else if u.Files >= MaxUploads {
		return &Refused{403, fmt.Sprintf("This build already has %d of %d files, the most allowed. Delete one first.", u.Files, MaxUploads), "quota"}
	}
	if all-old+size > maxPlatformUploads {
		return &Refused{403, "Uploads are full on this platform. Contact the administrator.", "quota"}
	}
	mb := func(n int64) string { return fmt.Sprintf("%.1f", float64(n)/(1<<20)) }
	for _, l := range []struct {
		kind, what, hint string
		used, most       int64
	}{
		{"asset", "This build's images", "Delete one or upload a smaller image.", u.Images - old, MaxImageBytes},
		{"reference", "This build's reference files", "Delete one first.", u.References - old, MaxReferenceBytes},
		{kind, "This project's uploads", "Delete some first.", u.Project - old, maxProjectUploads},
		{kind, "Your uploads", "Delete some first.", u.User - mine, maxUserUploads},
	} {
		if l.kind == kind && l.used+size > l.most {
			return &Refused{403, fmt.Sprintf("%s can use at most %s MB; %s MB are used and this file is %s MB. %s", l.what, mb(l.most), mb(l.used), mb(size), l.hint), "quota"}
		}
	}
	return nil
}

// UploadTotals sums up the uploads of the whole platform.
func UploadTotals(ctx context.Context, q store.Q) (pyjson.Obj, error) {
	size, err := platformBytes(ctx, q)
	if err != nil {
		return nil, err
	}
	files, err := store.Count(ctx, q, "SELECT COUNT(*) FROM kaisen_assets")
	if err != nil {
		return nil, err
	}
	blocked, err := store.Count(ctx, q, "SELECT COUNT(*) FROM kaisen_upload_blocklist")
	percent := Round(100*float64(size)/maxPlatformUploads, 1)
	return pyjson.Obj{{K: "platform_bytes", V: size}, {K: "platform_limit_bytes", V: maxPlatformUploads}, {K: "percent", V: percent}, {K: "warn", V: percent >= warnPercent}, {K: "files", V: files}, {K: "blocklist_entries", V: blocked}}, err
}

// --- what a file is ---

var (
	png  = []byte("\x89PNG\r\n\x1a\n")
	jpeg = []byte("\xff\xd8\xff")

	extensions    = map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/webp": "webp", "image/svg+xml": "svg"}
	referenceExts = []string{"css", "html", "txt", "md"}
)

func webp(b []byte) bool {
	return len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP"
}

// Sniff decides from the content what a file is, "raster", "svg" or "text", and never from what the client says. ext is the
// extension of a text.
func Sniff(b []byte, kind, filename string) (family, ext string, err error) {
	wrong := &Refused{415, "That file type isn't supported for site images. Allowed types: PNG, JPEG, WebP, SVG.", "type"}
	if kind != "asset" {
		wrong.Text = "That file type isn't supported for references. Allowed types: CSS, HTML, plain text (.txt), Markdown (.md)."
	}
	head := slices.Clone(b[:min(4096, len(b))]) // as bytes, not letters: it may be anything
	for i, c := range head {
		if c >= 'A' && c <= 'Z' {
			head[i] = c + 'a' - 'A'
		}
	}
	for len(head) > 0 && strings.IndexByte("\xef\xbb\xbf \t\r\n", head[0]) >= 0 {
		head = head[1:]
	}
	svg := bytes.HasPrefix(head, []byte("<")) && bytes.Contains(head, []byte("<svg"))
	raster := bytes.HasPrefix(b, png) || bytes.HasPrefix(b, jpeg) || webp(b)
	switch {
	case len(b) == 0:
		return "", "", &Refused{415, "That file is empty.", "type"}
	case kind == "asset" && raster:
		return "raster", "", nil
	case kind == "asset" && svg:
		return "svg", "", nil
	case kind == "asset" || raster || svg:
		return "", "", wrong
	}
	if i := strings.LastIndex(filename, "."); i >= 0 {
		ext = lower(filename[i+1:])
	}
	if !slices.Contains(referenceExts, ext) {
		if ext = "txt"; bytes.HasPrefix(head, []byte("<!doctype html")) || bytes.HasPrefix(head, []byte("<html")) {
			ext = "html"
		}
	}
	return "text", ext, nil
}

func control(r rune) bool { return r < ' ' && r != '\t' && r != '\n' && r != '\r' || r == 0x7f }

// PlainText is a text file's content, unless it is too long or no text.
func PlainText(b []byte) (string, error) {
	switch s := string(b); {
	case len(b) > maxReference:
		return "", &Refused{413, fmt.Sprintf("That reference is %.1f KB. A reference can be at most %d KB; shorten it and try again.", float64(len(b))/1024, maxReference>>10), "size"}
	case !utf8.ValidString(s):
		return "", &Refused{422, "That file isn't plain UTF-8 text.", "type"}
	case strings.ContainsFunc(s, control):
		return "", &Refused{422, "That file isn't plain text (it contains control characters). Allowed types: CSS, HTML, plain text, Markdown.", "type"}
	default:
		return s, nil
	}
}

var breaks = regexp.MustCompile(`[\r\n\t]+`)

// CleanDescription is a description as the model may see it: one line, without angle brackets.
func CleanDescription(s string) string {
	s = strings.Map(func(r rune) rune {
		if control(r) || r == '<' || r == '>' {
			return -1
		}
		return r
	}, breaks.ReplaceAllString(s, " "))
	return clip(pyval.Strip(s), MaxDescription, "")
}

// CleanName is the name that a file came with, without characters that can't be seen. It never gets into a path or a header.
func CleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '<' || r == '>' || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Co, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, s)
	return clip(pyval.Strip(s), maxOriginal, "")
}

var (
	suffixRx      = regexp.MustCompile(`\.[A-Za-z0-9]{1,5}$`)
	reservedStems = []string{"uploads", "references", "kaisen", "con", "prn", "aux", "nul"}
)

// stem makes a file name out of the one that somebody chose, or returns another.
func stem(filename, other string) string {
	s := strings.ReplaceAll(pyval.Strip(filename), `\`, "/")
	s = suffixRx.ReplaceAllString(s[strings.LastIndex(s, "/")+1:], "")
	s = strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			return -1
		}
		return r
	}, norm.NFKD.String(norm.NFKC.String(s)))
	s = strings.Trim(slugRx.ReplaceAllString(strings.ToLower(s), "-"), "-")
	s = strings.Trim(s[:min(maxStem, len(s))], "-")
	if s == "" || slices.Contains(reservedStems, s) {
		return other
	}
	return s
}

// freePath is where an upload is stored. A name that is taken gets -2, -3 and so on.
func freePath(all []*Asset, kind, filename, ext string) string {
	folder, base := "uploads/", stem(filename, "image")
	if kind != "asset" {
		folder, base = "references/", stem(filename, "reference")
	}
	for n := 1; ; n++ {
		end := ""
		if n > 1 {
			end = fmt.Sprintf("-%d", n)
		}
		p := folder + base[:min(maxStem-len(end), len(base))] + end + "." + ext
		if !slices.ContainsFunc(all, func(a *Asset) bool { return lower(a.Path) == p }) {
			return p
		}
	}
}
