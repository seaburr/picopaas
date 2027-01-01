// Package manifests renders the Kubernetes objects of an app. Port of app/k8s_manifests.py.
//
// The reconciler stores a hash of what it rendered (apps.rendered_hash) and applies an app again when that changes. The hash
// must be the one Python computes, or every app would restart when the servers are switched; testdata/manifests.json checks it.
package manifests

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/resources"
)

// M is a JSON object.
type M = map[string]any

const (
	SameNamespacePolicy = "allow-same-namespace" // only for apps with several copies

	backupLabel  = "picopaas.io/backup" // on backup pods, never on an app's own
	jobLabel     = "picopaas.io/job"    // "cron" or "run", on job pods
	jobIDLabel   = "picopaas.io/job-id"
	jobRef       = "picopaas.io/job-ref"
	egressLimit  = "kubernetes.io/egress-bandwidth"
	namespaceKey = "kubernetes.io/metadata.name"

	scratchRequest = "64Mi"
	mysqlPort      = 3306
	noDatabase     = "0.0.0.0/32" // no address: the platform has no database server apps could reach
)

// App is everything a render needs, already resolved.
type App struct {
	ID                      int64
	Hostname, PlatformLabel string
	CustomHost              string // a verified domain, or ""
	Image, ImageRef         string // what runs (a digest), and the tag its owner asked for
	Port                    int64
	Env                     map[string]string // without references
	Replicas                int64             // 0 = asleep or suspended
	Limits                  resources.Limits
	RunAs                   sql.NullInt64
	RestartNonce            string
	Health                  *Health
	SensitivePaths          bool
	Suspended               bool // no Ingress, so its host shows the platform's page
	Volume                  *Volume
	Engine                  string // of its database; "" also gets the MySQL rule
	DBPort                  int64
	DBCA                    string // the certificate of its database server
	Storage                 *Endpoint
	Backup                  *Endpoint // set while backup pods of its volume may run
	JobPod                  bool      // leave room for one job pod
	Private                 bool      // its image needs the pull secret
	PullConfig              string    // what that secret holds
	Used                    Used
}

// Health is an app's HTTP check. Timeout 0 is the default.
type Health struct {
	Path    string
	Timeout int64
}

// Volume is an app's persistent disk.
type Volume struct {
	SizeGi int64
	Mount  string
}

// Endpoint is an object store: its addresses inside the platform's network, if any, and its port.
type Endpoint struct {
	IPs  []string
	Port int64
}

// Used is what the pods of an app that are there now may use.
type Used struct{ CPUM, MemMi, EphemeralMi, Pods int64 }

// Name is the name of an app's namespace, Deployment, Service and Ingress.
func Name(id int64) string          { return fmt.Sprintf("app-%d", id) }
func envSecret(id int64) string     { return Name(id) + "-env" }
func CASecret(id int64) string      { return Name(id) + "-dbca" }
func PullSecret(id int64) string    { return Name(id) + "-pull" }
func Claim(id int64) string         { return Name(id) + "-data" }
func CustomIngress(id int64) string { return Name(id) + "-custom" }

func milli(n int64) string { return fmt.Sprintf("%dm", n) }
func mi(n int64) string    { return fmt.Sprintf("%dMi", n) }
func gi(n int64) string    { return fmt.Sprintf("%dGi", n) }

func object(api, kind, name string, app int64) M {
	return M{"apiVersion": api, "kind": kind, "metadata": M{"name": name, "namespace": Name(app)}}
}

func with(o M, more M) M {
	for k, v := range more {
		o[k] = v
	}
	return o
}

