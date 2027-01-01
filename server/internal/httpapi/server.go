// Package httpapi is the platform's HTTP API: the request pipeline, the guards and the routes. Port of app/main.py,
// app/dependencies.py and app/routers/. docs/design/go-rewrite.md lists what is ported and what isn't.
package httpapi

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/backup"
	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/domains"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/metrics"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/ratelimit"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Server answers the API.
type Server struct {
	cfg       *config.Config
	db        *store.DB
	set       *settings.Settings
	limit     *ratelimit.Limiter
	static    *os.Root // the built frontend; nil when it hasn't been built
	rules     *resources.Rules
	secrets   *fernet.Box
	dns       domains.Lookup
	work      *reconciler.Reconciler // its clients too: registry, database servers, object store
	backups   *backup.Engine
	cluster   Cluster
	images    *kaisen.Images
	github    kaisen.GitHub
	model     kaisen.Model
	later     func(job func())
	logs      *logReader
	links     linkLimit
	looked    looks
	dummyHash string // compared against when a login names no account, so timing doesn't reveal which emails exist

	// Docs is the folder of the guides that the web app shows. Without it they are missing.
	Docs *os.Root

	requests metrics.Requests
	packs    packCache

	mu        sync.Mutex
	suspended map[string]hostState
}

// Outside are the services that only requests ask. The reconciler has the others.
type Outside struct {
	Cluster Cluster
	Images  kaisen.ImageService
	GitHub  kaisen.GitHub
	Model   kaisen.Model
	// Later runs what a request leaves behind when it has answered: go, but tests can wait for it.
	Later func(job func())
}

// New builds the server. It works with the services that the reconciler has, whether or not that is started. static may be nil.
func New(cfg *config.Config, db *store.DB, static *os.Root, work *reconciler.Reconciler, out Outside) (*Server, error) {
	h, err := security.HashPassword("not-a-real-account-password")
	if err != nil {
		return nil, err
	}
	box, err := fernet.New(cfg.FernetKey, cfg.FernetOld...)
	if err != nil {
		return nil, err
	}
	set := work.Settings()
	return &Server{cfg: cfg, db: db, set: set, limit: ratelimit.New(db, cfg), static: static, rules: &resources.Rules{Config: cfg, Settings: set},
		secrets: box, dns: domains.DNS{Resolver: &net.Resolver{PreferGo: true}}, work: work, backups: work.Backups, cluster: out.Cluster, images: &kaisen.Images{Service: out.Images}, github: out.GitHub, model: out.Model, later: out.Later, logs: newLogReader(), dummyHash: h, suspended: map[string]hostState{}}, nil
}

// request is one API call on its way through a guard into a handler.
type request struct {
	*http.Request
	header   http.Header // response headers
	body     any         // parsed JSON
	sent     bool        // there was a body
	blank    bool        // the body was only whitespace
	long     bool        // it was longer than what anybody may send
	turn     bool        // it holds one of the places in longBodies
	params   map[string]string
	user     *store.User
	viaKey   bool // authenticated by an API key, not a web login
	keyID    int64
	scope    string // "full" or "read"
	disabled bool   // the bearer is a key an admin disabled
	movedToo bool   // the route also changes a build that has moved out of Kaisen
}

// response is a handler's answer: a JSON value, or no body when the status has none.
type response struct {
	status int
	value  any
	raw    []byte                // already encoded JSON, used instead of value
	file   []byte                // a download; the handler has set the headers
	stream func(io.Writer) error // writes a long body in pieces; the handler has set the headers
}

// Error is an HTTPException: {"detail": ...} with a status.
type Error struct {
	Status int
	Detail string
	List   []pyjson.Obj // sent as the detail instead, when set
	Header map[string]string
}

func (e *Error) Error() string { return e.Detail }

// noContent is a 204 labeled as JSON, the way FastAPI builds one from a handler that returns nothing.
func (r *request) noContent() (*response, error) {
	r.header.Set("Content-Type", "application/json")
	return &response{status: 204}, nil
}

func fail(status int, detail string) error { return &Error{Status: status, Detail: detail} }

type route struct {
	method, path string
	guard        guard
	json         bool // has a JSON body
	handle       func(*Server, *request) (*response, error)
}

