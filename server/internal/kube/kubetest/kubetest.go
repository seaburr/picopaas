// Package kubetest is a Kubernetes API for tests: it keeps the objects it is given and lists them. It runs no pods.
package kubetest

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Object is an object as JSON has it.
type Object = map[string]any

// Server is the API. Its fields may be changed between requests.
type Server struct {
	URL string

	mu      sync.Mutex
	objects map[string]Object // by path
	logs    map[string]string
	calls   []string
	fail    func(method, path string) int
}

// With returns a server with these objects by path and these logs by "namespace/pod/container/whether it is the previous one".
func With(objects map[string]Object, logs map[string]string) *Server {
	s := &Server{objects: map[string]Object{}, logs: map[string]string{}}
	maps.Copy(s.objects, objects)
	maps.Copy(s.logs, logs)
	return s
}

// New starts a server for the time of a test.
func New(t testing.TB) *Server {
	s := With(nil, nil)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Put stores an object at the path of its API, such as "/api/v1/namespaces/app-1/pods/x".
func (s *Server) Put(path string, o Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[path] = o
}

// Remove deletes the object at path and everything below.
func (s *Server) Remove(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(path)
}

func (s *Server) remove(path string) (found bool) {
	for p := range s.objects {
		if p == path || strings.HasPrefix(p, path+"/") || strings.HasPrefix(path, "/api/v1/namespaces/") && strings.Count(path, "/") == 4 && strings.Contains(p, strings.TrimPrefix(path, "/api/v1")+"/") {
			delete(s.objects, p)
			found = true
		}
	}
	return found
}

// Get returns the object at path, or nil.
func (s *Server) Get(path string) Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects[path]
}

// All returns every object by path.
func (s *Server) All() map[string]Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.objects)
}

// Log sets the log of a container: the current one, or the one before its last restart.
func (s *Server) Log(namespace, pod, container string, previous bool, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs[namespace+"/"+pod+"/"+container+"/"+strconv.FormatBool(previous)] = text
}

// Fail makes f decide about every request: it returns the status to refuse with, or 0.
func (s *Server) Fail(f func(method, path string) int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = f
}

// Calls returns the requests that change something since the last call, as "METHOD path".
func (s *Server) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.calls
	s.calls = nil
	return out
}

func selected(o Object, label, field string) bool {
	if name, ok := strings.CutPrefix(field, "involvedObject.name="); ok {
		of, _ := o["involvedObject"].(Object)
		return of["name"] == name
	}
	if label == "" {
		return true
	}
	meta, _ := o["metadata"].(Object)
	labels, _ := meta["labels"].(Object)
	k, v, exact := strings.Cut(label, "=")
	got, ok := labels[k]
	return ok && (!exact || got == v)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, q := r.URL.Path, r.URL.Query()
	refuse := func(status int, reason string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(Object{"kind": "Status", "reason": reason, "message": "refused by the test", "code": status, "status": "Failure"})
	}
	if !strings.HasSuffix(path, "/log") {
		w.Header().Set("Content-Type", "application/json")
	}
	if r.Method != http.MethodGet {
		s.calls = append(s.calls, r.Method+" "+path)
	}
	if s.fail != nil {
		if status := s.fail(r.Method, path); status != 0 {
			refuse(status, "Refused")
			return
		}
	}
	switch r.Method {
	case http.MethodPost:
		var o Object
		if json.NewDecoder(r.Body).Decode(&o) != nil {
			refuse(http.StatusBadRequest, "BadRequest")
			return
		}
		meta, _ := o["metadata"].(Object)
		name, _ := meta["name"].(string)
		if _, there := s.objects[path+"/"+name]; there {
			refuse(http.StatusConflict, "AlreadyExists")
			return
		}
		s.objects[path+"/"+name] = o
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(o)
	case http.MethodPatch:
		var o Object
		if q.Get("fieldManager") == "" || q.Get("force") != "true" || r.Header.Get("Content-Type") != "application/apply-patch+yaml" || json.NewDecoder(r.Body).Decode(&o) != nil {
			refuse(http.StatusBadRequest, "BadRequest")
			return
		}
		if status, ok := s.objects[path]["status"]; ok && o["status"] == nil { // that belongs to the cluster
			o["status"] = status
		}
		s.objects[path] = o
		_ = json.NewEncoder(w).Encode(o)
	case http.MethodDelete:
		if !s.remove(path) {
			refuse(http.StatusNotFound, "NotFound")
			return
		}
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
	case http.MethodGet:
		if p, ok := strings.CutSuffix(path, "/log"); ok {
			at := strings.Split(p, "/") // /api/v1/namespaces/NS/pods/NAME
			text, ok := s.logs[at[4]+"/"+at[6]+"/"+q.Get("container")+"/"+strconv.FormatBool(q.Get("previous") == "true")]
			if !ok {
				refuse(http.StatusBadRequest, "BadRequest")
				return
			}
			lines := strings.SplitAfter(text, "\n")
			if lines[len(lines)-1] == "" {
				lines = lines[:len(lines)-1]
			}
			if n, err := strconv.Atoi(q.Get("tailLines")); err == nil && len(lines) > n {
				lines = lines[len(lines)-n:]
			}
			_, _ = io.WriteString(w, strings.Join(lines, ""))
			return
		}
		if o, ok := s.objects[path]; ok {
			_ = json.NewEncoder(w).Encode(o)
			return
		}
		at := strings.LastIndex(path, "/")
		plural, api, everywhere := path[at:], path[:at], !strings.Contains(path, "/namespaces/")
		if !everywhere && strings.Count(path, "/") == 4 && strings.HasPrefix(path, "/api/v1/") || everywhere && path != "/api/v1/namespaces" && !listable(plural) {
			refuse(http.StatusNotFound, "NotFound")
			return
		}
		if !everywhere && !listable(plural) {
			refuse(http.StatusNotFound, "NotFound")
			return
		}
		var names []string
		for p, o := range s.objects {
			i := strings.LastIndex(p, "/")
			in := p[:i] == path || everywhere && strings.HasPrefix(p, api+"/namespaces/") && strings.HasSuffix(p[:i], plural) && strings.Count(p[len(api):], "/") == 4
			if in && selected(o, q.Get("labelSelector"), q.Get("fieldSelector")) {
				names = append(names, p)
			}
		}
		if len(names) == 0 && strings.HasPrefix(path, "/apis/metrics.k8s.io/") { // most clusters have none
			refuse(http.StatusNotFound, "NotFound")
			return
		}
		slices.Sort(names)
		items := make([]Object, len(names))
		for i, n := range names {
			items[i] = s.objects[n]
		}
		_ = json.NewEncoder(w).Encode(Object{"kind": "List", "apiVersion": "v1", "metadata": Object{}, "items": items})
	default:
		refuse(http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func listable(plural string) bool {
	return slices.Contains([]string{"/pods", "/nodes", "/events", "/namespaces", "/deployments", "/jobs", "/cronjobs", "/secrets", "/services", "/ingresses", "/networkpolicies"}, plural)
}
