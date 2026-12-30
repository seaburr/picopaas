package httpapi

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/redact"
	"github.com/seaburr/picopaas/server/internal/store"
)

// What the platform itself runs on: its database servers, and the logs of its own pods. Port of parts of app/routers/admin.py
// and admin_diag.py.

const (
	serverMissing  = "We can't find that database server. Refresh the list."
	outside        = "Only platform namespaces can be read here."
	fullAt         = 80.0            // percent
	serverPatience = 5 * time.Second // for a server that someone adds

	viewTail, viewTailMax = 200, 2000
	viewBytes             = 512 << 10
	fileTail, fileBytes   = 10000, 5 << 20
	sinceMax              = 7 * 86400
)

var (
	labelName = pyval.Str{Required: true, Pattern: regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)} // of a namespace or a container
	podName   = pyval.Str{Required: true, Pattern: regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)}
)

// round1 rounds to one digit as Python does.
func round1(x float64) float64 {
	v, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', 1, 64), 64)
	return v
}

func (s *Server) serversOut(ctx context.Context, q store.Q, all []*store.DBServer) ([]pyjson.Obj, error) {
	ids := make([]int64, len(all))
	for i, d := range all {
		ids[i] = d.ID
	}
	used, err := store.CountBy(ctx, q, "SELECT db_server_id, COUNT(*) FROM app_databases WHERE db_server_id IN (%) GROUP BY db_server_id", ids)
	out := make([]pyjson.Obj, len(all))
	for i, d := range all {
		pct := 100.0
		if d.Room > 0 {
			pct = round1(float64(used[d.ID]) * 100 / float64(d.Room))
		}
		out[i] = pyjson.Obj{{K: "id", V: d.ID}, {K: "name", V: d.Name}, {K: "host", V: d.Host}, {K: "port", V: d.Port}, {K: "status", V: d.Status}, {K: "engine", V: d.Engine},
			{K: "flavor", V: d.Flavor}, {K: "max_databases", V: d.Room}, {K: "used", V: used[d.ID]}, {K: "pct", V: pct}, {K: "warn", V: pct >= fullAt}}
	}
	return out, err
}

func (s *Server) listServers(r *request) (*response, error) {
	all, err := store.DBServers(r.Context(), s.db, "TRUE")
	if err != nil {
		return nil, err
	}
	out, err := s.serversOut(r.Context(), s.db, all)
	return &response{status: 200, value: out}, err
}

func (s *Server) findServer(ctx context.Context, id int64) (*store.DBServer, error) {
	found, err := store.DBServers(ctx, s.db, "s.id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fail(404, serverMissing)
	}
	return found[0], nil
}

// certificate reads a CA certificate; "" is none.
func certificate(m *pyval.Model) (ca sql.NullString) {
	text, _ := m.Str("ca_cert", pyval.Str{Nullable: true, Max: 20000})
	if strings.TrimFunc(text, pyval.Space) == "" {
		return ca
	}
	b, _ := pem.Decode([]byte(text))
	if b != nil && b.Type == "CERTIFICATE" {
		if _, err := x509.ParseCertificate(b.Bytes); err == nil {
			return sql.NullString{String: text, Valid: true}
		}
	}
	m.Refuse("ca_cert", "CA certificate must be PEM text starting with -----BEGIN CERTIFICATE-----.")
	return ca
}

// tryServer signs in to a server before anything about it is stored.
func (s *Server) tryServer(ctx context.Context, d *store.DBServer, password string) error {
	ctx, cancel := context.WithTimeout(ctx, serverPatience)
	defer cancel()
	err := s.work.Databases(dbadmin.Server{Engine: d.Engine, Host: d.Host, Port: d.Port, User: d.User, Password: password, CA: d.CA.String, Flavor: d.Flavor}).Ping(ctx)
	if err == nil {
		return nil
	}
	return fail(422, fmt.Sprintf("Couldn't connect to %s:%d as %s: %s", d.Host, d.Port, d.User, dbadmin.Why(err)))
}

// serverSaved answers with a server as it is stored.
func (s *Server) serverSaved(r *request, status int, id int64, action, detail string) (*response, error) {
	ctx := r.Context()
	s.db.Audit(ctx, r.user, "", action, "db_server", id, detail)
	d, err := s.findServer(ctx, id)
	if err != nil {
		return nil, err
	}
	out, err := s.serversOut(ctx, s.db, []*store.DBServer{d})
	if err != nil {
		return nil, err
	}
	return &response{status: status, value: out[0]}, nil
}