// routes is the ported part of the route table. TestRoutesMatchReference checks every entry and guard against the
// Python server's own table, so a route the reference doesn't have can't be added here.
var routes = []route{
	{"POST", "/auth/register", public, true, (*Server).register},
	{"POST", "/auth/login", public, true, (*Server).login},
	{"POST", "/auth/logout", public, false, (*Server).logout},
	{"GET", "/auth/me", currentUser, false, (*Server).me},
	{"PATCH", "/auth/me", currentUser, true, (*Server).updateMe},
	{"POST", "/auth/change-password", currentUser, true, (*Server).changePassword},
	{"POST", "/api/keys", sessionAuth, true, (*Server).createKey},
	{"GET", "/api/keys", activeUser, false, (*Server).listKeys},
	{"DELETE", "/api/keys/{key_id}", sessionAuth, false, (*Server).revokeKey},
	{"POST", "/projects", activeUser, true, (*Server).createProject},
	{"GET", "/projects", activeUser, false, (*Server).listProjects},
	{"GET", "/projects/{project_id}", activeUser, false, (*Server).getProject},
	{"PATCH", "/projects/{project_id}", activeUser, true, (*Server).renameProject},
	{"DELETE", "/projects/{project_id}", activeUser, false, (*Server).deleteProject},
	{"GET", "/projects/{project_id}/members", activeUser, false, (*Server).listMembers},
	{"PATCH", "/projects/{project_id}/members/{user_id}", sessionUser, true, (*Server).changeRole},
	{"DELETE", "/projects/{project_id}/members/{user_id}", sessionUser, false, (*Server).removeMember},
	{"POST", "/projects/{project_id}/leave", sessionUser, false, (*Server).leaveProject},
	{"POST", "/projects/{project_id}/invites", sessionUser, true, (*Server).createInvite},
	{"GET", "/projects/{project_id}/invites", activeUser, false, (*Server).listInvites},
	{"DELETE", "/projects/{project_id}/invites/{invite_id}", sessionUser, false, (*Server).revokeInvite},
	{"POST", "/invites/{token}/accept", sessionUser, false, (*Server).acceptInvite},
	{"GET", "/bootstrap", currentUser, false, (*Server).bootstrap},
	{"GET", "/api/banner", public, false, (*Server).getBanner},
	{"GET", "/admin/users", adminSession, false, (*Server).listUsers},
	{"DELETE", "/admin/users/{user_id}", adminAction, false, onUser((*Server).deleteUser)},
	{"PATCH", "/admin/users/{user_id}", adminAction, true, (*Server).patchUser},
	{"POST", "/admin/users/{user_id}/approve", adminAction, false, onUser((*Server).approveUser)},
	{"POST", "/admin/users/{user_id}/reject", adminAction, false, onUser((*Server).rejectUser)},
	{"POST", "/admin/users/{user_id}/suspend", adminStop, true, (*Server).suspendUser},
	{"POST", "/admin/users/{user_id}/unsuspend", adminAction, false, onUser((*Server).unsuspendUser)},
	{"POST", "/admin/users/{user_id}/suspend-all", adminStop, true, (*Server).suspendAll},
	{"POST", "/admin/users/{user_id}/restore-all", adminAction, false, onUser((*Server).restoreAll)},
	{"POST", "/admin/users/{user_id}/promote", adminAction, false, onUser((*Server).promoteUser)},
	{"POST", "/admin/users/{user_id}/demote", adminAction, false, onUser((*Server).demoteUser)},
	{"POST", "/admin/users/{user_id}/reset-password", adminAction, false, onUser((*Server).resetPassword)},
	{"GET", "/admin/users/{user_id}/api-keys", platformAdmin, false, onUser((*Server).listUserKeys)},
	{"DELETE", "/admin/users/{user_id}/api-keys/{key_id}", platformAdmin, false, (*Server).revokeUserKey},
	{"POST", "/admin/users/{user_id}/api-keys/{key_id}/disable", adminStop, true, (*Server).disableUserKey},
	{"POST", "/admin/users/{user_id}/api-keys/{key_id}/enable", adminAction, false, (*Server).enableUserKey},
	{"GET", "/admin/projects", adminSession, false, (*Server).adminListProjects},
	{"PATCH", "/admin/projects/{project_id}", adminAction, true, (*Server).patchProject},
	{"GET", "/admin/projects/{project_id}/features", platformAdmin, false, (*Server).getFeatures},
	{"PUT", "/admin/projects/{project_id}/features", adminAction, true, (*Server).putFeatures},
	{"POST", "/admin/projects/{project_id}/suspend", adminStop, true, (*Server).suspendProject},
	{"POST", "/admin/projects/{project_id}/unsuspend", adminAction, false, (*Server).unsuspendProject},
	{"GET", "/admin/suspensions", adminSession, false, (*Server).listSuspensions},
	{"GET", "/admin/audit", adminSession, false, (*Server).listAudit},
	{"GET", "/admin/audit/export", adminSession, false, (*Server).exportAudit},
	{"GET", "/admin/security-alerts", adminSession, false, (*Server).listAlerts},
	{"GET", "/admin/security-alerts/summary", adminSession, false, (*Server).countAlerts},
	{"POST", "/admin/security-alerts/{alert_id}/acknowledge", adminAction, false, (*Server).ackAlert},
	{"GET", "/admin/abuse/summary", adminSession, false, (*Server).abuseSummary},
	{"GET", "/admin/abuse/apps", adminSession, false, (*Server).abuseApps},
	{"GET", "/admin/abuse/apps/{app_id}", adminSession, false, (*Server).abuseApp},
	{"POST", "/admin/abuse/apps/{app_id}/acknowledge-all", adminAction, false, (*Server).ackApp},
	{"GET", "/admin/db-servers", platformAdmin, false, (*Server).listServers},
	{"POST", "/admin/db-servers", adminAction, true, (*Server).addServer},
	{"PATCH", "/admin/db-servers/{server_id}", adminAction, true, (*Server).changeServer},
	{"DELETE", "/admin/db-servers/{server_id}", adminAction, false, (*Server).deleteServer},
	{"GET", "/admin/health", platformAdmin, false, (*Server).health},
	{"GET", "/admin/health/backups", platformAdmin, false, (*Server).backupHealth},
	{"POST", "/admin/health/backups/platform-db/run", adminSession, false, (*Server).backUpPlatform},
	{"GET", "/admin/advice", platformAdmin, false, (*Server).allAdvice},
	{"GET", "/admin/backups", platformAdmin, false, (*Server).backupsOverview},
	{"POST", "/admin/backups/{run_id}/restore", platformAdmin, true, (*Server).restoreInto},
	{"POST", "/admin/platform-backups/{run_id}/download", adminSession, true, (*Server).exportPlatform},
	{"GET", "/admin/platform-backups/exports/{export_id}", adminSession, false, (*Server).getPlatformExport},
	{"GET", "/admin/health/logs/pods", adminSession, false, (*Server).platformPods},
	{"GET", "/admin/health/logs", adminSession, false, (*Server).platformLogs},
	{"GET", "/admin/health/logs/download", adminSession, false, (*Server).downloadPlatformLogs},
	{"GET", "/admin/banner", platformAdmin, false, (*Server).getBanner},
	{"PUT", "/admin/banner", adminAction, true, (*Server).putBanner},
	{"GET", "/admin/settings", adminSession, false, (*Server).getSettings},
	{"PUT", "/admin/settings", adminAction, true, (*Server).putSettings},
	{"POST", "/apps", activeUser, true, (*Server).createApp},
	{"GET", "/apps/{app_id}", activeUser, false, onApp((*Server).getApp)},
	{"PATCH", "/apps/{app_id}", activeUser, true, (*Server).updateApp},
	{"GET", "/apps", activeUser, false, (*Server).listApps},
	{"DELETE", "/apps/{app_id}", activeUser, false, onApp((*Server).deleteApp)},
	{"POST", "/apps/spec", activeUser, true, (*Server).deploySpec},
	{"POST", "/apps/{app_id}/move", activeUser, true, (*Server).moveApp},
	{"PUT", "/apps/{app_id}/domain", activeUser, true, (*Server).setDomain},
	{"POST", "/apps/{app_id}/domain/verify", activeUser, false, (*Server).verifyDomain},
	{"DELETE", "/apps/{app_id}/domain", activeUser, false, (*Server).clearDomain},
	{"POST", "/apps/{app_id}/rotate-credentials", activeUser, true, (*Server).rotate},
	{"GET", "/apps/{app_id}/logs", activeUser, false, (*Server).appLogs},
	{"GET", "/apps/{app_id}/pods/{pod}/events", activeUser, false, (*Server).podEvents},
	{"GET", "/apps/{app_id}/metrics-history", activeUser, false, onManaged((*Server).metricsHistory)},
	{"GET", "/apps/{app_id}/events", activeUser, false, onManaged((*Server).appEvents)},
	{"POST", "/apps/{app_id}/alerts/{kind}/dismiss", activeUser, false, (*Server).dismissAlert},
	{"POST", "/apps/{app_id}/events/{event_id}/dismiss", activeUser, false, dismissEvent(true)},
	{"DELETE", "/apps/{app_id}/events/{event_id}/dismiss", activeUser, false, dismissEvent(false)},
	{"POST", "/apps/{app_id}/restart", activeUser, false, onManaged((*Server).restartApp)},
	{"POST", "/apps/{app_id}/check-image", activeUser, false, onManaged((*Server).checkForImage)},
	{"GET", "/apps/{app_id}/moved", activeUser, false, onManaged((*Server).movedApp)},
	{"GET", "/apps/{app_id}/registry-logins", activeUser, false, onApp((*Server).listLogins)},
	{"PUT", "/apps/{app_id}/registry-login", activeUser, true, (*Server).putLogin},
	{"DELETE", "/apps/{app_id}/registry-logins/{host}", activeUser, false, onApp((*Server).deleteLogin)},
	{"GET", "/apps/{app_id}/image-history", activeUser, false, onManaged((*Server).imageHistory)},
	{"POST", "/apps/{app_id}/rollback", activeUser, true, (*Server).rollback},
	{"POST", "/apps/{app_id}/storage/presign", activeUser, true, (*Server).fileLink},
	{"GET", "/apps/{app_id}/storage/usage", activeUser, false, onManaged((*Server).storageUsage)},
	{"POST", "/apps/{app_id}/storage/delete", activeUser, true, (*Server).deleteFiles},
	{"GET", "/apps/{app_id}/database/usage", activeUser, false, onManaged((*Server).databaseUsage)},
	{"GET", "/apps/{app_id}/wiring", activeUser, false, onManaged((*Server).appWiring)},
	{"GET", "/apps/{app_id}/backups", activeUser, false, onManaged((*Server).appBackups)},
	{"POST", "/apps/{app_id}/backups", activeUser, true, (*Server).backUp},
	{"PATCH", "/apps/{app_id}/backups", activeUser, true, (*Server).configureBackups},
	{"POST", "/apps/{app_id}/backups/{run_id}/restore", activeUser, true, (*Server).restoreBackup},
	{"POST", "/apps/{app_id}/backups/{run_id}/download", activeUser, false, (*Server).exportBackup},
	{"GET", "/apps/{app_id}/backups/exports", activeUser, false, onManaged((*Server).listExports)},
	{"GET", "/apps/{app_id}/backups/exports/{export_id}", activeUser, false, (*Server).getExport},
	{"DELETE", "/apps/{app_id}/backups/{run_id}", activeUser, false, (*Server).deleteBackup},
	{"POST", "/apps/{app_id}/backups/sets/{set_id}/download", activeUser, false, (*Server).exportSet},
	{"DELETE", "/apps/{app_id}/backups/sets/{set_id}", activeUser, false, (*Server).deleteSet},
	{"GET", "/apps/{app_id}/advice", activeUser, false, onManaged((*Server).appAdvice)},
	{"GET", "/apps/{app_id}/jobs", activeUser, false, (*Server).listJobs},
	{"POST", "/apps/{app_id}/jobs", activeUser, true, (*Server).createJob},
	{"GET", "/apps/{app_id}/jobs/{job_id}", activeUser, false, onJob(false, (*Server).getJob)},
	{"PATCH", "/apps/{app_id}/jobs/{job_id}", activeUser, true, (*Server).changeJob},
	{"DELETE", "/apps/{app_id}/jobs/{job_id}", activeUser, false, onJob(true, (*Server).deleteJob)},
	{"GET", "/apps/{app_id}/jobs/{job_id}/logs", activeUser, false, (*Server).jobLogs},
	{"POST", "/apps/{app_id}/runs", activeUser, true, (*Server).createRun},
	{"GET", "/apps/{app_id}/runs", activeUser, false, (*Server).listRuns},
	{"GET", "/apps/{app_id}/runs/{run_id}", activeUser, false, (*Server).getRun},
	{"GET", "/apps/{app_id}/runs/{run_id}/logs", activeUser, false, (*Server).runLogs},
	{"POST", "/apps/{app_id}/sleep", activeUser, false, onApp((*Server).sleepApp)},
	{"POST", "/apps/{app_id}/wake", activeUser, false, onApp((*Server).wakeApp)},
	{"GET", "/apps/{app_id}/notifications", activeUser, false, onManaged((*Server).listChannels)},
	{"POST", "/apps/{app_id}/notifications", activeUser, true, (*Server).createChannel},
	{"PATCH", "/apps/{app_id}/notifications/{channel_id}", activeUser, true, (*Server).updateChannel},
	{"DELETE", "/apps/{app_id}/notifications/{channel_id}", activeUser, false, onChannel(false, (*Server).deleteChannel)},
	{"POST", "/apps/{app_id}/notifications/{channel_id}/test", activeUser, false, onChannel(true, (*Server).testChannel)},
	{"GET", "/apps/{app_id}/deploy-hook", activeUser, false, (*Server).getHook},
	{"POST", "/apps/{app_id}/deploy-hook", sessionAuth, false, onApp((*Server).createHook)},
	{"DELETE", "/apps/{app_id}/deploy-hook", sessionAuth, false, onApp((*Server).revokeHook)},
	{"POST", "/hooks/deploy/{token}", public, true, (*Server).hookByPath},
	{"POST", "/hooks/deploy", public, true, (*Server).hookByHeader},
	{"GET", "/templates", activeUser, false, (*Server).listTemplates},
	{"GET", "/admin/apps", platformAdmin, false, (*Server).adminListApps},
	{"DELETE", "/admin/apps/{app_id}", adminAction, false, onAnyApp((*Server).adminDeleteApp)},
	{"POST", "/admin/apps/{app_id}/suspend", adminStop, true, (*Server).suspendApp},
	{"POST", "/admin/apps/{app_id}/unsuspend", adminAction, false, onAnyApp((*Server).unsuspendApp)},
	{"PUT", "/admin/apps/{app_id}/platform-host", adminAction, true, (*Server).setPlatformHost},
	{"DELETE", "/admin/apps/{app_id}/platform-host", adminAction, false, onAnyApp((*Server).clearPlatformHost)},
	{"PUT", "/admin/apps/{app_id}/backups", platformAdmin, true, (*Server).limitBackups},
	{"GET", "/admin/apps/{app_id}/backups", platformAdmin, false, (*Server).adminBackups},
	{"GET", "/admin/apps/{app_id}/backup-sets", adminSession, false, (*Server).adminSets},
	{"POST", "/admin/apps/{app_id}/backup-sets/{set_id}/download", adminSession, false, (*Server).adminExportSet},
	{"GET", "/admin/apps/{app_id}/backup-exports/{export_id}", adminSession, false, (*Server).adminGetExport},
	{"PUT", "/admin/apps/{app_id}/replicas", adminAction, true, (*Server).setReplicas},
	{"PATCH", "/admin/apps/{app_id}/resources", adminAction, true, (*Server).patchResources},
	{"POST", "/root/admin-reset", rootKey, false, (*Server).adminReset},
	{"GET", "/healthz", public, false, func(*Server, *request) (*response, error) {
		return &response{status: 200, value: pyjson.Obj{{K: "status", V: "ok"}}}, nil
	}},
	{"GET", "/projects/{project_id}/kaisen", kaisenUser, false, (*Server).kaisenSettings},
	{"PUT", "/projects/{project_id}/kaisen", kaisenUser, true, (*Server).putKaisenSettings},
	{"GET", "/projects/{project_id}/kaisen/members", kaisenUser, false, (*Server).kaisenMembers},
	{"PUT", "/projects/{project_id}/kaisen/members/{user_id}", kaisenUser, true, (*Server).putKaisenMember},
	{"GET", "/projects/{project_id}/kaisen/spend", kaisenUser, false, (*Server).projectSpend},
	{"GET", "/kaisen/spend", kaisenUser, false, (*Server).kaisenSpend},
	{"GET", "/kaisen/builds", kaisenUser, false, (*Server).listBuilds},
	{"POST", "/kaisen/builds", kaisenUser, true, (*Server).createBuild},
	{"GET", "/kaisen/builds/{build_id}", kaisenUser, false, onBuild((*Server).getBuild)},
	{"DELETE", "/kaisen/builds/{build_id}", kaisenUser, false, movedToo((*Server).deleteBuild)},
	{"POST", "/kaisen/builds/{build_id}/run", kaisenUser, false, onBuild((*Server).runBuild)},
	{"POST", "/kaisen/builds/{build_id}/check", kaisenUser, false, movedToo(onBuild((*Server).checkBuild))},
	{"POST", "/kaisen/builds/{build_id}/move-out", kaisenUser, false, onBuild((*Server).moveOut)},
	{"POST", "/kaisen/builds/{build_id}/return", kaisenUser, false, movedToo(onBuild((*Server).returnBuild))},
	{"POST", "/kaisen/builds/{build_id}/runs/{run_id}/interrupt", kaisenUser, false, (*Server).interruptRun},
	{"POST", "/kaisen/builds/{build_id}/runs/{run_id}/stop", kaisenUser, false, (*Server).stopRun},
	{"GET", "/kaisen/builds/{build_id}/runs/{run_id}/diff", kaisenUser, false, (*Server).runDiff},
	{"POST", "/kaisen/builds/{build_id}/fork", kaisenUser, true, movedToo((*Server).forkBuild)},
	{"POST", "/kaisen/builds/{build_id}/feedback", kaisenUser, true, (*Server).giveFeedback},
	{"POST", "/kaisen/builds/{build_id}/inbox/{item_id}/answer", kaisenUser, true, (*Server).answerQuestion},
	{"POST", "/kaisen/builds/{build_id}/inbox/{item_id}/dismiss", kaisenUser, false, (*Server).dismissItem},
	{"GET", "/kaisen/builds/{build_id}/files/{path:path}", kaisenUser, false, onBuild((*Server).buildFile)},
	{"GET", "/kaisen/builds/{build_id}/snapshots", kaisenUser, false, onBuild((*Server).listSnapshots)},
	{"GET", "/kaisen/builds/{build_id}/snapshots/{snapshot_id}/diff", kaisenUser, false, (*Server).snapshotDiff},
	{"POST", "/kaisen/builds/{build_id}/snapshots/{snapshot_id}/restore", kaisenUser, false, (*Server).restoreSnapshot},
	{"GET", "/kaisen/builds/{build_id}/download", kaisenUser, false, onBuild((*Server).downloadBuild)},
	{"PUT", "/kaisen/builds/{build_id}/instructions", kaisenUser, true, (*Server).putInstructions},
	{"GET", "/kaisen/builds/{build_id}/secrets", kaisenUser, false, onBuild((*Server).listBuildSecrets)},
	{"PUT", "/kaisen/builds/{build_id}/secrets/{name}", kaisenUser, true, (*Server).putBuildSecret},
	{"DELETE", "/kaisen/builds/{build_id}/secrets/{name}", kaisenUser, false, onBuild((*Server).deleteBuildSecret)},
	{"GET", "/kaisen/builds/{build_id}/foundation-admin", kaisenUser, false, onBuild((*Server).foundationAdmin)},
	{"GET", "/kaisen/builds/{build_id}/output", kaisenUser, false, onBuild((*Server).getOutput)},
	{"PUT", "/kaisen/builds/{build_id}/output", kaisenUser, true, (*Server).putOutput},
	{"GET", "/kaisen/builds/{build_id}/browser-errors", kaisenUser, false, onBuild((*Server).getBrowserErrors)},
	{"PUT", "/kaisen/builds/{build_id}/browser-errors", kaisenUser, true, (*Server).putBrowserErrors},
	{"POST", "/projects/{project_id}/kaisen/test/{what}", kaisenUser, false, (*Server).testKaisen},
	{"POST", "/kaisen/improve-brief", kaisenUser, true, (*Server).improveBrief},
	{"POST", "/kaisen/builds/{build_id}/deploy", kaisenUser, false, onBuild((*Server).startDeploy)},
	{"POST", "/kaisen/builds/{build_id}/output/test", kaisenUser, false, onBuild((*Server).testOutput)},
	{"POST", "/kaisen/builds/{build_id}/push", kaisenUser, false, onBuild((*Server).pushBuild)},
	{"GET", "/kaisen/builds/{build_id}/push/{push_id}", kaisenUser, false, (*Server).getPush},
	{"GET", "/kaisen/builds/{build_id}/uploads", kaisenUser, false, onBuild((*Server).listUploads)},
	{"POST", "/kaisen/builds/{build_id}/uploads", kaisenUser, false, (*Server).createUpload},
	{"PUT", "/kaisen/builds/{build_id}/uploads/{upload_id}", kaisenUser, false, (*Server).replaceUpload},
	{"PATCH", "/kaisen/builds/{build_id}/uploads/{upload_id}", kaisenUser, true, (*Server).describeUpload},
	{"DELETE", "/kaisen/builds/{build_id}/uploads/{upload_id}", kaisenUser, false, (*Server).deleteUpload},
	{"GET", "/kaisen/builds/{build_id}/uploads/{upload_id}/content", kaisenUser, false, (*Server).uploadContent},
	{"GET", "/admin/projects/{project_id}/kaisen-uploads", platformAdmin, false, (*Server).getUploadSwitch},
	{"PUT", "/admin/projects/{project_id}/kaisen-uploads", adminAction, true, (*Server).putUploadSwitch},
	{"GET", "/admin/kaisen/uploads", adminSession, false, (*Server).findUploads},
	{"GET", "/admin/kaisen/uploads/summary", platformAdmin, false, (*Server).uploadTotals},
	{"DELETE", "/admin/kaisen/builds/{build_id}/uploads/{upload_id}", platformAdmin, false, (*Server).takeDownUpload},
	{"GET", "/kaisen/bundles/{token}.tar.gz", kaisenOpen, false, (*Server).bundle},
	{"GET", "/metrics", public, false, (*Server).metrics},
	{"GET", "/docs-content/{key}", public, false, (*Server).guide},
	{"GET", "/admin/docs/admin-guide", platformAdmin, false, (*Server).adminGuide},
	{"GET", "/openapi.json", public, false, (*Server).openAPIFile},
	{"GET", "/docs", public, false, apiPage(swaggerPage)},
	{"GET", "/redoc", public, false, apiPage(redocPage)},
	{"GET", "/.well-known/security.txt", public, false, (*Server).securityTxt},
}

