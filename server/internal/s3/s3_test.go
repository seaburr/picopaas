package s3

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

// The platform hands these URLs to owners. boto3 signs the same ones.
func TestPresignLikePython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/presigned.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Endpoint, Region, Key, Method, File, URL string
		Path                                     bool
		Size                                     int64
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) < 40 {
		t.Fatal(len(cases), err)
	}
	for _, k := range cases {
		c := &Client{Endpoint: k.Endpoint, Region: k.Region, KeyID: "KEYID", Secret: "not-the-password", PathStyle: k.Path,
			Now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }}
		got, err := c.Presign(k.Method, "pp-1-abc123", k.Key, k.Size, 5*time.Minute)
		if k.File != "" {
			got, err = c.PresignFile("pp-1-abc123", k.Key, k.File, 5*time.Minute)
		}
		if err != nil || inOrder(got) != inOrder(strings.Replace(k.URL, ":443/", "/", 1)) { // it signs without the port but shows it
			t.Errorf("%s %q at %s:\n go     %s, %v\n python %s", k.Method, k.Key, k.Endpoint, got, err, k.URL)
		}
	}
}

// inOrder sorts the parameters of a URL: the signature covers them sorted, wherever they are.
func inOrder(u string) string {
	at, query, _ := strings.Cut(u, "?")
	return at + "?" + strings.Join(slices.Sorted(strings.SplitSeq(query, "&")), "&")
}

func answer(t *testing.T, status int, body string) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &Client{Endpoint: srv.URL, Region: "r", KeyID: "k", Secret: "not-the-password", PathStyle: true, HTTP: srv.Client()}
}

func TestList(t *testing.T) {
	page := func(extra string) string {
		return `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` + extra + `<Contents><Key>a+b%2Fc%0A</Key><Size>7</Size><LastModified>2026-01-02T03:04:05.000Z</LastModified></Contents></ListBucketResult>`
	}
	o, next, err := answer(t, 200, page("<EncodingType>url</EncodingType><IsTruncated>true</IsTruncated><NextContinuationToken>n/1</NextContinuationToken>")).List(ctx, "b", "p", "")
	if err != nil || len(o) != 1 || o[0].Key != "a b/c\n" || o[0].Size != 7 || o[0].LastModified.Year() != 2026 || next != "n/1" {
		t.Errorf("list %+v, %q, %v", o, next, err)
	}
	if o, next, err = answer(t, 200, page("<IsTruncated>false</IsTruncated>")).List(ctx, "b", "", "x"); err != nil || o[0].Key != "a+b%2Fc%0A" || next != "" {
		t.Errorf("a store that doesn't encode: %+v, %q, %v", o, next, err)
	}
	if _, _, err = answer(t, 200, page("<IsTruncated>true</IsTruncated>")).List(ctx, "b", "", ""); err == nil {
		t.Error("a list that goes on nowhere would never end")
	}
	if _, _, err = answer(t, 200, "<broken").List(ctx, "b", "", ""); err == nil {
		t.Error("took a broken list")
	}
}

func TestErrors(t *testing.T) {
	c := answer(t, 403, `<Error><Code>AccessDenied</Code><Message>no</Message></Error>`)
	err := c.CreateBucket(ctx, "b")
	if e, ok := errors.AsType[*Error](err); !ok || e.Status != 403 || e.Code != "AccessDenied" || !strings.Contains(err.Error(), "403 AccessDenied: no") {
		t.Errorf("error %v", err)
	}
	if e, _ := errors.AsType[*Error](answer(t, 500, "").DeleteBucket(ctx, "b")); e == nil || e.Code != "500" {
		t.Errorf("error without a body: %v", e)
	}
	if n, err := answer(t, 200, `<DeleteResult><Error><Key>a</Key></Error></DeleteResult>`).Delete(ctx, "b", []Object{{Key: "a"}, {Key: "b"}}); n != 1 || err != nil {
		t.Errorf("failed %d, %v", n, err)
	}
	c.Endpoint = "nowhere"
	if _, err := c.Buckets(ctx); err == nil {
		t.Error("worked without an endpoint")
	}
	if _, err := c.Presign("GET", "b", "k", 0, time.Minute); err == nil {
		t.Error("signed without an endpoint")
	}
	c.Endpoint = "http://127.0.0.1:1"
	if _, err := c.Buckets(ctx); err == nil {
		t.Error("nothing answered, and it worked")
	}
}
