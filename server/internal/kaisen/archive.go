package kaisen

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Restore points and the archives that previews and people get. Ports of app/kaisen/snapshots.py and export.py.

const (
	maxFile      = 200 << 10
	maxFiles     = 300
	maxBuild     = 5 << 20
	maxSnapshot  = 6 << 20                // compressed
	maxUnpacked  = 6*maxBuild + 64<<10    // JSON escapes can make a text six times as long
	uploadList   = ".kaisen-uploads.json" // of a bundle's binary files
	conversation = "CONVERSATION.md"
)

// ErrDamaged is a restore point that isn't what Pack would have made.
var ErrDamaged = errors.New("restore point is damaged")

// Fingerprint identifies a set of files.
func Fingerprint(files map[string]string) string {
	list := []any{}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		list = append(list, []any{p, files[p]})
	}
	b, _ := pyjson.Marshal(list, pyjson.Options{Compact: true}) // strings always work
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Pack compresses a set of files for a restore point. It returns nil when they don't fit.
func Pack(files map[string]string) []byte {
	var o pyjson.Obj
	for _, p := range slices.Sorted(maps.Keys(files)) {
		o = append(o, pyjson.KV{K: p, V: files[p]})
	}
	b, _ := pyjson.Marshal(o, pyjson.Options{})
	var out bytes.Buffer
	z := zlib.NewWriter(&out)
	_, _ = z.Write(b) // to memory
	_ = z.Close()
	if out.Len() > maxSnapshot {
		return nil
	}
	return out.Bytes()
}

// Unpack reads a restore point. A restore rewrites files, so everything is checked again, however it was stored.
func Unpack(blob []byte) (map[string]string, error) {
	z, err := zlib.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, ErrDamaged
	}
	raw, err := io.ReadAll(io.LimitReader(z, maxUnpacked+1))
	if err != nil || len(raw) > maxUnpacked || !utf8.Valid(raw) {
		return nil, ErrDamaged
	}
	v, err := pyjson.UnmarshalText(string(raw))
	o, ok := v.(pyjson.Obj)
	if err != nil || !ok && v != nil || !ok || len(o) > maxFiles {
		return nil, ErrDamaged
	}
	files, total := map[string]string{}, 0
	for _, kv := range o {
		text, ok := kv.V.(string)
		p, err := CleanPath(kv.K)
		total += len(text)
		if !ok || err != nil || p != kv.K || len(text) > maxFile || total > maxBuild {
			return nil, ErrDamaged
		}
		files[p] = text
	}
	return files, nil
}

// File is a file of an archive.
type File struct {
	Path string
	Data []byte
}