// match compares a path with a pattern. {x} is one segment, perhaps with something fixed after it, and {x:path} is the rest.
func match(pattern, path string) (map[string]string, bool) {
	params := map[string]string{}
	for {
		p, prest, pmore := strings.Cut(pattern, "/")
		if name, ok := strings.CutSuffix(p, ":path}"); ok {
			params[name[1:]] = path
			return params, true
		}
		s, srest, smore := strings.Cut(path, "/")
		if pmore != smore {
			return nil, false
		}
		if strings.HasPrefix(p, "{") {
			name, end, _ := strings.Cut(p[1:], "}")
			v, ok := strings.CutSuffix(s, end)
			if !ok || v == "" {
				return nil, false
			}
			params[name] = v
		} else if p != s {
			return nil, false
		}
		if !pmore {
			return params, true
		}
		pattern, path = prest, srest
	}
}

const (
	everything = "/{full_path:path}" // the catch-all
	reads      = "GET, HEAD"         // a route for GET answers HEAD too, without the body
)

// dispatch finds the route like Starlette: the first path match with the right method wins; a path that matches only
// with another method is a 405; the SPA catch-all takes the other GETs and HEADs.
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	allow := ""
	for i := range routes {
		rt := &routes[i]
		params, ok := match(rt.path, r.URL.Path)
		if !ok {
			continue
		}
		if rt.method == r.Method || rt.method == http.MethodGet && r.Method == http.MethodHead {
			taken(w, rt.path)
			s.serve(w, r, rt, params)
			return
		}
		if allow == "" {
			if allow = rt.method; allow == http.MethodGet {
				allow = reads
			}
			taken(w, rt.path)
		}
	}
	if s.static != nil && strings.HasPrefix(r.URL.Path, "/static/") {
		s.serveStatic(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if allow == "" {
			allow = reads
			taken(w, everything)
		}
		s.writeError(w, &Error{Status: 405, Detail: "Method Not Allowed", Header: map[string]string{"Allow": allow}})
		return
	}
	taken(w, everything)
	s.fallback(w, r)
}

