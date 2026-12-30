// Command cluster serves the Kubernetes objects of a file, for the comparison of the two servers: cluster ADDRESS FILE.
package main

import (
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
		"/apis":    `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`,
		"/api/v1": `{"kind":"APIResourceList","groupVersion":"v1","resources":[` +
			`{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["get","list"]}]}`,
	} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})
	}
	mux.Handle("/", s.Cluster())
	srv := &http.Server{Addr: os.Args[1], Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