func (s *Server) addServer(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	name := pyval.Str{Required: true, Min: 1, Max: 255}
	d := &store.DBServer{Port: 3306, Engine: "mysql", Flavor: dbadmin.Flavors[0], Status: "active"}
	d.Name, _ = m.Str("name", name)
	d.Host, _ = m.Str("host", name)
	if port, ok := m.Int("port", false, false, pyval.Positive, 65535); ok {
		d.Port = port
	}
	if engine, ok := m.OneOf("engine", false, false, "mysql", "pg"); ok {
		d.Engine = engine
	}
	if flavor, ok := m.OneOf("flavor", false, false, dbadmin.Flavors...); ok {
		d.Flavor = flavor
	}
	d.User, _ = m.Str("admin_user", name)
	password, _ := m.Str("admin_password", pyval.Str{Required: true, Min: 1})
	d.Room, _ = m.Int("max_databases", true, false, pyval.Positive, 0)
	d.CA = certificate(m)
	if err := m.Done(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if err := s.tryServer(ctx, d, password); err != nil {
		return nil, err
	}
	if d.Token, err = s.secrets.Encrypt(password); err != nil {
		return nil, err
	}
	id, err := s.db.AddDBServer(ctx, d)
	if store.IsIntegrity(err) {
		return nil, fail(409, fmt.Sprintf(`A database server named "%s" already exists. Pick another name.`, d.Name))
	}
	if err != nil {
		return nil, err
	}
	ca := "none"
	if d.CA.Valid {
		ca = "set"
	}
	return s.serverSaved(r, 201, id, "dbserver.create", fmt.Sprintf("name=%s flavor=%s max_databases=%d ca_cert=%s", d.Name, d.Flavor, d.Room, ca))
}

func (s *Server) changeServer(r *request) (*response, error) {
	id, e1 := r.id("server_id")
	m, e2 := pyval.Body(r.body, r.sent)
	if e2 != nil {
		return nil, pyval.Join(e1, e2)
	}
	var c store.ServerChange
	status, hasStatus := m.OneOf("status", false, true, "active", "draining", "full")
	flavor, hasFlavor := m.OneOf("flavor", false, true, dbadmin.Flavors...)
	room, hasRoom := m.Int("max_databases", false, true, pyval.Positive, 0)
	ca := certificate(m)
	password, renewed := m.Str("admin_password", pyval.Str{Nullable: true, Min: 1})
	if err := pyval.Join(e1, m.Done()); err != nil {
		return nil, err
	}
	ctx := r.Context()
	d, err := s.findServer(ctx, id)
	if err != nil {
		return nil, err
	}
	detail := ""
	if hasStatus {
		c.Status, detail = &status, " status="+status
	}
	if hasFlavor {
		c.Flavor, d.Flavor = &flavor, flavor
		detail += " flavor=" + flavor
	}
	if hasRoom {
		c.Room = &room
	}
	other := m.Has("ca_cert") && ca.String != d.CA.String
	if m.Has("ca_cert") {
		c.CA, d.CA = &ca, ca
	}
	if renewed || other {
		if !renewed {
			if password, err = s.secrets.Decrypt(d.Token); err != nil {
				return nil, err
			}
		}
		if err := s.tryServer(ctx, d, password); err != nil {
			return nil, err
		}
	}
	if renewed {
		token, err := s.secrets.Encrypt(password)
		if err != nil {
			return nil, err
		}
		c.Token = &token
		detail += " admin_password=changed"
	}
	if err := s.db.ChangeDBServer(ctx, id, c); err != nil {
		return nil, err
	}
	if renewed || other {
		s.work.ForgetServer(id)
	}
	var sent []string
	for _, k := range []string{"admin_password", "ca_cert", "flavor", "max_databases", "status"} {
		if m.Has(k) {
			sent = append(sent, k)
		}
	}
	return s.serverSaved(r, 200, id, "dbserver.update", "fields="+strings.Join(sent, ",")+detail)
}

func (s *Server) deleteServer(r *request) (*response, error) {
	id, err := r.id("server_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	d, err := s.findServer(ctx, id)
	if err != nil {
		return nil, err
	}
	n, err := s.db.DeleteDBServer(ctx, id)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, fail(409, fmt.Sprintf("This server still hosts %d app database(s). Delete those apps (or wait for their teardown) first.", n))
	}
	s.work.ForgetServer(id)
	s.db.Audit(ctx, r.user, "", "db_server.delete", "db_server", id, fmt.Sprintf("name=%s engine=%s", d.Name, d.Engine))
	return &response{status: 204}, nil
}

func (s *Server) platformPods(r *request) (*response, error) {
	pods, err := s.cluster.PlatformPods(r.Context())
	if err != nil {
		slog.Warn("listing the platform's pods failed", "err", err)
		return nil, fail(502, "We couldn't list the platform pods right now.")
	}
	names, out := []string{}, []pyjson.Obj{}
	for _, p := range pods {
		if !kube.IsPlatform(p.Namespace) {
			continue
		}
		names = append(names, p.Namespace)
		out = append(out, pyjson.Obj{{K: "namespace", V: p.Namespace}, {K: "name", V: p.Name}, {K: "phase", V: p.Phase}, {K: "ready", V: p.Ready}, {K: "restarts", V: p.Restarts},
			{K: "containers", V: p.Containers}})
	}
	slices.Sort(names)
	return &response{status: 200, value: pyjson.Obj{{K: "namespaces", V: slices.Compact(names)}, {K: "pods", V: out}}}, nil
}

// logOf names the log of one container.
type logOf struct {
	namespace, pod, container string
	kube.LogOptions
}

func askedLog(r *request, tail, most int64) (l logOf, err error) {
	m := pyval.Query(r.URL.RawQuery)
	l.namespace, _ = m.Str("namespace", labelName)
	l.pod, _ = m.Str("pod", podName)
	l.container, _ = m.Str("container", labelName)
	if n, ok := m.Int("tail", false, false, 1, most); ok {
		tail = n
	}
	since, _ := m.Int("since_seconds", false, true, 1, sinceMax)
	l.Previous, _ = m.Bool("previous", false, false)
	l.Tail, l.Since = int(tail), int(since)
	return l, m.Done()
}

// platformLog reads a log without what looks like a secret, and of that the newest lines up to a size.
func (s *Server) platformLog(ctx context.Context, l logOf, size int) (lines []string, cut bool, err error) {
	if !kube.IsPlatform(l.namespace) {
		return nil, false, fail(403, outside)
	}
	all, err := s.cluster.PlatformLog(ctx, l.namespace, l.pod, l.container, l.LogOptions)
	if errors.Is(err, kube.ErrUnknown) {
		return nil, false, fail(404, "We can't find that pod or container.")
	}
	if err != nil {
		slog.Warn("reading a log of the platform failed", "namespace", l.namespace, "pod", l.pod, "err", err)
		return nil, false, fail(502, "We couldn't read those logs right now.")
	}
	all = all[max(0, len(all)-l.Tail):]
	from := len(all)
	for ; from > 0; from-- {
		line := redact.Line(all[from-1])
		if size -= len(line) + 1; size < 0 {
			break
		}
		all[from-1] = line
	}
	return all[from:], from > 0, nil
}

func (s *Server) platformLogs(r *request) (*response, error) {
	l, err := askedLog(r, viewTail, viewTailMax)
	if err != nil {
		return nil, err
	}
	lines, cut, err := s.platformLog(r.Context(), l, viewBytes)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: pyjson.Obj{{K: "namespace", V: l.namespace}, {K: "pod", V: l.pod}, {K: "container", V: l.container}, {K: "previous", V: l.Previous},
		{K: "lines", V: lines}, {K: "truncated", V: cut}}}, nil
}

func (s *Server) downloadPlatformLogs(r *request) (*response, error) {
	l, err := askedLog(r, fileTail, fileTail)
	if err != nil {
		return nil, err
	}
	lines, _, err := s.platformLog(r.Context(), l, fileBytes)
	if err != nil {
		return nil, err
	}
	previous := "False"
	if l.Previous {
		previous = "True"
	}
	s.db.Audit(r.Context(), r.user, "", "platform_logs.download", "pod", l.namespace+"/"+l.pod, fmt.Sprintf("container=%s lines=%d previous=%s", l.container, len(lines), previous))
	r.header.Set("Content-Type", "text/plain; charset=utf-8")
	r.header.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s_%s_%s.log"`, l.namespace, l.pod, l.container)) // the patterns leave nothing to escape
	r.header.Set("Cache-Control", "no-store")
	r.header.Set("X-Content-Type-Options", "nosniff")
	return &response{status: 200, stream: func(w io.Writer) error {
		for _, line := range lines {
			if _, err := io.WriteString(w, line+"\n"); err != nil {
				return err
			}
		}
		return nil
	}}, nil
}