// serve runs one route in FastAPI's order: parse the JSON, then the guard, then the handler (which validates fields).
func (s *Server) serve(w http.ResponseWriter, r *http.Request, rt *route, params map[string]string) {
	req := &request{Request: r, header: w.Header(), params: params}
	defer func() {
		if req.turn {
			<-longBodies
		}
	}()
	refuse := func(err error) {
		var ve pyval.Errors
		if req.long && errors.As(err, &ve) { // an answer doesn't repeat a long body
			for i := range ve {
				ve[i].Input = nil
			}
		}
		s.writeError(w, err)
	}
	allowed := func() error { return s.authorize(req, rt.guard) }
	if rt.json {
		allowed = sync.OnceValue(allowed)
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyTime))
		err := req.readJSON(rt.guard, allowed)
		if err != nil {
			refuse(err)
			return
		}
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	}
	if err := allowed(); err != nil {
		s.writeError(w, err)
		return
	}
	resp, err := rt.handle(s, req)
	if err != nil {
		refuse(err)
		return
	}
	s.write(w, resp)
}

const (
	tooLong  = "The request is too large."
	openBody = 64 << 10 // bytes that anybody may send
	mostBody = 4 << 20  // and somebody who may use the route
	bodyTime = 30 * time.Second
)

// longBodies has a place for each long body that may be worked on at the same time. What is read from one takes up to 25 times
// its size, so a few more would use up the pod's memory. The others wait before they are read.
var longBodies = make(chan struct{}, 2)

