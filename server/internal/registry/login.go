package registry

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Hub is what people call Docker Hub. Its registry answers under another name.
const Hub = "docker.io"

// Login is an account at one registry. Nothing that is logged or answered may have its token.
type Login struct{ User, Token string }

func (l *Login) basic() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(l.User+":"+l.Token))
}

func (l *Login) String() string { return l.User }

// Host is the registry an image comes from, or "" for what is no image reference.
func Host(ref string) string {
	host, _, _, err := parse(ref)
	switch {
	case err != nil:
		return ""
	case host == dockerHub:
		return Hub
	}
	return strings.ToLower(host)
}

// PullConfig is what a node needs to pull from host with l: the content of a kubernetes.io/dockerconfigjson secret.
func PullConfig(host string, l *Login) (string, error) {
	names := []string{host}
	if host == Hub { // nodes look it up under one of these, depending on how the image is written
		names = []string{"https://index.docker.io/v1/", dockerHub, "registry.hub.docker.com"}
	}
	type auth struct {
		User  string `json:"username"`
		Token string `json:"password"`
		Auth  string `json:"auth"`
	}
	auths := map[string]auth{}
	for _, n := range names {
		auths[n] = auth{l.User, l.Token, strings.TrimPrefix(l.basic(), "Basic ")}
	}
	doc, err := json.Marshal(map[string]any{"auths": auths})
	return string(doc), err
}

// wantsPassword reports whether a registry asks for the user name and token with each request instead of handing out tokens.
func wantsPassword(h http.Header) bool {
	basic := false
	for _, v := range h.Values("WWW-Authenticate") {
		scheme, _, _ := strings.Cut(strings.TrimSpace(v), " ")
		if strings.EqualFold(scheme, "bearer") {
			return false
		}
		basic = basic || strings.EqualFold(scheme, "basic")
	}
	return basic
}

// refused is the error for an answer other than 200. Only some of them say something about the image or the login.
func refused(what string, status int) error {
	if status == http.StatusTooManyRequests || status >= 500 {
		return fmt.Errorf("%s: HTTP %d", what, status)
	}
	return fmt.Errorf("%w: %s: HTTP %d", ErrNoImage, what, status)
}
