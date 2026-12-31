package kaisen

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// A project's settings for Kaisen. Port of app/kaisen/settings.py.

const (
	// DefaultModel is what new projects build with, and what "Improve brief" always uses.
	DefaultModel    = "claude-haiku-5-5"
	reviewerModel   = "claude-haiku-5-5"
	defaultEffort   = "medium"
	MaxCap          = 1000.0 // US dollars
	MaxInstructions = 8 << 10
	searchPrice     = 0.01 // US dollars for one web search
	noWeb           = "Web search isn't enabled for this project."
)

var (
	models = []string{"claude-haiku-5-5", "claude-sonnet-5-6", "claude-opus-5-6"}
	// retired models and what replaced them
	successors = map[string]string{"claude-sonnet-5-5": "claude-sonnet-5-6", "claude-opus-5-5": "claude-opus-5-6"}
	efforts    = []string{"low", "medium", "high"}
	webModels  = []string{"claude-opus-5-5", "claude-opus-5-6", "claude-sonnet-5-5", "claude-sonnet-5-6", "claude-haiku-5-5"}
	switches   = []string{"off", "on"}
)

// Settings are a project's settings with its secrets opened. They never leave the server as they are.
type Settings struct {
	Project  *store.Project
	Key      string // for Anthropic
	Token    string // for GitHub
	Model    string
	Effort   string
	Caps     Caps
	Web      bool // as it was saved: the project's own switch can still turn it off
	Domains  []string
	Reviewer string
	// ReviewerModel and Packages belong to the two checks that a finished run goes through.
	ReviewerModel, Packages string
	PlanFirst               bool
	Notes                   Instructions
	UpdatedAt               store.Time
	saved                   bool
}

// Caps are spending limits in US dollars.
type Caps struct{ Run, Day, Build float64 }

// WebOn reports whether runs may search the web.
func (s *Settings) WebOn() bool { return s.Web && s.Project.WebSearch }

// Secrets are the values that nothing may show.
func (s *Settings) Secrets() []string { return []string{s.Key, s.Token} }

func successor(model string) string {
	if next, ok := successors[model]; ok {
		return next
	}
	return model
}

// LoadSettings reads a project's settings, or the defaults when it has none.
func LoadSettings(ctx context.Context, q store.Q, box *fernet.Box, p *store.Project) (*Settings, error) {
	s := &Settings{Project: p, Model: DefaultModel, Effort: defaultEffort, Caps: Caps{2, 8, 30}, Domains: []string{}, Reviewer: "off", ReviewerModel: reviewerModel, Packages: "on"}
	type row struct {
		key, token, reviewer sql.NullString
		domains              JSON
	}
	var r row
	found, err := store.List(ctx, q, func(*row) []any {
		return []any{&r.key, &r.token, &s.Model, &s.Effort, &s.Caps.Run, &s.Caps.Day, &s.Caps.Build, &s.Web, &r.domains, &s.Reviewer, &r.reviewer, &s.Packages, &s.PlanFirst,
			&s.UpdatedAt, &s.Notes.Text, &s.Notes.By, &s.Notes.At}
	}, "SELECT anthropic_key_enc, github_token_enc, model, effort, cap_run, cap_day, cap_build, web_access, web_allowed_domains, reviewer, reviewer_model, package_steward, plan_first, "+
		"updated_at, instructions, instructions_by, instructions_at FROM kaisen_settings WHERE project_id = ?", p.ID)
	if err != nil || len(found) == 0 {
		return s, err
	}
	s.saved = true
	s.Key, s.Token = reveal(box, r.key), reveal(box, r.token)
	s.Model = successor(s.Model)
	if r.reviewer.String != "" {
		s.ReviewerModel = successor(r.reviewer.String)
	}
	list, _ := r.domains.V.([]any)
	for _, d := range list {
		s.Domains = append(s.Domains, Text(d))
	}
	return s, nil
}

// WebNote says in plain words whether runs may read the web.
func (s *Settings) WebNote() string {
	where := "any domain"
	switch {
	case !s.Project.WebSearch:
		return noWeb
	case !s.Web:
		return "Web access is off."
	case !slices.Contains(webModels, s.Model):
		return "Web access is on, but " + s.Model + " does not support the web tools, so Kaisen will run without them."
	case len(s.Domains) > 0:
		where = "limited to " + strings.Join(s.Domains, ", ")
	}
	return "Web access is on (" + where + "). Searches cost about $" + dollars(searchPrice) + " each. " +
		"Builds that have secrets, or a database, bucket or volume, run without the web while the admin setting is on."
}