func labels(m map[string]string) M {
	out := M{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Render returns an app's objects in the order they have to be applied.
func Render(c *config.Config, a *App) []any {
	ns := object("v1", "Namespace", Name(a.ID), a.ID)
	ns["metadata"] = M{"name": Name(a.ID), "labels": M{"pod-security.kubernetes.io/enforce": "restricted",
		"pod-security.kubernetes.io/enforce-version": "latest", "picopaas.io/app-id": strconv.FormatInt(a.ID, 10)}}
	// The platform's own rights end at the namespaces of apps: it gets them one by one.
	binding := with(object("rbac.authorization.k8s.io/v1", "RoleBinding", "picopaas-platform", a.ID), M{
		"subjects": []any{M{"kind": "ServiceAccount", "name": "picopaas", "namespace": "picopaas-system"}},
		"roleRef":  M{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "picopaas-app-ns"}})
	out := []any{ns, binding, Quota(a), limitRange(a)}
	out = append(out, policies(&c.Cluster, a)...)
	out = append(out, with(object("v1", "Secret", envSecret(a.ID), a.ID), M{"type": "Opaque", "stringData": labels(a.Env)}))
	if a.Private {
		out = append(out, with(object("v1", "Secret", PullSecret(a.ID), a.ID), M{"type": "kubernetes.io/dockerconfigjson", "stringData": M{".dockerconfigjson": a.PullConfig}}))
	}
	own := M{"app": Name(a.ID)}
	if a.DBCA != "" {
		ca := with(object("v1", "Secret", CASecret(a.ID), a.ID), M{"type": "Opaque", "stringData": M{config.DBCAFileName: a.DBCA}})
		ca["metadata"].(M)["labels"] = own
		out = append(out, ca)
	}
	if a.Volume != nil { // after the quota, so that growing it fits, and before the pod that mounts it
		pvc := with(object("v1", "PersistentVolumeClaim", Claim(a.ID), a.ID), M{"spec": M{"accessModes": []any{"ReadWriteOnce"},
			"storageClassName": c.Cluster.VolumeStorageClass, "resources": M{"requests": M{"storage": gi(a.Volume.SizeGi)}}}})
		pvc["metadata"].(M)["labels"] = own
		out = append(out, pvc)
	}
	out = append(out, deployment(a), with(object("v1", "Service", Name(a.ID), a.ID), M{"spec": M{"type": "ClusterIP", "selector": own,
		"ports": []any{M{"port": a.Port, "targetPort": a.Port, "protocol": "TCP"}}}}))
	if !a.Suspended {
		out = append(out, ingresses(c, a)...)
	}
	return out
}

// Hash identifies a render. It is keyed, because the render contains the app's secrets.
func Hash(secretKey string, objects []any) (string, error) {
	doc, err := pyjson.Marshal(objects, pyjson.Sorted)
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, []byte(secretKey))
	m.Write(doc)
	return hex.EncodeToString(m.Sum(nil)), nil
}

// BackupPod is the size of the pod that backs up a volume. The namespace refuses a container above the app's own limits.
type BackupPod struct{ CPUM, MemMi, EphemeralMi, CPURequestM, MemRequestMi, EphemeralRequestMi int64 }

func BackupPodFor(l resources.Limits) BackupPod {
	eph := min(200, l.EphemeralMi)
	return BackupPod{min(200, l.CPULimitM), min(320, l.MemLimitMi), eph, min(50, l.CPULimitM), min(128, l.MemLimitMi), min(64, eph)}
}

// Slots is how many app pods fit at once: its copies and one more, which a rolling update needs.
func (a *App) Slots() int64 { return max(1, a.Replicas) + 1 }

// Widen reports whether a rollout needs more quota than usual: old pods count with their own, maybe bigger, limits while the
// new one starts.
func (a *App) Widen(u Used) bool {
	slots, l := a.Slots(), a.Limits
	var bk BackupPod
	pods := slots
	if a.Backup != nil {
		bk, pods = BackupPodFor(l), pods+1
	}
	if a.JobPod {
		slots, pods = slots+1, pods+1
	}
	return u.CPUM+l.CPULimitM > slots*l.CPULimitM+bk.CPUM || u.MemMi+l.MemLimitMi > slots*l.MemLimitMi+bk.MemMi ||
		u.EphemeralMi+l.EphemeralMi > slots*l.EphemeralMi+bk.EphemeralMi || u.Pods+1 > pods
}

// Quota is what an app's namespace may use.
func Quota(a *App) M {
	slots, l, u := a.Slots(), a.Limits, a.Used
	cpu, mem, eph := max(slots*l.CPULimitM, u.CPUM+l.CPULimitM), max(slots*l.MemLimitMi, u.MemMi+l.MemLimitMi), max(slots*l.EphemeralMi, u.EphemeralMi+l.EphemeralMi)
	pods, services := max(slots, u.Pods+1), int64(1)
	if a.CustomHost != "" { // cert-manager proves a domain with a pod and a Service of its own
		pods, services = pods+1, services+1
	}
	if a.Backup != nil {
		b := BackupPodFor(l)
		cpu, mem, eph, pods = cpu+b.CPUM, mem+b.MemMi, eph+b.EphemeralMi, pods+1
	}
	if a.JobPod {
		cpu, mem, eph, pods = cpu+l.CPULimitM, mem+l.MemLimitMi, eph+l.EphemeralMi, pods+1
	}
	hard := M{"limits.cpu": milli(cpu), "limits.memory": mi(mem), "requests.cpu": milli(cpu), "requests.memory": mi(mem),
		"limits.ephemeral-storage": mi(eph), "requests.ephemeral-storage": mi(eph),
		"pods": strconv.FormatInt(pods, 10), "services": strconv.FormatInt(services, 10), "services.loadbalancers": "0", "services.nodeports": "0"}
	if a.Volume != nil {
		hard["persistentvolumeclaims"], hard["requests.storage"] = "1", gi(a.Volume.SizeGi)
	}
	return with(object("v1", "ResourceQuota", "app-quota", a.ID), M{"spec": M{"hard": hard}})
}

func limitRange(a *App) M {
	l := a.Limits
	most := func() M {
		return M{"cpu": milli(l.CPULimitM), "memory": mi(l.MemLimitMi), "ephemeral-storage": mi(l.EphemeralMi)}
	}
	return with(object("v1", "LimitRange", "app-limits", a.ID), M{"spec": M{"limits": []any{M{"type": "Container", "max": most(), "default": most(),
		"defaultRequest": M{"cpu": milli(l.CPURequestM), "memory": mi(l.MemRequestMi), "ephemeral-storage": scratchRequest}}}}})
}

// --- network ---

// Ports that apps can't reach on the internet, because they mostly serve abuse: mail, amplification attacks, worms, botnets.
// SSH, NTP, DNS and databases stay open. A NetworkPolicy can only allow, so the ranges between them are.
var (
	closedTCP = [][2]int64{{19, 19}, {23, 23}, {25, 25}, {135, 139}, {445, 445}, {465, 465}, {587, 587}, {3389, 3389}, {6660, 6669}, {6697, 6697}}
	closedUDP = [][2]int64{{19, 19}, {111, 111}, {135, 139}, {161, 161}, {389, 389}, {445, 445}, {1900, 1900}, {3389, 3389}, {11211, 11211}}
)

func open(protocol string, closed [][2]int64) (out []any) {
	from := int64(1)
	for _, c := range closed {
		if c[0] > from {
			out = append(out, M{"protocol": protocol, "port": from, "endPort": c[0] - 1})
		}
		from = c[1] + 1
	}
	return append(out, M{"protocol": protocol, "port": from, "endPort": int64(65535)})
}

func tcp(ports ...int64) []any {
	out := make([]any, len(ports))
	for i, p := range ports {
		out[i] = M{"protocol": "TCP", "port": p}
	}
	return out
}

func inNamespace(ns string) M { return M{"namespaceSelector": M{"matchLabels": M{namespaceKey: ns}}} }

// pods selects the pods with these labels in one namespace.
func pods(ns string, l M) M { return with(inNamespace(ns), M{"podSelector": M{"matchLabels": l}}) }

func addresses(ips []string) (out []any) {
	ips = slices.Clone(ips)
	slices.Sort(ips)
	for _, ip := range slices.Compact(ips) {
		out = append(out, M{"ipBlock": M{"cidr": ip + "/32"}})
	}
	return out
}

func (a *App) database(c *config.Cluster) (M, int64) {
	e, port := c.MySQL, a.DBPort
	if a.Engine == "pg" {
		if e = c.PostgreSQL; !e.InCluster && e.CIDR == "" { // both servers are in one network
			e.CIDR = c.MySQL.CIDR
		}
	}
	if port == 0 {
		port = mysqlPort
	}
	if e.InCluster {
		return pods(e.Namespace, labels(e.Labels)), port
	}
	cidr := e.CIDR
	if cidr == "" {
		cidr = noDatabase
	}
	if !slices.Contains([]byte(cidr), '/') {
		cidr += "/32"
	}
	return M{"ipBlock": M{"cidr": cidr}}, port
}

// StoreRule lets pods outside of apps' namespaces reach an object store at an address inside the platform's network. It is
// false when there is no such address.
func StoreRule(c *config.Cluster, e *Endpoint) (M, bool) {
	if o := &c.ObjectStore; o.InCluster {
		return M{"to": []any{pods(o.Namespace, labels(o.Labels))}, "ports": tcp(e.Port)}, true
	}
	return M{"to": addresses(e.IPs), "ports": tcp(e.Port)}, len(e.IPs) > 0
}

// policies starts from nothing allowed; the others add up.
func policies(c *config.Cluster, a *App) []any {
	everyPod, appPods := M{}, M{}
	if a.Backup != nil { // backup pods get their own rule instead of the app's
		appPods = M{"matchExpressions": []any{M{"key": backupLabel, "operator": "DoesNotExist"}}}
	}
	policy := func(name string, selector M, spec M) M {
		types := []any{}
		for _, t := range []string{"Ingress", "Egress"} {
			if _, ok := spec[map[string]string{"Ingress": "ingress", "Egress": "egress"}[t]]; ok {
				types = append(types, t)
			}
		}
		return with(object("networking.k8s.io/v1", "NetworkPolicy", name, a.ID), M{"spec": with(M{"podSelector": selector, "policyTypes": types}, spec)})
	}
	from := func(peer M, ports []any) M { return M{"ingress": []any{M{"from": []any{peer}, "ports": ports}}} }
	to := func(ports []any, peers ...any) M { return M{"egress": []any{M{"to": peers, "ports": ports}}} }
	except := slices.Concat(c.PrivateCIDRs, c.ReservedCIDRs)
	internet := M{"ipBlock": M{"cidr": "0.0.0.0/0", "except": except}}
	db, dbPort := a.database(c)
	out := []any{
		policy("default-deny", everyPod, M{"ingress": []any{}, "egress": []any{}}),
		policy("allow-ingress-controller", appPods, from(inNamespace(c.IngressNamespace), tcp(a.Port))),
		policy("allow-egress-dns", everyPod, to([]any{M{"protocol": "UDP", "port": int64(53)}, M{"protocol": "TCP", "port": int64(53)}}, inNamespace("kube-system"))),
		policy("allow-egress-internet", appPods, to(append(open("TCP", closedTCP), open("UDP", closedUDP)...), internet)),
		policy("allow-egress-mysql", appPods, to(tcp(dbPort), db)), // for either engine
		// the public address of the platform leads to these pods, whose addresses are private
		policy("allow-egress-ingress", appPods, to(tcp(8000, 8443, 80, 443), pods(c.IngressNamespace, M{"app.kubernetes.io/name": "traefik"}))),
	}
	if a.CustomHost != "" {
		out = append(out, policy("allow-acme-solver", M{"matchLabels": M{"acme.cert-manager.io/http01-solver": "true"}}, from(inNamespace(c.IngressNamespace), tcp(8089))))
	}
	if a.Replicas > 1 { // without a namespaceSelector this is the app's own namespace
		out = append(out, policy(SameNamespacePolicy, appPods, M{"ingress": []any{M{"from": []any{M{"podSelector": M{}}}}}, "egress": []any{M{"to": []any{M{"podSelector": M{}}}}}}))
	}
	store := pods(c.ObjectStore.Namespace, labels(c.ObjectStore.Labels))
	if s := a.Storage; s != nil {
		if c.ObjectStore.InCluster {
			out = append(out, policy("allow-egress-storage", appPods, to(tcp(s.Port), store)))
		} else if len(s.IPs) > 0 {
			out = append(out, policy("allow-egress-storage", appPods, to(tcp(s.Port), addresses(s.IPs)...)))
		}
	}
	if b := a.Backup; b != nil { // the bucket only: object stores have no fixed public addresses
		rules := []any{M{"to": append([]any{internet}, addresses(b.IPs)...), "ports": tcp(443)}}
		if b.Port != 443 && len(b.IPs) > 0 {
			rules = append(rules, M{"to": addresses(b.IPs), "ports": tcp(b.Port)})
		}
		if c.ObjectStore.InCluster {
			rules = append(rules, M{"to": []any{store}, "ports": tcp(b.Port)})
		}
		out = append(out, policy("allow-egress-backup", M{"matchLabels": M{backupLabel: "1"}}, M{"egress": rules}))
	}
	return out
}

func ingresses(c *config.Config, a *App) []any {
	rule := func(host string) any {
		return M{"host": host, "http": M{"paths": []any{M{"path": "/", "pathType": "Prefix", "backend": M{"service": M{"name": Name(a.ID), "port": M{"number": a.Port}}}}}}}
	}
	notes := M{}
	if a.SensitivePaths { // above the router that blocks /.env and the like on every host
		notes["traefik.ingress.kubernetes.io/router.priority"] = "200000"
	}
	hosts, rules := []any{}, []any{}
	for _, label := range []string{a.Hostname, a.PlatformLabel} {
		if label != "" {
			hosts, rules = append(hosts, label+"."+c.AppDomain), append(rules, rule(label+"."+c.AppDomain))
		}
	}
	// without a secretName the platform's wildcard certificate serves these hosts
	main := with(object("networking.k8s.io/v1", "Ingress", Name(a.ID), a.ID), M{"spec": M{"ingressClassName": c.Cluster.IngressClass, "tls": []any{M{"hosts": hosts}}, "rules": rules}})
	if len(notes) > 0 {
		main["metadata"].(M)["annotations"] = notes
	}
	if a.CustomHost == "" {
		return []any{main}
	}
	// cert-manager makes a certificate for this one, which goes away with it
	custom := with(object("networking.k8s.io/v1", "Ingress", CustomIngress(a.ID), a.ID), M{"spec": M{"ingressClassName": c.Cluster.IngressClass,
		"tls": []any{M{"hosts": []any{a.CustomHost}, "secretName": CustomIngress(a.ID) + "-tls"}}, "rules": []any{rule(a.CustomHost)}}})
	custom["metadata"].(M)["annotations"] = with(M{"cert-manager.io/cluster-issuer": c.Cluster.CustomDomainIssuer}, notes)
	return []any{main, custom}
}

// --- pods ---

// podSpec is what the app's own pods and its job pods share. extra is added to the container.
func podSpec(a *App, l resources.Limits, volume *Volume, extra M) M {
	var volumes, mounts []any
	security := M{"runAsNonRoot": true, "seccompProfile": M{"type": "RuntimeDefault"}}
	if volume != nil {
		volumes = append(volumes, M{"name": "data", "persistentVolumeClaim": M{"claimName": Claim(a.ID)}})
		mounts = append(mounts, M{"name": "data", "mountPath": volume.Mount})
		security["fsGroup"], security["fsGroupChangePolicy"] = int64(config.VolumeGroup), "OnRootMismatch" // not every file, every time
	}
	if a.DBCA != "" { // the whole directory, so that running pods see a new certificate
		volumes = append(volumes, M{"name": "db-ca", "secret": M{"secretName": CASecret(a.ID), "defaultMode": int64(0o444)}})
		mounts = append(mounts, M{"name": "db-ca", "mountPath": config.DBCAMountDir, "readOnly": true})
	}
	locked := M{"runAsNonRoot": true, "allowPrivilegeEscalation": false, "capabilities": M{"drop": []any{"ALL"}}, "seccompProfile": M{"type": "RuntimeDefault"}}
	if a.RunAs.Valid {
		locked["runAsUser"], locked["runAsGroup"] = a.RunAs.Int64, a.RunAs.Int64
	}
	container := with(M{"name": "app", "image": a.Image, "securityContext": locked, "envFrom": []any{M{"secretRef": M{"name": envSecret(a.ID)}}},
		"resources": M{"requests": M{"cpu": milli(l.CPURequestM), "memory": mi(l.MemRequestMi), "ephemeral-storage": scratchRequest},
			"limits": M{"cpu": milli(l.CPULimitM), "memory": mi(l.MemLimitMi), "ephemeral-storage": mi(l.EphemeralMi)}}}, extra)
	if _, own := a.Env["PORT"]; !own {
		container["env"] = []any{M{"name": "PORT", "value": strconv.FormatInt(a.Port, 10)}}
	}
	if mounts != nil {
		container["volumeMounts"] = mounts
	}
	// no token for the cluster's API, and no variables that list the services around
	spec := M{"automountServiceAccountToken": false, "enableServiceLinks": false, "securityContext": security, "containers": []any{container}}
	if a.Private {
		spec["imagePullSecrets"] = []any{M{"name": PullSecret(a.ID)}}
	}
	if volumes != nil {
		spec["volumes"] = volumes
	}
	return spec
}

func bandwidth(l resources.Limits) string { return fmt.Sprintf("%dM", l.EgressMbit) }

func (h *Health) probe(port, timeout, delay, period int64) M {
	if h.Timeout != 0 {
		timeout = h.Timeout
	}
	return M{"httpGet": M{"path": h.Path, "port": port}, "initialDelaySeconds": delay, "periodSeconds": max(period, timeout), "timeoutSeconds": timeout, "failureThreshold": int64(3)}
}

func deployment(a *App) M {
	env, err := pyjson.Marshal(labels(a.Env), pyjson.Sorted)
	if err != nil {
		panic(err) // strings always have a JSON form
	}
	sum := sha256.Sum256(env)
	// a pod only reads its variables when it starts, so a change of theirs has to change the pod
	notes := M{"picopaas.io/env-checksum": hex.EncodeToString(sum[:])[:16], egressLimit: bandwidth(a.Limits)}
	if a.RestartNonce != "" {
		notes["picopaas.io/restart-nonce"] = a.RestartNonce
	}
	extra := M{"ports": []any{M{"containerPort": a.Port}}}
	if a.Health != nil {
		extra["readinessProbe"], extra["livenessProbe"] = a.Health.probe(a.Port, 3, 5, 10), a.Health.probe(a.Port, 5, 30, 20)
	} else {
		extra["readinessProbe"] = M{"tcpSocket": M{"port": a.Port}, "initialDelaySeconds": int64(2), "periodSeconds": int64(5)}
	}
	replicas, strategy := a.Replicas, M{"type": "RollingUpdate", "rollingUpdate": M{"maxSurge": int64(1), "maxUnavailable": int64(0)}}
	if a.Volume != nil { // a second pod could never attach it
		replicas, strategy = min(replicas, 1), M{"type": "Recreate"}
	}
	own := M{"app": Name(a.ID)}
	d := with(object("apps/v1", "Deployment", Name(a.ID), a.ID), M{"spec": M{"replicas": replicas, "strategy": strategy, "selector": M{"matchLabels": own},
		"template": M{"metadata": M{"labels": own, "annotations": notes}, "spec": podSpec(a, a.Limits, a.Volume, extra)}}})
	if a.ImageRef != "" && a.ImageRef != a.Image {
		d["metadata"].(M)["annotations"] = M{"picopaas.io/image-ref": a.ImageRef}
	}
	return d
}

// --- jobs ---

const jobKept = 3600 // seconds a finished Job and its logs are kept

func CronJobName(id int64) string { return fmt.Sprintf("pp-cron-%d", id) }
func RunJobName(id int64) string  { return fmt.Sprintf("pp-run-%d", id) }

// jobSpec runs command once in the app's image. The pod isn't labeled as the app's, so visitors never reach it; the
// namespace's rules and quota hold for it all the same. It has no volume, which only one pod can attach.
func jobSpec(c *config.Cluster, a *App, kind string, id int64, command []string, deadline int64) M {
	l := a.Limits
	l.CPURequestM, l.MemRequestMi = min(25, l.CPULimitM), min(64, l.MemLimitMi) // it must not reserve an app's share of the node
	spec := podSpec(a, l, nil, M{"command": command})
	spec["restartPolicy"], spec["priorityClassName"] = "Never", "picopaas-job"
	if deadline == 0 {
		deadline = int64(c.JobDeadline)
	}
	return M{"backoffLimit": int64(0), "activeDeadlineSeconds": deadline, "ttlSecondsAfterFinished": int64(jobKept),
		"template": M{"metadata": M{"labels": jobLabels(kind, id), "annotations": M{egressLimit: bandwidth(l)}}, "spec": spec}}
}

func jobLabels(kind string, id int64) M {
	return M{jobLabel: kind, jobIDLabel: strconv.FormatInt(id, 10)}
}

// CronJob is a scheduled command of an app.
type CronJob struct {
	ID             int64
	Name, Schedule string
	Command        []string
	Suspended      bool
	Deadline       int64 // seconds; 0 = the default
}

func (j *CronJob) Render(c *config.Cluster, a *App) M {
	o := with(object("batch/v1", "CronJob", CronJobName(j.ID), a.ID), M{"spec": M{"schedule": j.Schedule, "timeZone": "UTC", "suspend": j.Suspended,
		"concurrencyPolicy": "Forbid", "startingDeadlineSeconds": int64(600), "successfulJobsHistoryLimit": int64(3), "failedJobsHistoryLimit": int64(3),
		"jobTemplate": M{"metadata": M{"labels": jobLabels("cron", j.ID)}, "spec": jobSpec(c, a, "cron", j.ID, j.Command, j.Deadline)}}})
	return withMeta(o, jobLabels("cron", j.ID), M{jobRef: j.Name})
}

// RunJob is a command that runs once, now.
func RunJob(c *config.Cluster, a *App, id int64, command []string, deadline int64) M {
	return withMeta(with(object("batch/v1", "Job", RunJobName(id), a.ID), M{"spec": jobSpec(c, a, "run", id, command, deadline)}), jobLabels("run", id), nil)
}

func withMeta(o, l, notes M) M {
	o["metadata"].(M)["labels"] = l
	if notes != nil {
		o["metadata"].(M)["annotations"] = notes
	}
	return o
}
