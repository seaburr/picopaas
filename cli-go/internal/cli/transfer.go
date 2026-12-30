package cli

import (
	"cmp"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/seaburr/picopaas/cli/internal/py"
)

// open sends one request to a storage link. The link is signed and belongs to another service, so the API key stays out.
func (c *cli) open(method, link string, body *os.File, size int64, headers obj) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		r = body
	}
	req, err := http.NewRequest(method, link, r)
	if err != nil {
		return nil, err
	}
	c.addHeaders(req)
	for _, h := range headers {
		if v := py.Str(h.V); strings.EqualFold(h.K, "Host") {
			req.Host = v
		} else {
			req.Header.Set(h.K, v)
		}
	}
	req.ContentLength = size
	return c.newHTTP(0).Do(req)
}

// download saves a storage link as a file and returns its size in MB.
func (c *cli) download(link, path, refused string) string {
	failed := func(err error) {
		class, _ := explain(err)
		fail("Download failed (%s). Try again.", class)
	}
	resp, err := c.open("GET", link, nil, 0, nil)
	if err != nil {
		failed(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		fail(refused, resp.StatusCode)
	}
	f, err := os.Create(path)
	if err != nil {
		fail("Can't write %s: %s.", path, reason(err))
	}
	n, err := io.Copy(f, decoded(resp))
	closed := f.Close()
	if disk := (*os.PathError)(nil); errors.As(cmp.Or(err, closed), &disk) {
		fail("Can't write %s: %s.", path, reason(disk))
	}
	if err != nil {
		failed(err)
	}
	return mb(py.Float(n))
}

func storageUpload(c *cli, args args) int {
	a, path := c.findApp(args.str("name")), args.str("file")
	info, err := os.Stat(path)
	if err != nil {
		fail("Can't read %s: %s", path, capital(reason(err)))
	}
	if info.Size() == 0 {
		fail("%s is empty; nothing to upload.", path)
	}
	key := cmp.Or(args.str("key"), baseName(path))
	link := c.obj("POST", a.path("/storage/presign"), body("method", "PUT", "key", key, "content_length", py.Int(strconv.FormatInt(info.Size(), 10))))
	f, err := os.Open(path)
	if err == nil && info.IsDir() {
		err = errors.New("it's a directory")
	}
	if err != nil {
		fail("Can't read %s: %s", path, capital(reason(err)))
	}
	resp, err := c.open("PUT", link.str("url"), f, info.Size(), link.obj("headers"))
	if err != nil {
		class, _ := explain(err)
		fail("Upload failed (%s). Request a new link by running the command again.", class)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		fail("Upload was rejected by the storage service (%d). The link may have expired or the file size changed; try again.", resp.StatusCode)
	}
	if v, ok := py.Obj(link).Get("key"); ok {
		key = py.Str(v)
	}
	c.print("Uploaded %s (%s MB) to %s's bucket as %s.", path, mb(py.Float(info.Size())), a.name(), key)
	return 0
}

func storageDownload(c *cli, args args) int {
	a, key := c.findApp(args.str("name")), args.str("key")
	link := c.obj("POST", a.path("/storage/presign"), body("method", "GET", "key", key))
	path := cmp.Or(args.str("output"), baseName(strings.TrimRight(key, "/")), "download")
	size := c.download(link.str("url"), path, "No such object, or the link was rejected (%d). Check the key.")
	c.print("Downloaded %s (%s MB) to %s.", key, size, path)
	return 0
}

func storageDelete(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	req := body("prefix", args.str("prefix"))
	if args.on("all") {
		req = body("all", true)
	}
	r := c.obj("POST", a.path("/storage/delete"), req)
	c.print("Deleted %s objects from %s's bucket (%s MB left).", r.str("deleted"), a.name(), r.mb("size_bytes"))
	if r.has("truncated") {
		c.print("More objects remain. Run the command again to continue.")
	}
	if r.has("over_quota") {
		c.print("The bucket is still over its cap, so it stays read-only.")
	} else {
		c.print("Writes are restored; the app restarts to pick up the new keys.")
	}
	return 0
}
