// Package kube talks to the Kubernetes API. Port of app/providers/kube.py.
//
// It is a small client of our own: the platform needs a dozen plain HTTPS calls, and each one decodes only the few fields it
// looks at, which keeps lists of every pod cheap.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

const (
	account = "/var/run/secrets/kubernetes.io/serviceaccount/" // the platform's own, mounted into its pod
	manager = "picopaas"                                       // owns the fields we apply
	timeout = 30 * time.Second
)

// Client calls one API server.
type Client struct {
	base  string
	http  *http.Client
	token func() (string, error)

	mu     sync.Mutex
	listed map[string]listing // see appPods
}

type listing struct {
	at   time.Time
	pods []pod
}

// New returns a client for the API at base without signing in: `kubectl proxy` for development, or a test's server.
func New(base string) *Client {
	return &Client{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: timeout}, listed: map[string]listing{}}
}

// Missing returns a client for when there is no cluster: every call fails with err.
func Missing(err error) *Client {
	c := New("http://no-cluster.invalid")
	c.token = func() (string, error) { return "", err }
	return c
}

// InCluster returns a client that uses the service account of the pod this runs in.
func InCluster(getenv func(string) string) (*Client, error) { return inCluster(getenv, account) }

func inCluster(getenv func(string) string, dir string) (*Client, error) {
	host, port := getenv("KUBERNETES_SERVICE_HOST"), getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not in a Kubernetes cluster: set KUBE_API_URL, for example to the address of kubectl proxy")
	}
	ca, err := os.ReadFile(dir + "ca.crt")
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("the cluster's CA certificate can't be read")
	}
	c := New("https://" + net.JoinHostPort(host, port))
	c.http.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second}
	c.token = func() (string, error) { // it is replaced about once an hour
		b, err := os.ReadFile(dir + "token")
		return strings.TrimSpace(string(b)), err
	}
	return c, nil
}

// Error is an answer of the API that isn't a success. The message is for operators: it never contains the object we sent.
type Error struct {
	Status          int
	Reason, Message string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("%d %s: %s", e.Status, e.Reason, e.Message)
	return s[:min(len(s), 500)]
}

// IsMissing reports whether err says that the object isn't there.
func IsMissing(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && e.Status == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, media string, body []byte) (io.ReadCloser, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	r, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if media != "" {
		r.Header.Set("Content-Type", media)
	}
	r.Header.Set("Accept", "application/json, */*")
	if c.token != nil {
		t, err := c.token()
		if err != nil {
			return nil, err
		}
		r.Header.Set("Authorization", "Bearer "+t)
	}
	resp, err := c.http.Do(r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 2 {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	e := &Error{Status: resp.StatusCode}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(e) != nil || e.Reason == "" {
		e.Reason = http.StatusText(resp.StatusCode)
	}
	e.Status = resp.StatusCode // the body has a field of that name too
	return nil, e
}

// UnmarshalJSON reads the API's Status object.
func (e *Error) UnmarshalJSON(b []byte) error {
	var s struct{ Reason, Message string }
	err := json.Unmarshal(b, &s)
	e.Reason, e.Message = s.Reason, s.Message
	return err
}

func (c *Client) get(ctx context.Context, path string, q url.Values, into any) error {
	body, err := c.do(ctx, http.MethodGet, path, q, "", nil)
	if err != nil {
		return err
	}
	defer body.Close()
	return json.NewDecoder(body).Decode(into)
}

// kinds are the objects the platform handles, with the path of their API and their plural.
var kinds = map[string][2]string{
	"Namespace": {"/api/v1", "namespaces"}, "Secret": {"/api/v1", "secrets"}, "Service": {"/api/v1", "services"}, "Pod": {"/api/v1", "pods"},
	"ResourceQuota": {"/api/v1", "resourcequotas"}, "LimitRange": {"/api/v1", "limitranges"}, "PersistentVolumeClaim": {"/api/v1", "persistentvolumeclaims"},
	"RoleBinding": {"/apis/rbac.authorization.k8s.io/v1", "rolebindings"}, "Deployment": {"/apis/apps/v1", "deployments"},
	"NetworkPolicy": {"/apis/networking.k8s.io/v1", "networkpolicies"}, "Ingress": {"/apis/networking.k8s.io/v1", "ingresses"},
	"CronJob": {"/apis/batch/v1", "cronjobs"}, "Job": {"/apis/batch/v1", "jobs"},
}

// address is the path of an object, or of every object of a kind when name is "".
func address(kind, namespace, name string) string {
	k, ok := kinds[kind]
	if !ok {
		panic("kube: unknown kind " + kind)
	}
	p := k[0]
	if namespace != "" && kind != "Namespace" {
		p += "/namespaces/" + url.PathEscape(namespace)
	}
	p += "/" + k[1]
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	return p
}

// Apply creates or updates objects, in order (server-side apply, and our fields win).
func (c *Client) Apply(ctx context.Context, objects []any) error {
	for _, o := range objects {
		m := o.(map[string]any)
		meta := m["metadata"].(map[string]any)
		ns, _ := meta["namespace"].(string)
		body, err := pyjson.Marshal(m, pyjson.Default)
		if err != nil {
			return err
		}
		resp, err := c.do(ctx, http.MethodPatch, address(m["kind"].(string), ns, meta["name"].(string)), url.Values{"fieldManager": {manager}, "force": {"true"}}, "application/apply-patch+yaml", body)
		if err != nil {
			return fmt.Errorf("%s %s: %w", m["kind"], meta["name"], err)
		}
		resp.Close()
	}
	return nil
}

// Delete removes an object and what belongs to it. One that isn't there is fine.
func (c *Client) Delete(ctx context.Context, kind, namespace, name string) error {
	if name == "" {
		return errors.New("kube: delete needs a name") // without one the path means every object
	}
	body, err := c.do(ctx, http.MethodDelete, address(kind, namespace, name), nil, "application/json", []byte(`{"propagationPolicy":"Background"}`))
	if IsMissing(err) {
		return nil
	}
	if err == nil {
		body.Close()
	}
	return err
}

func (c *Client) DeleteNamespace(ctx context.Context, name string) error {
	return c.Delete(ctx, "Namespace", "", name)
}

// VolumePhase is the state of a volume claim: Pending, Bound or Lost, or "" when there is none.
func (c *Client) VolumePhase(ctx context.Context, namespace, name string) (string, error) {
	var v struct{ Status struct{ Phase string } }
	err := c.get(ctx, address("PersistentVolumeClaim", namespace, name), nil, &v)
	if IsMissing(err) {
		return "", nil
	}
	return v.Status.Phase, err
}

// AppNamespaces are the namespaces of apps that exist.
func (c *Client) AppNamespaces(ctx context.Context) (map[string]bool, error) {
	var l list[struct{ Metadata meta }]
	if err := c.get(ctx, address("Namespace", "", ""), url.Values{"labelSelector": {"picopaas.io/app-id"}}, &l); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, n := range l.Items {
		out[n.Metadata.Name] = true
	}
	return out, nil
}

type list[T any] struct{ Items []T }

type meta struct {
	Name, Namespace, UID                 string
	Labels                               map[string]string
	Generation                           int64
	CreationTimestamp, DeletionTimestamp stamp
}

// stamp is a time as the API writes it. Equal clocks give comparable strings.
type stamp string

func (s stamp) time() time.Time {
	t, err := time.Parse(time.RFC3339, string(s))
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// firstTime returns the first of the times that is set.
func firstTime(all ...stamp) time.Time {
	for _, s := range all {
		if t := s.time(); !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}
