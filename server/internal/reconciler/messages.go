package reconciler

import (
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	deployTimeout = 10 * time.Minute // a deploy that isn't ready by then has failed
	suspended     = "scaled to zero" // status_detail of a suspended app whose pods are gone
)

// problem is a way to fail. Its message is fixed text: what a server said may contain a password.
type problem struct{ reason, message string }

var problems = map[string]problem{
	"image_pull":        {"image_pull", "Can't pull the image. Check the name and tag, and that it's public."},
	"image_pull_login":  {"image_pull", "Can't pull the image with the login saved for its registry. Check the name and tag, and that the token still works."},
	"crash_loop":        {"crash_loop", "Your app starts and then exits. Check the logs, that it listens on port {port}, and that required env vars are set."},
	"oom":               {"oom", "Your app ran out of memory (limit {mem}Mi). Check the logs and reduce its memory use."},
	"disk":              {"disk", "Your app used more than {disk} MB of local disk (files, /tmp or logs) and was restarted. Store files in the storage bucket instead."},
	"not_ready":         {"not_ready", "Port {port} isn't answering. Is that the port your app listens on?"},
	"not_ready_health":  {"not_ready", "Your app is running, but its health check on {path} isn't returning 2xx/3xx. Fix the path or turn the check off."},
	"root_image":        {"root_image", "Your image runs as root, which isn't allowed. Add USER 10001 to your Dockerfile, rebuild, push, and save the app again."},
	"config":            {"config", "The container couldn't be configured. Check the image's USER (must be non-root) and your env vars."},
	"quota":             {"quota", "The cluster refused to start a pod because this app's resource quota is used up. We'll retry automatically; if it keeps failing, ask an administrator."},
	"replica_failure":   {"unknown", "The cluster couldn't create a pod for your app. We'll retry automatically; if it keeps failing, ask an administrator."},
	"timeout_not_ready": {"timeout", "Your app didn't become ready within {minutes} minutes: it is running but port {port} isn't answering. Is that the port your app listens on? We'll retry automatically."},
	"timeout_not_ready_health": {"timeout", "Your app didn't become ready within {minutes} minutes: it is running, but its health check on {path} isn't returning 2xx/3xx. " +
		"Fix the path or turn the check off. We'll retry automatically."},
	"timeout_waiting": {"timeout", "Your app didn't become ready within {minutes} minutes: its pod is still waiting to start. We'll retry automatically; check the image and that the cluster has room."},
	"timeout_none":    {"timeout", "Your app didn't become ready within {minutes} minutes and no pod was started. We'll retry automatically; if it keeps failing, ask an administrator."},
	"deploy_failed": {"unknown", "Couldn't deploy to the cluster. We'll retry automatically. If this keeps happening, edit and save the app to retry now, " +
		"or ask an administrator."},
	"unreadable_secrets": {"unreadable_secrets", "Your saved secrets can't be read because the platform's encryption key changed. Rotate the credentials to fix the database and " +
		"storage ones; for secret env vars, open Edit, type their values again and save."},
	"env_invalid":    {"env_invalid", "One of your env vars can't be read or used. Open Edit, re-enter the value, and save."},
	"db_capacity":    {"db_capacity", "No database space is free right now. Nothing you did wrong. We'll keep retrying; ask an administrator if it lasts more than an hour."},
	"db_failed":      {"db_failed", "Couldn't create your database. We'll retry automatically. If it keeps failing, ask an administrator."},
	"storage_failed": {"storage_failed", "Couldn't create your storage bucket. We'll retry automatically. If it keeps failing, ask an administrator."},
}

// passing are the reasons that end by themselves when the pods are well again. "unknown" isn't one: after a refused deploy
// the old version still runs well, and taking that for success would hide that the new one never started.
var passing = map[string]bool{"crash_loop": true, "oom": true, "not_ready": true, "image_pull": true, "image_pull_login": true, "config": true, "root_image": true, "disk": true,
	"replica_failure": true, "quota": true, "timeout": true}

var happened = map[string]string{
	"disk":    "Restarted: your app used more than {disk} MB of local disk (files, /tmp or logs). Files on local disk were lost. Store files in the storage bucket instead.",
	"evicted": "Restarted: the cluster moved your app to make room (its pod was evicted). Files on local disk were lost.",
	"oom":     "Restarted: your app ran out of memory (limit {mem} MB).",
	"crashed": "Restarted: your app exited with code {code}. Check the logs.",
}

func fill(message string, a *store.App, l resources.Limits, code int64) string {
	n := func(v int64) string { return strconv.FormatInt(v, 10) }
	return store.Cut(strings.NewReplacer("{port}", n(a.Port), "{mem}", n(l.MemLimitMi), "{disk}", n(l.EphemeralMi), "{path}", a.HealthPath,
		"{minutes}", n(int64(deployTimeout/time.Minute)), "{code}", n(code)).Replace(message), 255)
}