// readJSON reads the body. A long one has to wait until allowed has said yes (K258).
func (r *request) readJSON(g guard, allowed func() error) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, openBody+1))
	if len(data) > openBody && err == nil {
		r.long = true
		// An account can use the routes under /auth before anybody approved it, and none of them needs a long body.
		if g == public || g == kaisenOpen || g == rootKey || strings.HasPrefix(r.URL.Path, "/auth/") {
			return fail(413, tooLong)
		}
		if err := allowed(); err != nil {
			return err
		}
		if r.ContentLength > mostBody {
			return fail(413, tooLong)
		}
		// The body has to arrive within bodyTime, so this is how long the wait can be.
		late := time.NewTimer(bodyTime)
		defer late.Stop()
		select {
		case longBodies <- struct{}{}:
			r.turn = true
		case <-late.C:
			return fail(503, "The platform is busy. Try again in a moment.")
		case <-r.Context().Done():
			return r.Context().Err()
		}
		var rest []byte
		rest, err = io.ReadAll(io.LimitReader(r.Body, mostBody-openBody))
		if data = append(data, rest...); len(data) > mostBody {
			return fail(413, tooLong)
		}
	}
	if err != nil {
		return fail(400, "There was an error parsing the body")
	}
	if len(data) == 0 {
		return nil
	}
	r.sent, r.blank = true, len(bytes.TrimSpace(data)) == 0
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	media = strings.ToLower(strings.TrimSpace(media))
	if media != "application/json" && !(strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json")) {
		r.body = string(data) // not declared as JSON: validated as plain text, which no model accepts
		return nil
	}
	if r.body, err = pyjson.Unmarshal(data); err == nil {
		return nil
	}
	var se *pyjson.SyntaxError
	if errors.As(err, &se) {
		return pyval.Errors{{Type: "json_invalid", Loc: []any{"body", se.Pos}, Msg: "JSON decode error", Input: pyjson.Obj{},
			Ctx: pyjson.Obj{{K: "error", V: se.Msg}}}}
	}
	return fail(400, "There was an error parsing the body")
}

