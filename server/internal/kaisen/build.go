package kaisen

import (
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

// A build and its rules. Ports of parts of app/kaisen/models.py, settings.py and buildsecrets.py.

// Build is a row of kaisen_builds.
type Build struct {
	ID, ProjectID, CreatedBy int64
	Name, Slug, Brief        string
	AppID                    sql.NullInt64
	Status                   string
	CreatedAt, DeletedAt     store.Time

	Output                   Output
	TestStatus               sql.NullString
	TestedAt                 store.Time
	TestTail                 sql.NullString
	ForkedFrom, ForkedPoint  sql.NullInt64
	PlanFirst, BrowserErrors bool
	UsedWeb                  bool
	Notes                    Instructions

	Laid []string // what the last deployment said about files that the foundation replaced; not stored
}

// Output is where a build's files go when it is done.
type Output struct {
	Mode, Repo, Branch string
	PushDone, OpenPR   bool
	Auth               string // whose token: the project's or the build's own
	Token              sql.NullString
}

// Instructions are what people always want a run to know: for a whole project, or for one build.
type Instructions struct {
	Text sql.NullString
	By   sql.NullInt64
	At   store.Time
}

func (b *Build) fields() []any {
	o, n := &b.Output, &b.Notes
	return []any{&b.ID, &b.ProjectID, &b.CreatedBy, &b.Name, &b.Slug, &b.Brief, &b.AppID, &b.Status, &b.CreatedAt, &b.DeletedAt, &o.Mode, &o.Repo, &o.Branch, &o.PushDone, &o.OpenPR,
		&o.Auth, &o.Token, &b.TestStatus, &b.TestedAt, &b.TestTail, &b.ForkedFrom, &b.ForkedPoint, &b.PlanFirst, &b.BrowserErrors, &b.UsedWeb, &n.Text, &n.By, &n.At}
}

var (
	repoRx   = regexp.MustCompile(`^(?:https?://github\.com/)?([A-Za-z0-9-]{1,39})/([A-Za-z0-9._-]{1,100}?)(?:\.git)?/?$`)
	branchRx = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,100}$`)
	domainRx = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?)+(?::[0-9]{1,5})?(?:/[A-Za-z0-9._~!$&'()*+,;=:@%/-]*)?$`)
	envKey   = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	slugRx   = regexp.MustCompile(`[^a-z0-9]+`)
)

// Repo is "owner/name" for the address of a GitHub repository, or nothing.
func Repo(text string) string {
	m := repoRx.FindStringSubmatch(clean(text))
	if m == nil || m[2] == "." || m[2] == ".." {
		return ""
	}
	return m[1] + "/" + m[2]
}

// Slug is a build's name as a file name.
func Slug(name string) string {
	s := strings.Trim(slugRx.ReplaceAllString(lower(name), "-"), "-")
	if s = s[:min(60, len(s))]; s == "" {
		return "build"
	}
	return s
}

// OutputChange is what a request says about a build's output. Fields that weren't sent are nil.
type OutputChange struct {
	Mode, Repo, Branch, Auth, Token *string
	PushDone, OpenPR                *bool
	ClearToken                      bool
}

// Set checks a change and makes it, or changes nothing and says in plain words why.
func (o *Output) Set(c OutputChange, projectHasToken bool, box *fernet.Box) error {
	n := *o
	or := func(to *string, from *string) {
		if from != nil {
			*to = *from
		}
	}
	or(&n.Mode, c.Mode)
	or(&n.Auth, c.Auth)
	or(&n.Repo, c.Repo)
	or(&n.Branch, c.Branch)
	switch {
	case n.Mode != "download" && n.Mode != "github":
		return refusal("Output must be download or github.")
	case n.Auth != "project" && n.Auth != "build":
		return refusal("Token choice must be project or build.")
	case n.Repo != "" && Repo(n.Repo) == "":
		return refusal("The GitHub repository must look like https://github.com/owner/repo.")
	}
	n.Repo, n.Branch = Repo(n.Repo), clean(n.Branch)
	if b := n.Branch; b != "" && (!branchRx.MatchString(b) || strings.Contains(b, "..") || strings.Contains(b, "//") || strings.HasPrefix(b, "/") || strings.HasPrefix(b, "-") ||
		strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".lock")) {
		return refusal("The branch name has characters GitHub does not allow.")
	}
	token := reveal(box, n.Token)
	if c.ClearToken || n.Auth == "project" {
		token = ""
	}
	if c.Token != nil && clean(*c.Token) != "" {
		if n.Auth != "build" {
			return refusal("A token for this build only can be saved when 'Use a token for this build only' is chosen.")
		}
		token = clean(*c.Token)
	}
	if n.Mode == "github" {
		switch {
		case n.Repo == "":
			return refusal("Pushing to GitHub needs the repository URL.")
		case n.Auth == "project" && !projectHasToken:
			return refusal("This project has no GitHub token yet. A project owner can add one in Kaisen settings, or choose a token for this build only.")
		case n.Auth == "build" && token == "":
			return refusal("Pushing to GitHub needs an access token for this build. Paste one, or use the project's token.")
		}
	}
	if c.PushDone != nil {
		n.PushDone = *c.PushDone
	}
	if c.OpenPR != nil {
		n.OpenPR = *c.OpenPR
	}
	enc, err := seal(box, token)
	if err != nil {
		return err
	}
	n.Token = enc
	*o = n
	return nil
}