// SecretView shows that a secret is there, and its end when it is long enough.
func SecretView(v string) pyjson.Obj {
	end := ""
	if r := []rune(v); len(r) >= 8 {
		end = string(r[len(r)-4:])
	}
	return pyjson.Obj{{K: "set", V: v != ""}, {K: "last4", V: end}}
}

// Why a build takes no files.
const (
	UploadsNotAllowed = "File uploads are not enabled for this project yet. Ask a platform administrator."
	UploadsOff        = "File uploads are switched off on this platform at the moment."
)

// Uploads says whether a project's builds take files, and why not.
func Uploads(project, platform bool) pyjson.Obj {
	var why any
	if !project {
		why = UploadsNotAllowed
	} else if !platform {
		why = UploadsOff
	}
	return pyjson.Obj{{K: "uploads_enabled", V: project && platform}, {K: "uploads_project_enabled", V: project}, {K: "uploads_platform_enabled", V: platform}, {K: "uploads_disabled_reason", V: why},
		{K: "uploads_not_enabled_label", V: "Not enabled for this project yet"},
		{K: "uploads_notice", V: "Images you upload as site assets are used as they are in the deployed app (after the re-encode that removes " +
			"metadata) and are public once it is deployed. Reference files are never deployed, but are sent to the AI provider when Kaisen reads them."}}
}

func orNil(s sql.NullString) any {
	if s.Valid {
		return s.String
	}
	return nil
}

// View is what members see. editor is the email of who wrote the instructions, or nil.
func (s *Settings) View(editor any, canEdit, uploads bool) pyjson.Obj {
	var why any
	if !s.Project.WebSearch {
		why = noWeb
	}
	offered := slices.DeleteFunc(slices.Clone(webModels), func(m string) bool { return !slices.Contains(models, m) })
	o := pyjson.Obj{{K: "project_id", V: s.Project.ID}, {K: "anthropic_key", V: SecretView(s.Key)}, {K: "has_anthropic_key", V: s.Key != ""}, {K: "model", V: s.Model}, {K: "effort", V: s.Effort},
		{K: "improve_model", V: DefaultModel}, {K: "models", V: models}, {K: "efforts", V: efforts}, {K: "cap_run", V: s.Caps.Run}, {K: "cap_day", V: s.Caps.Day}, {K: "cap_build", V: s.Caps.Build},
		{K: "github_token", V: SecretView(s.Token)}, {K: "web_access", V: s.WebOn()}, {K: "web_allowed_domains", V: s.Domains}, {K: "web_supported", V: slices.Contains(webModels, s.Model)},
		{K: "web_models", V: offered}, {K: "web_project_enabled", V: s.Project.WebSearch}, {K: "web_disabled_reason", V: why}, {K: "web_note", V: s.WebNote()}, {K: "web_search_usd", V: searchPrice},
		{K: "web_domains_max", V: maxDomains}, {K: "brief_max", V: MaxBrief}, {K: "feedback_max", V: MaxMessage}, {K: "reviewer", V: s.Reviewer}, {K: "reviewer_model", V: s.ReviewerModel},
		{K: "reviewer_modes", V: switches}, {K: "reviewer_default_model", V: reviewerModel}, {K: "package_steward", V: s.Packages}, {K: "package_steward_modes", V: switches},
		{K: "plan_first", V: s.PlanFirst}, {K: "instructions", V: s.Notes.Text.String}, {K: "instructions_max", V: MaxInstructions}, {K: "instructions_updated_at", V: s.Notes.At.JSON()},
		{K: "instructions_updated_by", V: editor}, {K: "can_edit", V: canEdit}}
	o = append(o, Uploads(s.Project.Uploads, uploads)...)
	return append(o, pyjson.KV{K: "updated_at", V: s.UpdatedAt.JSON()})
}

// SettingsChange is what a request says about a project's settings. Fields that weren't sent, or were null and mean nothing
// then, are nil.
type SettingsChange struct {
	Model, Effort                     *string
	Caps                              [3]*float64 // of a run, a day and a build
	Key, Token                        *string
	ClearKey, ClearToken              bool
	Web, PlanFirst                    *bool
	Domains                           []string
	Reviewer, ReviewerModel, Packages *string
	Instructions                      *string
}

// ErrNoWeb refuses to turn web access on in a project that doesn't have it.
var ErrNoWeb = fmt.Errorf("%s", noWeb)

func oneOf(what string, all []string, v string) error {
	if slices.Contains(all, v) {
		return nil
	}
	return refusal(what + strings.Join(all, ", ") + ".")
}

// CheckInstructions trims instructions and refuses ones that are too long.
func CheckInstructions(text string) (string, error) {
	text = clean(text)
	if utf8.RuneCountInString(text) > MaxInstructions {
		return "", refusal(fmt.Sprintf("Keep the instructions under %d characters.", MaxInstructions))
	}
	return text, nil
}

