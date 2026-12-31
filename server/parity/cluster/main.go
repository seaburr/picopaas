// Command cluster serves the Kubernetes objects of a file, and stands in for GitHub and the model, for the comparison of the two
// servers: cluster ADDRESS FILE.
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/seaburr/picopaas/server/internal/servicetest"
)

func main() {
	s, err := servicetest.Load(os.Args[2])
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	// Python's client asks which kinds there are before it asks for objects; Go's doesn't
	for path, body := range map[string]string{
		"/version": `{"major":"1","minor":"34"}`,
		"/api":     `{"kind":"APIVersions","versions":["v1"]}`,
		"/apis": `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"batch","versions":[{"groupVersion":"batch/v1","version":"v1"}],` +
			`"preferredVersion":{"groupVersion":"batch/v1","version":"v1"}}]}`,
		"/apis/batch/v1": `{"kind":"APIResourceList","groupVersion":"batch/v1","resources":[` +
			`{"name":"jobs","singularName":"job","namespaced":true,"kind":"Job","verbs":["get","list","patch","delete"]},` +
			`{"name":"cronjobs","singularName":"cronjob","namespaced":true,"kind":"CronJob","verbs":["get","list","patch","delete"]}]}`,
		"/api/v1": `{"kind":"APIResourceList","groupVersion":"v1","resources":[` +
			`{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["get","list"]},` +
			`{"name":"resourcequotas","singularName":"resourcequota","namespaced":true,"kind":"ResourceQuota","verbs":["get","list","patch"]}]}`,
	} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})
	}
	k := s.Cluster()
	mux.Handle("/", k)
	mux.HandleFunc("GET /all", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(k.All()) }) // what is in it by now
	out := servicetest.NewOutside()
	mux.Handle("/github/", out)
	mux.Handle("/model/", out)
	mux.HandleFunc("GET /asked", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(out.Asked()) })
	srv := &http.Server{Addr: os.Args[1], Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
