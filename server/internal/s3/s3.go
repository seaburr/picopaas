// Package s3 is a client for the few S3 calls the platform makes, for DigitalOcean Spaces and Garage. It signs with
// Signature Version 4.
package s3

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	algorithm = "AWS4-HMAC-SHA256"
	unsigned  = "UNSIGNED-PAYLOAD"
	stampForm = "20060102T150405Z"
	batchMax  = 1000 // objects in one listing and in one delete
)

// Client signs with one key.
type Client struct {
	Endpoint, Region string // Endpoint is a URL without a path
	KeyID, Secret    string
	PathStyle        bool // ENDPOINT/BUCKET/KEY instead of BUCKET.ENDPOINT/KEY
	HTTP             *http.Client
	Now              func() time.Time // for tests
}

// Error is an answer that isn't a success.
type Error struct {
	Status        int
	Code, Message string
}

func (e *Error) Error() string { return fmt.Sprintf("s3: %d %s: %.200s", e.Status, e.Code, e.Message) }

// escape encodes everything but unreserved characters, as the signature wants it.
func escape(s string) string {
	var b strings.Builder
	for i := range len(s) {
		if c := s[i]; c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func escapePath(key string) string { return strings.ReplaceAll(escape(key), "%2F", "/") }

func query(q map[string]string) string {
	parts := make([]string, 0, len(q))
	for _, k := range slices.Sorted(maps.Keys(q)) {
		parts = append(parts, escape(k)+"="+escape(q[k]))
	}
	return strings.Join(parts, "&")
}

// address returns the host and the encoded path of an object, a bucket (key "") or the service (bucket "").
func (c *Client) address(bucket, key string) (scheme, host, path string, err error) {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Host == "" {
		return "", "", "", fmt.Errorf("s3: %q is no endpoint", c.Endpoint)
	}
	path = "/" + escapePath(key)
	host = u.Host
	if port := u.Port(); u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80" {
		host = u.Hostname()
	}
	switch {
	case bucket == "":
	case c.PathStyle && key == "":
		path = "/" + bucket
	case c.PathStyle:
		path = "/" + bucket + path
	default:
		host = bucket + "." + host
	}
	return u.Scheme, host, path, nil
}

func mac(key []byte, text string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(text))
	return m.Sum(nil)
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (c *Client) scope(now time.Time) string {
	return now.Format("20060102") + "/" + c.Region + "/s3/aws4_request"
}

// sign returns the signature of a request; headers has lower-case names.
func (c *Client) sign(now time.Time, method, path, query string, headers map[string]string, payload string) (signed, signature string) {
	names := slices.Sorted(maps.Keys(headers))
	signed = strings.Join(names, ";")
	var b strings.Builder
	b.WriteString(method + "\n" + path + "\n" + query + "\n")
	for _, n := range names {
		b.WriteString(n + ":" + strings.TrimSpace(headers[n]) + "\n")
	}
	b.WriteString("\n" + signed + "\n" + payload)
	text := algorithm + "\n" + now.Format(stampForm) + "\n" + c.scope(now) + "\n" + digest([]byte(b.String()))
	k := []byte("AWS4" + c.Secret)
	for part := range strings.SplitSeq(c.scope(now), "/") {
		k = mac(k, part)
	}
	return signed, hex.EncodeToString(mac(k, text))
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

// Presign returns a URL that does one thing with one object until it expires: GET, or PUT of exactly size bytes.
func (c *Client) Presign(method, bucket, key string, size int64, expires time.Duration) (string, error) {
	return c.presign(method, bucket, key, "", size, expires)
}

// PresignFile is a Presign for GET that has browsers save the object under a name.
func (c *Client) PresignFile(bucket, key, name string, expires time.Duration) (string, error) {
	return c.presign(http.MethodGet, bucket, key, `attachment; filename="`+name+`"`, 0, expires)
}

func (c *Client) presign(method, bucket, key, disposition string, size int64, expires time.Duration) (string, error) {
	scheme, host, path, err := c.address(bucket, key)
	if err != nil {
		return "", err
	}
	now, headers := c.now(), map[string]string{"host": host}
	if method == http.MethodPut {
		headers["content-length"] = strconv.FormatInt(size, 10)
	}
	parts := map[string]string{"X-Amz-Algorithm": algorithm, "X-Amz-Credential": c.KeyID + "/" + c.scope(now), "X-Amz-Date": now.Format(stampForm),
		"X-Amz-Expires": strconv.Itoa(int(expires.Seconds())), "X-Amz-SignedHeaders": strings.Join(slices.Sorted(maps.Keys(headers)), ";")}
	if disposition != "" {
		parts["response-content-disposition"] = disposition
	}
	q := query(parts)
	_, signature := c.sign(now, method, path, q, headers, unsigned)
	return scheme + "://" + host + path + "?" + q + "&X-Amz-Signature=" + signature, nil
}

func (c *Client) do(ctx context.Context, method, bucket, key string, q map[string]string, extra map[string]string, body []byte, into any) error {
	scheme, host, path, err := c.address(bucket, key)
	if err != nil {
		return err
	}
	now, sum, qs := c.now(), digest(body), query(q)
	headers := map[string]string{"host": host, "x-amz-date": now.Format(stampForm), "x-amz-content-sha256": sum}
	maps.Copy(headers, extra)
	signed, signature := c.sign(now, method, path, qs, headers, sum)
	to := scheme + "://" + host + path
	if qs != "" {
		to += "?" + qs
	}
	r, err := http.NewRequestWithContext(ctx, method, to, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range headers {
		if k != "host" {
			r.Header.Set(k, v)
		}
	}
	r.Header.Set("Authorization", algorithm+" Credential="+c.KeyID+"/"+c.scope(now)+", SignedHeaders="+signed+", Signature="+signature)
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		e := &Error{}
		_ = xml.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(e) // some answers have no body
		e.Status, e.Code = resp.StatusCode, cmp.Or(e.Code, strconv.Itoa(resp.StatusCode))
		return e
	}
	if into == nil {
		return nil
	}
	return xml.NewDecoder(resp.Body).Decode(into)
}

// Buckets are the names of the key's buckets.
func (c *Client) Buckets(ctx context.Context) ([]string, error) {
	var out struct {
		Names []string `xml:"Buckets>Bucket>Name"`
	}
	err := c.do(ctx, http.MethodGet, "", "", nil, nil, nil, &out)
	return out.Names, err
}

// CreateBucket makes a private bucket.
func (c *Client) CreateBucket(ctx context.Context, bucket string) error {
	return c.do(ctx, http.MethodPut, bucket, "", nil, map[string]string{"x-amz-acl": "private"}, nil, nil)
}

// DeleteBucket deletes an empty bucket.
func (c *Client) DeleteBucket(ctx context.Context, bucket string) error {
	return c.do(ctx, http.MethodDelete, bucket, "", nil, nil, nil, nil)
}

// Object is a file in a bucket.
type Object struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// Folders are the names right under a prefix, which ends in a slash.
func (c *Client) Folders(ctx context.Context, bucket, prefix string) (names []string, err error) {
	for after := ""; ; {
		q := map[string]string{"list-type": "2", "max-keys": strconv.Itoa(batchMax), "delimiter": "/", "prefix": prefix}
		if after != "" {
			q["continuation-token"] = after
		}
		var out struct {
			CommonPrefixes        []struct{ Prefix string }
			IsTruncated           bool
			NextContinuationToken string
		}
		if err := c.do(ctx, http.MethodGet, bucket, "", q, nil, nil, &out); err != nil {
			return nil, err
		}
		for _, p := range out.CommonPrefixes {
			names = append(names, strings.Trim(strings.TrimPrefix(p.Prefix, prefix), "/"))
		}
		if after = out.NextContinuationToken; !out.IsTruncated || after == "" {
			return names, nil
		}
	}
}

// Upload is one in parts that hasn't been completed.
type Upload struct {
	Key, UploadID string
	Initiated     time.Time
}

// UnmarshalXML reads the API's names.
func (u *Upload) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var raw struct {
		Key       string
		UploadID  string `xml:"UploadId"`
		Initiated time.Time
	}
	err := d.DecodeElement(&raw, &start)
	*u = Upload(raw)
	return err
}

// Uploads returns the first thousand unfinished uploads whose keys start with prefix.
func (c *Client) Uploads(ctx context.Context, bucket, prefix string) ([]Upload, error) {
	var out struct{ Upload []Upload }
	err := c.do(ctx, http.MethodGet, bucket, "", map[string]string{"uploads": "", "prefix": prefix, "max-uploads": strconv.Itoa(batchMax)}, nil, nil, &out)
	return out.Upload, err
}

// Abort drops the parts of an unfinished upload.
func (c *Client) Abort(ctx context.Context, bucket string, u Upload) error {
	return c.do(ctx, http.MethodDelete, bucket, u.Key, map[string]string{"uploadId": u.UploadID}, nil, nil, nil)
}

// List returns up to a thousand objects whose keys start with prefix, and what to pass as after for the next ones: "" at
// the end.
func (c *Client) List(ctx context.Context, bucket, prefix, after string) (objects []Object, next string, err error) {
	q := map[string]string{"list-type": "2", "max-keys": strconv.Itoa(batchMax), "encoding-type": "url"} // XML can't hold every key
	if prefix != "" {
		q["prefix"] = prefix
	}
	if after != "" {
		q["continuation-token"] = after
	}
	var out struct {
		Contents              []Object
		IsTruncated           bool
		NextContinuationToken string
		EncodingType          string
	}
	if err := c.do(ctx, http.MethodGet, bucket, "", q, nil, nil, &out); err != nil {
		return nil, "", err
	}
	if out.EncodingType == "url" {
		for i := range out.Contents {
			if k, err := url.QueryUnescape(out.Contents[i].Key); err == nil {
				out.Contents[i].Key = k
			}
		}
	}
	if !out.IsTruncated {
		return out.Contents, "", nil
	}
	if out.NextContinuationToken == "" { // asking again would start over
		return nil, "", fmt.Errorf("s3: the list of %s goes on, but not where", bucket)
	}
	return out.Contents, out.NextContinuationToken, nil
}

// Delete removes up to a thousand objects and returns how many it couldn't.
func (c *Client) Delete(ctx context.Context, bucket string, objects []Object) (failed int, err error) {
	type key struct{ Key string }
	var in struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ Delete"`
		Object  []key
		Quiet   bool
	}
	in.Quiet = true
	for _, o := range objects {
		in.Object = append(in.Object, key{o.Key})
	}
	body, err := xml.Marshal(in)
	if err != nil {
		return 0, err
	}
	sum := binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE(body)) // the API asks for a checksum here
	var out struct{ Error []struct{ Key string } }
	err = c.do(ctx, http.MethodPost, bucket, "", map[string]string{"delete": ""}, map[string]string{"x-amz-checksum-crc32": base64.StdEncoding.EncodeToString(sum), "x-amz-sdk-checksum-algorithm": "CRC32"}, body, &out)
	return len(out.Error), err
}
