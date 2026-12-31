package kaisen

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// The image service (app/imgproc, which stays in Python) decodes an image and writes it anew, without metadata. It runs in a pod
// of its own that has no secrets, because decoders have bugs. What it answers isn't trusted either.

const (
	maxImage     = 8 << 20
	maxSVG       = 512 << 10
	imageTimeout = 15 * time.Second
	imagesAtOnce = 2
)

// Image is a freshly written image. Notes say in plain words what was changed.
type Image struct {
	MIME          string
	Data          []byte
	Width, Height *int64
	Notes         []string
}

// ImageError is why the service has no image for us. Code is one of its few classes.
type ImageError struct{ Code, Text string }

func (e *ImageError) Error() string { return e.Text }

var errNoImages = &ImageError{"unavailable", "Image processing isn't available right now. Try again in a minute."}

// ImageService processes an image; family is "raster" or "svg".
type ImageService interface {
	Process(ctx context.Context, data []byte, family string) (*Image, error)
}

// ImagePod asks the service at this address.
type ImagePod string

var imageClient = &http.Client{
	Transport:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: imageTimeout}).DialContext, IdleConnTimeout: time.Minute},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (at ImagePod) Process(ctx context.Context, data []byte, family string) (*Image, error) {
	ctx, cancel := context.WithTimeout(ctx, imageTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, string(at)+"/process?hint="+url.QueryEscape(family), bytes.NewReader(data))
	if err != nil {
		return nil, errNoImages
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := imageClient.Do(req)
	var body []byte
	if err == nil {
		defer resp.Body.Close()
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxImage+1))
	}
	switch late := net.Error(nil); {
	case errors.As(err, &late) && late.Timeout():
		return nil, &ImageError{"timeout", "That file took too long to process."}
	case err != nil:
		return nil, errNoImages
	case len(body) > maxImage:
		return nil, &ImageError{"too_big", "That image is still too large after processing."}
	case resp.StatusCode != http.StatusOK:
		return nil, imageRefusal(body)
	}
	out := &Image{MIME: resp.Header.Get("X-Mime"), Data: body, Notes: []string{}}
	for name, to := range map[string]**int64{"X-Width": &out.Width, "X-Height": &out.Height} {
		if v := resp.Header.Get(name); v != "" {
			n, err := strconv.ParseInt(v, 10, 32)
			if err != nil {
				return nil, errNoImages
			}
			*to = &n
		}
	}
	if v := resp.Header.Values("X-Notes"); len(v) > 0 {
		notes, err := pyjson.UnmarshalText(v[0])
		list, ok := notes.([]any)
		if err != nil || !ok {
			return nil, errNoImages
		}
		for _, n := range list[:min(10, len(list))] {
			out.Notes = append(out.Notes, clip(show(n), 200, ""))
		}
	}
	return out, nil
}

// imageRefusal reads {"code": ..., "message": ...}.
func imageRefusal(body []byte) error {
	v, err := pyjson.UnmarshalText(string(body[:min(2000, len(body))]))
	o, ok := v.(pyjson.Obj)
	code, hasCode := o.Get("code")
	text, hasText := o.Get("message")
	if err != nil || !ok || !hasCode || !hasText {
		return errNoImages
	}
	out := &ImageError{show(code), clip(show(text), 300, "")}
	switch out.Code {
	case "unsupported", "corrupt", "too_big", "animated", "timeout", "busy":
	default:
		out.Code = "corrupt"
	}
	return out
}

// valid checks what the service wrote before anybody stores it.
func (i *Image) valid(family string) bool {
	switch {
	case (family == "svg") != (i.MIME == "image/svg+xml") || len(i.Data) == 0 || len(i.Data) > maxImage:
		return false
	case i.MIME == "image/svg+xml":
		return bytes.HasPrefix(i.Data, []byte("<svg ")) && len(i.Data) <= maxSVG
	case i.MIME == "image/png":
		return bytes.HasPrefix(i.Data, png)
	case i.MIME == "image/jpeg":
		return bytes.HasPrefix(i.Data, jpeg)
	}
	return i.MIME == "image/webp" && webp(i.Data)
}

// Images asks an image service, for a few people at a time: it works on one image after another.
type Images struct {
	Service ImageService
	busy    atomic.Int32
}

// Clean returns an image that is safe to store, and its extension.
func (s *Images) Clean(ctx context.Context, data []byte, family string) (*Image, string, error) {
	defer s.busy.Add(-1)
	if s.busy.Add(1) > imagesAtOnce {
		return nil, "", &Refused{503, "Image processing is busy. Try again in a moment.", "busy"}
	}
	out, err := s.Service.Process(ctx, data, family)
	var no *ImageError
	if errors.As(err, &no) {
		status, reason := 422, "busy"
		switch no.Code {
		case "unsupported":
			status, reason = 415, "type"
		case "corrupt":
			reason = "corrupt"
		case "too_big", "animated":
			reason = "bomb"
		case "timeout":
			status = 504
		case "busy", "unavailable":
			status = 503
		}
		return nil, "", &Refused{status, no.Text, reason}
	}
	if err != nil {
		return nil, "", err
	}
	if !out.valid(family) {
		return nil, "", &Refused{422, "That image couldn't be processed.", "corrupt"}
	}
	return out, extensions[out.MIME], nil
}

// Upload is a file on its way in.
type Upload struct {
	Kind, Filename string
	Data           []byte
}

// Check looks at an upload, has an image written anew, and returns what to store, with what the image service changed. blocked
// says whether a hash is refused.
func (s *Images) Check(ctx context.Context, u Upload, blocked func(hash string) (bool, error)) (*Asset, []string, error) {
	a := &Asset{Kind: u.Kind, Original: CleanName(u.Filename), Received: Hash(u.Data)}
	if no, err := blocked(a.Received); err != nil {
		return nil, nil, err
	} else if no {
		return nil, nil, Blocked()
	}
	family, ext, err := Sniff(u.Data, u.Kind, u.Filename)
	if err != nil {
		return nil, nil, err
	}
	text := ""
	if family == "text" {
		text, err = PlainText(u.Data)
	} else if family == "svg" {
		text = strings.ToValidUTF8(string(u.Data), "\uFFFD")
	}
	if err != nil {
		return nil, nil, err
	}
	if hit := Scan(text, false); hit != nil {
		return nil, nil, &Refused{422, hit.InUpload(), "secret"}
	}
	notes := []string{}
	if a.MIME, a.Ext, a.Data = "text/plain", ext, u.Data; family != "text" {
		image, ext, err := s.Clean(ctx, u.Data, family)
		if err != nil {
			return nil, nil, err
		}
		a.MIME, a.Ext, a.Data, notes = image.MIME, ext, image.Data, image.Notes
		for from, to := range map[*int64]*sql.NullInt64{image.Width: &a.Width, image.Height: &a.Height} {
			if from != nil {
				to.Int64, to.Valid = *from, true
			}
		}
	}
	a.Size, a.SHA256 = int64(len(a.Data)), Hash(a.Data)
	if family != "text" {
		if no, err := blocked(a.SHA256); err != nil {
			return nil, nil, err
		} else if no {
			return nil, nil, Blocked()
		}
	}
	return a, notes, nil
}
