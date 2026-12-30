package spec

import (
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

// The YAML library reads the text; the meaning of the values is worked out here, because it has to be PyYAML's: specs that
// work today say `on` for true and 010 for 8, and the library follows a newer version of YAML.

// Error is what's wrong with a spec, worded for its author.
type Error string

func (e Error) Error() string { return string(e) }

const (
	errAliases = Error("Specs can't use YAML anchors or aliases (& and *). Write the values out in full.")
	errDeep    = Error("Your spec is nested too deeply. Flatten it.")
)

const maxDepth = 400

// bad is a syntax error; line 0 and an empty reason are left out.
func bad(line int, reason string) Error {
	where := ""
	if line > 0 {
		where = fmt.Sprintf(" (line %d)", line)
	}
	if reason != "" {
		reason = ": " + reason
	}
	return Error("Your spec isn't valid YAML" + where + reason + ". Check indentation and colons.")
}

// Values are nil, bool, *big.Int, string, []any, mapping, or other for what no spec has a use for: floats, dates and bytes.
type other struct{}

type mapping []entry

type entry struct {
	key   string // for a key that isn't text: how an error names it
	text  bool
	value any
}

func (m mapping) index(e entry) int {
	return slices.IndexFunc(m, func(x entry) bool { return x.key == e.key && x.text == e.text })
}

var printable = func(r rune) bool { // what PyYAML's reader lets through
	return r == '\t' || r == '\n' || r == '\r' || r >= 0x20 && r <= 0x7e || r == 0x85 || r >= 0xa0 && r <= 0xfffd || r >= 0x10000
}

// rephrase turns the library's most common complaints into PyYAML's words.
var rephrase = strings.NewReplacer("mapping values are not allowed in this context", "mapping values are not allowed here",
	"block sequence entries are not allowed in this context", "sequence entries are not allowed here",
	"found incompatible YAML document", "found incompatible YAML document (version 1.* is required)")

// read parses text into one value.
func read(text string) (any, error) {
	if strings.ContainsFunc(text, func(r rune) bool { return !printable(r) }) {
		return nil, bad(0, "")
	}
	l, err := yaml.NewLoader(strings.NewReader(text))
	var docs []*yaml.Node
	for err == nil {
		var n yaml.Node
		if err = l.Load(&n); err == nil {
			docs = append(docs, &n)
		}
	}
	if !errors.Is(err, io.EOF) {
		var le *yaml.LoadError
		switch {
		case !errors.As(err, &le):
			return nil, bad(0, "")
		case strings.HasPrefix(le.Message, "unknown anchor"):
			return nil, errAliases
		case strings.HasPrefix(le.Message, "exceeded max depth"):
			return nil, errDeep
		}
		return nil, bad(min(le.Mark.Line, strings.Count(text, "\n")+1), rephrase.Replace(le.Message))
	}
	if len(docs) == 0 {
		return nil, nil
	}
	if slices.ContainsFunc(docs, hasAlias) {
		return nil, errAliases
	}
	if len(docs) > 1 {
		return nil, bad(docs[1].Line, "but found another document")
	}
	return value(docs[0].Content[0], 0)
}

func hasAlias(n *yaml.Node) bool {
	return n.Kind == yaml.AliasNode || slices.ContainsFunc(n.Content, hasAlias)
}

const tagPrefix = "tag:yaml.org,2002:"

// tagOf is the kind of a node, without the prefix for YAML's own ones: the tag it was given, or what its text looks like.
func tagOf(n *yaml.Node) string {
	switch {
	case n.Style&yaml.TaggedStyle != 0:
		tag := n.LongTag()
		if short, ok := strings.CutPrefix(tag, tagPrefix); ok {
			return short
		}
		return "!" + strings.TrimPrefix(tag, "!")
	case n.Kind == yaml.MappingNode:
		return "map"
	case n.Kind == yaml.SequenceNode:
		return "seq"
	case n.Style != 0:
		return "str"
	}
	return plain(n.Value)
}

var implicit = []struct {
	tag string
	re  *regexp.Regexp
}{ // PyYAML's resolver, in its words
	{"bool", regexp.MustCompile(`^(?:yes|Yes|YES|no|No|NO|true|True|TRUE|false|False|FALSE|on|On|ON|off|Off|OFF)$`)},
	{"float", regexp.MustCompile(`^(?:[-+]?(?:[0-9][0-9_]*)\.[0-9_]*(?:[eE][-+][0-9]+)?|\.[0-9][0-9_]*(?:[eE][-+][0-9]+)?|[-+]?[0-9][0-9_]*(?::[0-5]?[0-9])+\.[0-9_]*|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN))$`)},
	{"int", regexp.MustCompile(`^(?:[-+]?0b[0-1_]+|[-+]?0[0-7_]+|[-+]?(?:0|[1-9][0-9_]*)|[-+]?0x[0-9a-fA-F_]+|[-+]?[1-9][0-9_]*(?::[0-5]?[0-9])+)$`)},
	{"merge", regexp.MustCompile(`^<<$`)},
	{"null", regexp.MustCompile(`^(?:~|null|Null|NULL|)$`)},
	{"timestamp", stampRE},
	{"value", regexp.MustCompile(`^=$`)},
}

var stampRE = regexp.MustCompile(`^([0-9]{4})-([0-9][0-9]?)-([0-9][0-9]?)(?:(?:[Tt]|[ \t]+)([0-9][0-9]?):([0-9][0-9]):([0-9][0-9])(?:\.[0-9]*)?(?:[ \t]*(?:Z|[-+][0-9][0-9]?(?::[0-9][0-9])?))?)?$`)

func plain(s string) string {
	for _, i := range implicit {
		if i.re.MatchString(s) && !(i.tag == "timestamp" && len(s) < 10) { // a date alone has two digits everywhere
			return i.tag
		}
	}
	return "str"
}

func kindOf(n *yaml.Node) string {
	return map[yaml.Kind]string{yaml.MappingNode: "mapping", yaml.SequenceNode: "sequence", yaml.ScalarNode: "scalar"}[n.Kind]
}

// value turns a node into what PyYAML's safe loader makes of it.
func value(n *yaml.Node, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errDeep
	}
	tag := tagOf(n)
	want := yaml.ScalarNode
	switch tag {
	case "map", "set":
		want = yaml.MappingNode
	case "seq", "omap", "pairs":
		want = yaml.SequenceNode
	case "null", "str", "bool", "int", "float", "timestamp", "binary":
	default:
		if !strings.HasPrefix(tag, "!") {
			tag = tagPrefix + tag
		}
		return nil, bad(n.Line, "could not determine a constructor for the tag '"+tag+"'")
	}
	if n.Kind != want && tag != "null" {
		return nil, bad(n.Line, fmt.Sprintf("expected a %s node, but found %s", kindOf(&yaml.Node{Kind: want}), kindOf(n)))
	}
	switch tag {
	case "map":
		return object(n, depth)
	case "seq":
		out := make([]any, len(n.Content))
		for i, c := range n.Content {
			var err error
			if out[i], err = value(c, depth+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	case "set", "omap", "pairs":
		return other{}, nil
	case "null":
		return nil, nil
	case "str":
		return n.Value, nil
	}
	v := scalar(tag, n.Value)
	if v == nil {
		return nil, bad(0, "")
	}
	return v, nil
}

// scalar converts text to a kind of value, or returns nil when it can't be one.
func scalar(tag, s string) any {
	switch tag {
	case "bool":
		switch strings.ToLower(s) {
		case "yes", "true", "on":
			return true
		case "no", "false", "off":
			return false
		}
		return nil
	case "int":
		if n := integer(s); n != nil {
			return n
		}
		return nil
	case "float":
		s = strings.TrimLeft(strings.ToLower(strings.ReplaceAll(s, "_", "")), "+-")
		for part := range strings.SplitSeq(s, ":") {
			if _, err := strconv.ParseFloat(strings.TrimPrefix(part, "."), 64); err != nil && !errors.Is(err, strconv.ErrRange) && part != "." {
				return nil
			}
		}
	case "timestamp":
		m := stampRE.FindStringSubmatch(s)
		if m == nil {
			return nil
		}
		layout, digits := "2006-1-2", m[1]+"-"+m[2]+"-"+m[3]
		if m[4] != "" {
			layout, digits = "2006-1-2 15:4:5", digits+" "+m[4]+":"+m[5]+":"+m[6]
		}
		if _, err := time.Parse(layout, digits); err != nil || m[1] == "0000" {
			return nil
		}
	}
	return other{}
}

// integer reads YAML 1.1's whole numbers: binary, octal, hexadecimal, and base 60 with colons.
func integer(s string) *big.Int {
	s = strings.ReplaceAll(s, "_", "")
	negative := strings.HasPrefix(s, "-")
	if negative || strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	n, base := new(big.Int), 10
	switch {
	case len(s) > 4300: // Python's own limit
		return nil
	case strings.HasPrefix(s, "0b"):
		s, base = s[2:], 2
	case strings.HasPrefix(s, "0x"):
		s, base = s[2:], 16
	case strings.HasPrefix(s, "0") && s != "0":
		base = 8
	}
	for part := range strings.SplitSeq(s, ":") {
		digit, ok := new(big.Int).SetString(part, base)
		if !ok || strings.ContainsAny(part, "+-") {
			return nil
		}
		n.Add(n.Mul(n, big.NewInt(60)), digit)
	}
	if negative {
		n.Neg(n)
	}
	return n
}

// pairs lists a mapping's keys and values in turn, with those of a `<<` first, as if they had been written there.
func pairs(n *yaml.Node, depth int) (out []*yaml.Node, err error) {
	if depth > maxDepth {
		return nil, errDeep
	}
	var merged []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if tagOf(k) != "merge" {
			out = append(out, k, v)
			continue
		}
		from := []*yaml.Node{v}
		if v.Kind == yaml.SequenceNode {
			from = slices.Clone(v.Content)
			slices.Reverse(from) // the first one wins
		} else if v.Kind != yaml.MappingNode {
			return nil, bad(v.Line, "expected a mapping or list of mappings for merging, but found "+kindOf(v))
		}
		for _, m := range from {
			if m.Kind != yaml.MappingNode {
				return nil, bad(m.Line, "expected a mapping for merging, but found "+kindOf(m))
			}
			more, err := pairs(m, depth+1)
			if err != nil {
				return nil, err
			}
			merged = append(merged, more...)
		}
	}
	return append(merged, out...), nil
}

func object(n *yaml.Node, depth int) (any, error) {
	nodes, err := pairs(n, depth)
	if err != nil {
		return nil, err
	}
	out := mapping{}
	at := map[entry]int{} // by key; the last of a repeated one counts, in the place of the first
	for i := 0; i < len(nodes); i += 2 {
		k, err := key(nodes[i], depth+1)
		if err != nil {
			return nil, err
		}
		v, err := value(nodes[i+1], depth+1)
		if err != nil {
			return nil, err
		}
		if j, ok := at[k]; ok {
			out[j].value = v
			continue
		}
		at[k] = len(out)
		out = append(out, entry{k.key, k.text, v})
	}
	return out, nil
}

func key(n *yaml.Node, depth int) (entry, error) {
	if tagOf(n) == "value" { // a lone = is just a name here
		return entry{key: n.Value, text: true}, nil
	}
	v, err := value(n, depth)
	if err != nil {
		return entry{}, err
	}
	switch v := v.(type) {
	case string:
		return entry{key: v, text: true}, nil
	case nil:
		return entry{key: "None"}, nil
	case bool:
		return entry{key: map[bool]string{true: "item 2", false: "item 1"}[v]}, nil
	case *big.Int:
		return entry{key: "item " + new(big.Int).Add(v, big.NewInt(1)).String()}, nil
	case other:
		if n.Kind == yaml.ScalarNode {
			return entry{key: n.Value}, nil
		}
	}
	return entry{}, bad(n.Line, "found unhashable key")
}