func (s *Server) write(w http.ResponseWriter, resp *response) {
	if resp.stream != nil {
		w.WriteHeader(resp.status)
		if err := resp.stream(w); err != nil { // too late for a status: cut the connection, so it can't pass for a complete download
			slog.Error("a download failed", "err", err)
			panic(http.ErrAbortHandler)
		}
		return
	}
	if resp.file != nil {
		w.Header().Set("Content-Length", strconv.Itoa(len(resp.file)))
		w.WriteHeader(resp.status)
		_, _ = w.Write(resp.file)
		return
	}
	body := resp.raw
	if body == nil && resp.value != nil {
		var err error
		if body, err = pyjson.Marshal(resp.value, pyjson.Response); err != nil {
			s.writeError(w, err)
			return
		}
	}
	if body != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(resp.status)
	_, _ = w.Write(body)
}

// writeError maps an error to its response. Anything unexpected is logged and answered with a bare 500.
func (s *Server) writeError(w http.ResponseWriter, err error) {
	var he *Error
	var ve pyval.Errors
	var de *ratelimit.Denied
	var no *backup.Refusal
	switch {
	case errors.As(err, &no):
		if no.Wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(no.Wait))
		}
		s.write(w, &response{status: no.Status, value: pyjson.Obj{{K: "detail", V: no.Text}}})
	case errors.As(err, &he):
		for k, v := range he.Header {
			w.Header().Set(k, v)
		}
		var detail any = he.Detail
		if he.List != nil {
			detail = he.List
		}
		s.write(w, &response{status: he.Status, value: pyjson.Obj{{K: "detail", V: detail}}})
	case errors.As(err, &de):
		w.Header().Set("Retry-After", strconv.Itoa(de.Wait))
		s.write(w, &response{status: 429, value: pyjson.Obj{{K: "detail", V: de.Detail}}})
	case errors.As(err, &ve):
		// The errors echo the input, and NaN or Infinity in it has no JSON form. Python answers that with a 500.
		body, err := pyjson.Marshal(pyjson.Obj{{K: "detail", V: ve.Detail()}}, pyjson.Response)
		if err != nil {
			s.writeError(w, fail(400, "There was an error parsing the body"))
			return
		}
		s.write(w, &response{status: 422, raw: body})
	case store.IsBadText(err):
		s.write(w, &response{status: 422, value: pyjson.Obj{{K: "detail", V: "The text contains characters that can't be stored."}}})
	default:
		slog.Error("request failed", "err", err)
		internalError(w)
	}
}

func internalError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(500)
	_, _ = io.WriteString(w, "Internal Server Error")
}

// clientIP is the rightmost X-Forwarded-For entry: the one our own proxy wrote, so a client can't choose it.
func clientIP(r *http.Request) string {
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if p := strings.TrimSpace(parts[i]); p != "" {
			return store.Cut(p, 64)
		}
	}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return "unknown"
}

// cookie returns the last cookie of that name, as Starlette's parser does.
func cookie(r *http.Request, name string) string {
	out := ""
	for _, c := range r.CookiesNamed(name) {
		out = c.Value
	}
	return out
}

func recovered(w http.ResponseWriter) {
	if v := recover(); v != nil {
		if v == http.ErrAbortHandler {
			panic(v)
		}
		slog.Error("panic in a request", "panic", v, "stack", string(debug.Stack()))
		internalError(w)
	}
}

type hostState struct {
	at        time.Time
	suspended bool
}