// Archive packs files into a tar.gz under one folder. The same files at the same time give the same bytes. When there are
// uploads, a list of them with their hashes comes along.
func Archive(slug string, files, uploads []File, at time.Time) ([]byte, error) {
	all := slices.Concat(files, uploads)
	if len(uploads) > 0 {
		var list pyjson.Obj
		for _, f := range uploads {
			sum := sha256.Sum256(f.Data)
			list = append(list, pyjson.KV{K: f.Path, V: pyjson.Obj{{K: "sha256", V: hex.EncodeToString(sum[:])}, {K: "size", V: len(f.Data)}}})
		}
		b, err := pyjson.Marshal(list, pyjson.Sorted)
		if err != nil {
			return nil, err
		}
		all = append(all, File{uploadList, b})
	}
	slices.SortStableFunc(all, func(a, b File) int { return cmp.Compare(a.Path, b.Path) })
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	z.ModTime = at
	t := tar.NewWriter(z)
	for _, f := range all {
		p, err := CleanPath(f.Path) // stored names aren't trusted
		if err == nil {
			err = t.WriteHeader(&tar.Header{Name: slug + "/" + p, Size: int64(len(f.Data)), Mode: 0o644, ModTime: at, Format: tar.FormatPAX})
		}
		if err == nil {
			_, err = t.Write(f.Data)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := t.Close(); err != nil {
		return nil, err
	}
	err := z.Close()
	return out.Bytes(), err
}

// between is the text of the first <tag> block.
func between(s, tag string) (string, bool) {
	_, s, ok := strings.Cut(s, "<"+tag+">\n")
	if !ok {
		return "", false
	}
	// the block may be empty, and then its line break ends the tag before it
	return cutBefore(s, "\n</"+tag+">")
}

func cutBefore(s, end string) (string, bool) {
	before, _, ok := strings.Cut(s, end)
	return before, ok
}

func quoted(text string) string {
	all := bareLines(clean(text))
	for i, s := range all {
		if all[i] = "> " + s; s == "" {
			all[i] = ">"
		}
	}
	return cmp.Or(strings.Join(all, "\n"), ">")
}

// Conversation is what a person and Kaisen said to each other, as Markdown for the download: no tool calls, no thoughts and
// no files.
func Conversation(name, brief string, runs []*Run, hide *Mask) string {
	out := []string{"# Conversation: " + name, "", "What you asked for and what Kaisen said back, run by run. Tool calls, thinking and file contents are not included.", ""}
	say := func(who, text string) { out = append(out, "### "+who, "", text, "") }
	earlier := 0
	for n, r := range runs {
		first := n == 0
		finished := "not finished"
		if r.FinishedAt.Valid {
			finished = r.FinishedAt.UTC().Format("2006-01-02 15:04 UTC")
		}
		out = append(out, "## Run "+show(int64(n+1))+" ("+r.Kind+")", "", "Started "+r.CreatedAt.UTC().Format("2006-01-02 15:04 UTC")+", finished "+finished+
			", cost $"+dollars(r.Cost)+", status "+r.Status+".", "")
		if len(r.Messages) == 0 && r.Ended() {
			out = append(out, "_The conversation text of this run was removed after "+show(int64(transcriptDays))+" days._", "")
			if r.Kind == "build" && first {
				say("You", quoted(hide.Hide(brief)))
			}
		} else {
			body := r.Messages
			if r.Kind == "resume" { // it repeats what came before
				body = body[min(earlier, len(body)):]
			}
			asked := map[string]bool{}
			for i, x := range body {
				m, _ := x.(pyjson.Obj)
				text, plain := get(m, "content").(string)
				switch get(m, "role") {
				case "user":
					if plain && i == 0 && r.Kind == "build" {
						said, ok := between(text, "brief")
						if !ok {
							said = brief
						}
						say("You", quoted(hide.Hide(strings.ReplaceAll(said, `<\/brief`, "</brief"))))
					}
					if said, ok := between(text, "feedback"); plain && i == 0 && r.Kind == "feedback" && ok {
						say("You (change request)", quoted(hide.Hide(strings.ReplaceAll(said, `<\/feedback`, "</feedback"))))
					}
					for _, b := range Blocks(m) {
						if get(b, "type") == "tool_result" && asked[dumps(get(b, "tool_use_id"))] {
							say("You (answer)", quoted(hide.Hide(Text(get(b, "content")))))
						}
					}
				case "assistant":
					for _, b := range Blocks(m) {
						switch said := clean(Text(get(b, "text"))); {
						case get(b, "type") == "text" && said != "":
							say("Kaisen", hide.Hide(said))
						case get(b, "type") == "tool_use" && get(b, "name") == "ask_human":
							asked[dumps(get(b, "id"))] = true
							in, _ := get(b, "input").(pyjson.Obj)
							question := ""
							if q, ok := in.Get("question"); ok {
								question = show(q)
							}
							say("Kaisen (question)", quoted(hide.Hide(question)))
						}
					}
				}
			}
		}
		if r.Summary.String != "" {
			say("Kaisen (summary)", hide.Hide(clean(r.Summary.String)))
		}
		if r.Error.String != "" {
			say("Kaisen (error)", hide.Hide(clean(r.Error.String)))
		}
		if len(r.Messages) > 0 {
			earlier = len(r.Messages)
		}
	}
	return cleanEnd(strings.Join(out, "\n")) + "\n"
}

const conversationFile = "CONVERSATION.md"

// Download packs everything that belongs to a build, for its people: the files, what was said, and what they have to set
// themselves. runs has all of them, the oldest first.
func Download(b *Build, files map[string]string, images []File, runs []*Run, hide *Mask) ([]byte, error) {
	at := b.CreatedAt.Time
	if len(runs) > 0 {
		at = time.Time{}
	}
	for _, r := range runs {
		for _, t := range []store.Time{r.CreatedAt, r.FinishedAt} {
			if t.Valid && t.After(at) {
				at = t.Time
			}
		}
	}
	var out []File
	for p, text := range files {
		if p != conversationFile { // a secret may have been saved after the file was written
			out = append(out, File{p, []byte(hide.Hide(text))})
		}
	}
	out = append(out, File{conversationFile, []byte(Conversation(b.Name, b.Brief, runs, hide))})
	if ParseFoundation(files[manifestPath]).On {
		out = append(out, File{NoticePath, []byte(Notice(b.Slug))})
	}
	return Archive(b.Slug, out, images, at.Truncate(time.Second))
}