// Refusal is a request that breaks a rule, in plain words.
type Refusal string

func (r Refusal) Error() string { return string(r) }

func refusal(s string) error { return Refusal(s) }

// reveal opens a stored secret. One that can't be opened is as good as none.
func reveal(box *fernet.Box, enc sql.NullString) string {
	if enc.String == "" {
		return ""
	}
	s, _ := box.Decrypt(enc.String)
	return s
}

func seal(box *fernet.Box, plain string) (sql.NullString, error) {
	if plain == "" {
		return sql.NullString{}, nil
	}
	s, err := box.Encrypt(plain)
	return sql.NullString{String: s, Valid: true}, err
}

const maxDomains = 20

// Domains checks the sites that the web tools may read: names with an optional path, without http://.
func Domains(list []string) ([]string, error) {
	out := []string{}
	for _, raw := range list {
		d := strings.TrimRight(lower(clean(raw)), "/")
		if d == "" {
			continue
		}
		if strings.Contains(d, "://") || len([]rune(d)) > 300 || !domainRx.MatchString(d) {
			return nil, refusal("'" + clip(clean(raw), 60, "") + "' is not a domain. Use names like docs.example.com, without http://.")
		}
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	if len(out) > maxDomains {
		return nil, refusal(fmt.Sprintf("At most %d allowed domains.", maxDomains))
	}
	return out, nil
}

const (
	// MaxSecrets is how many secrets a build can have, MaxSecretValue how long each can be.
	MaxSecrets     = 20
	MaxSecretValue = 4000
	maxSecretName  = 64
)

var reservedNames = []string{"DATABASE_URL", "PORT", "PATH", "HOME", "HOSTNAME", "LD_PRELOAD", "LD_LIBRARY_PATH", "PYTHONPATH", "NODE_OPTIONS",
	"S3_ENDPOINT", "S3_REGION", "S3_BUCKET", "S3_ACCESS_KEY", "S3_SECRET_KEY"}

// CheckSecret checks the name and the value of a build's secret.
func CheckSecret(name, value string) error {
	n := len([]rune(value))
	switch {
	case len([]rune(name)) > maxSecretName || !envKey.MatchString(name):
		return refusal(fmt.Sprintf("%s isn't a valid name. Use UPPER_SNAKE_CASE (capital letters, digits, underscores, "+
			"not starting with a digit), at most %d characters.", pyval.Repr(clip(name, 40, "")), maxSecretName))
	case strings.HasPrefix(name, "KAISEN_") || strings.HasPrefix(name, "DB_") || slices.Contains(reservedNames, name):
		return refusal(name + " is set by the platform for previews (names starting with KAISEN_, DB_ and a few others are reserved). Pick another name.")
	case n < leastMask:
		return refusal(fmt.Sprintf("A secret value needs at least %d characters, so it can be hidden reliably in logs. For short settings, use a longer value or put it in the code.", leastMask))
	case n > MaxSecretValue:
		return refusal(fmt.Sprintf("A secret value can be at most %d characters.", MaxSecretValue))
	case strings.Contains(value, "${{"):
		return refusal("A secret value can't contain '${{'.")
	}
	return nil
}

func dollars(f float64) string { return fmt.Sprintf("%.2f", f) }