// Cap checks a spending limit.
func Cap(v float64) bool { return v >= 0 && v <= MaxCap }

// Set makes a change, or says in plain words what is wrong with it. Nothing is stored yet.
func (s *Settings) Set(c SettingsChange) error {
	n := *s
	or := func(to *string, from *string) {
		if from != nil {
			*to = *from
		}
	}
	or(&n.Model, c.Model)
	or(&n.Effort, c.Effort)
	or(&n.Reviewer, c.Reviewer)
	or(&n.Packages, c.Packages)
	if err := oneOf("Unknown model. Choose one of: ", models, n.Model); err != nil {
		return err
	}
	if err := oneOf("Unknown effort. Choose one of: ", efforts, n.Effort); err != nil {
		return err
	}
	for i, to := range []*float64{&n.Caps.Run, &n.Caps.Day, &n.Caps.Build} {
		if c.Caps[i] != nil {
			*to = *c.Caps[i]
		}
		if !Cap(*to) {
			return refusal([]string{"cap_run", "cap_day", "cap_build"}[i] + " must be a number between 0 and 1000 (US dollars).")
		}
	}
	if c.Web != nil {
		if n.Web = *c.Web; n.Web && !s.Project.WebSearch {
			return ErrNoWeb
		}
	}
	if c.Domains != nil {
		list, err := Domains(c.Domains)
		if err != nil {
			return err
		}
		n.Domains = list
	}
	if err := oneOf("reviewer must be one of: ", switches, n.Reviewer); err != nil {
		return err
	}
	if err := oneOf("package_steward must be one of: ", switches, n.Packages); err != nil {
		return err
	}
	if c.PlanFirst != nil {
		n.PlanFirst = *c.PlanFirst
	}
	n.UpdatedAt = store.Now()
	if c.Instructions != nil {
		text, err := CheckInstructions(*c.Instructions)
		if err != nil {
			return err
		}
		if text != n.Notes.Text.String {
			n.Notes.Text = sql.NullString{String: text, Valid: text != ""}
			n.Notes.At = n.UpdatedAt
		}
	}
	if c.ReviewerModel != nil && *c.ReviewerModel != "" {
		n.ReviewerModel = *c.ReviewerModel
	}
	if err := oneOf("Unknown reviewer model. Choose one of: ", models, n.ReviewerModel); err != nil {
		return err
	}
	secret := func(to *string, clearIt bool, from *string) {
		if clearIt {
			*to = ""
		} else if from != nil && clean(*from) != "" {
			*to = clean(*from)
		}
	}
	secret(&n.Key, c.ClearKey, c.Key)
	secret(&n.Token, c.ClearToken, c.Token)
	*s = n
	return nil
}

// Save stores the settings. The caller holds the project's lock.
func (s *Settings) Save(ctx context.Context, tx *store.Tx, box *fernet.Box, by int64) error {
	key, err := seal(box, s.Key)
	if err != nil {
		return err
	}
	token, err := seal(box, s.Token)
	if err != nil {
		return err
	}
	list := []any{}
	for _, d := range s.Domains {
		list = append(list, d)
	}
	reviewer := sql.NullString{String: s.ReviewerModel, Valid: s.ReviewerModel != reviewerModel}
	if s.Notes.At.Equal(s.UpdatedAt.Time) && s.Notes.At.Valid {
		s.Notes.By = sql.NullInt64{Int64: by, Valid: true}
	}
	args := []any{key, token, s.Model, s.Effort, s.Caps.Run, s.Caps.Day, s.Caps.Build, s.Web, JSON{list}, s.Reviewer, reviewer, s.Packages, s.PlanFirst, by, s.UpdatedAt,
		s.Notes.Text, s.Notes.By, s.Notes.At, s.Project.ID}
	if s.saved {
		_, err = tx.ExecContext(ctx, "UPDATE kaisen_settings SET anthropic_key_enc = ?, github_token_enc = ?, model = ?, effort = ?, cap_run = ?, cap_day = ?, cap_build = ?, web_access = ?, "+
			"web_allowed_domains = ?, reviewer = ?, reviewer_model = ?, package_steward = ?, plan_first = ?, updated_by = ?, updated_at = ?, instructions = ?, instructions_by = ?, instructions_at = ? "+
			"WHERE project_id = ?", args...)
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO kaisen_settings (anthropic_key_enc, github_token_enc, model, effort, cap_run, cap_day, cap_build, web_access, web_allowed_domains, reviewer, "+
		"reviewer_model, package_steward, plan_first, updated_by, updated_at, instructions, instructions_by, instructions_at, project_id) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", args...)
	return err
}
