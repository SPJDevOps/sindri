package config

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/spj/sindri/internal/model"
)

// FieldError is one configuration error located in a file. Errors name the
// file, the line, and the field, because "invalid configuration" sends an
// operator hunting while "sindri.yaml:14: repos.python.members[1]: ..." does
// not (ARCHITECTURE.md section 8.3).
type FieldError struct {
	File  string `json:"file,omitempty"`
	Line  int    `json:"line,omitempty"`
	Field string `json:"field,omitempty"`
	Msg   string `json:"message"`
}

func (e *FieldError) Error() string {
	var b strings.Builder
	if e.File != "" {
		b.WriteString(e.File)
		if e.Line > 0 {
			fmt.Fprintf(&b, ":%d", e.Line)
		}
		b.WriteString(": ")
	} else if e.Line > 0 {
		fmt.Fprintf(&b, "line %d: ", e.Line)
	}
	if e.Field != "" {
		b.WriteString(e.Field)
		b.WriteString(": ")
	}
	b.WriteString(e.Msg)
	return b.String()
}

// Errors is every problem found in one load or validation pass. `config check`
// reports all of them rather than the first, so a pull request is fixed in one
// round trip instead of one per mistake.
type Errors []*FieldError

func (es Errors) Error() string {
	lines := make([]string, len(es))
	for i, e := range es {
		lines[i] = e.Error()
	}
	return strings.Join(lines, "\n")
}

// Err returns nil for an empty list, so callers can return it unconditionally.
func (es Errors) Err() error {
	if len(es) == 0 {
		return nil
	}
	return es
}

// AsErrors flattens err into located errors. An error that carries no location
// becomes one entry with only a message.
func AsErrors(err error) Errors {
	if err == nil {
		return nil
	}
	var es Errors
	if errors.As(err, &es) {
		return es
	}
	var fe *FieldError
	if errors.As(err, &fe) {
		return Errors{fe}
	}
	return Errors{{Msg: err.Error()}}
}

// errs collects located errors while a tree is walked.
type errs struct {
	file string
	list Errors
}

func (c *errs) add(line int, field, format string, args ...any) {
	c.list = append(c.list, &FieldError{File: c.file, Line: line, Field: field, Msg: fmt.Sprintf(format, args...)})
}

// mapping is a decoded YAML mapping that remembers where each key was.
type mapping struct {
	node  *yaml.Node
	keys  []string
	value map[string]*yaml.Node
	line  map[string]int
}

func (m mapping) has(key string) bool {
	_, ok := m.value[key]
	return ok
}

func (m mapping) lineOf(key string) int {
	if l, ok := m.line[key]; ok {
		return l
	}
	return m.node.Line
}

// readMapping checks that n is a mapping whose keys are all in allowed and
// returns it with positions. Unknown keys are reported as errors, matching
// strictDecode's rule for the server sections.
func readMapping(c *errs, n *yaml.Node, field string, allowed ...string) (mapping, bool) {
	n = resolveAlias(n)
	m := mapping{node: n, value: map[string]*yaml.Node{}, line: map[string]int{}}
	if n.Kind != yaml.MappingNode {
		c.add(n.Line, field, "expected a mapping, got %s", kindName(n.Kind))
		return m, false
	}
	known := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		known[k] = struct{}{}
	}
	ok := true
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, val := n.Content[i], n.Content[i+1]
		if key.Value == "<<" {
			// A YAML merge key: fold the referenced mapping's keys in, without
			// overriding keys written explicitly. This is how anchors stand in for
			// the `extends:` the format deliberately lacks (ADR 7).
			for _, src := range mergeSources(val) {
				for j := 0; j+1 < len(src.Content); j += 2 {
					k := src.Content[j].Value
					if _, set := m.value[k]; set || hasKey(n, k) {
						continue
					}
					if !checkKnown(c, known, allowed, src.Content[j], field) {
						ok = false
						continue
					}
					m.keys = append(m.keys, k)
					m.value[k] = src.Content[j+1]
					m.line[k] = src.Content[j].Line
				}
			}
			continue
		}
		if !checkKnown(c, known, allowed, key, field) {
			ok = false
			continue
		}
		if _, dup := m.value[key.Value]; dup {
			c.add(key.Line, join(field, key.Value), "is written twice")
			ok = false
			continue
		}
		m.keys = append(m.keys, key.Value)
		m.value[key.Value] = val
		m.line[key.Value] = key.Line
	}
	return m, ok
}

func checkKnown(c *errs, known map[string]struct{}, allowed []string, key *yaml.Node, field string) bool {
	if known == nil || len(allowed) == 0 {
		return true
	}
	if _, ok := known[key.Value]; ok {
		return true
	}
	sorted := append([]string(nil), allowed...)
	sort.Strings(sorted)
	c.add(key.Line, field, "unknown field %q, expected one of: %s", key.Value, strings.Join(sorted, ", "))
	return false
}

func hasKey(n *yaml.Node, k string) bool {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == k {
			return true
		}
	}
	return false
}

func mergeSources(n *yaml.Node) []*yaml.Node {
	n = resolveAlias(n)
	switch n.Kind {
	case yaml.MappingNode:
		return []*yaml.Node{n}
	case yaml.SequenceNode:
		out := make([]*yaml.Node, 0, len(n.Content))
		for _, item := range n.Content {
			if r := resolveAlias(item); r.Kind == yaml.MappingNode {
				out = append(out, r)
			}
		}
		return out
	default:
		return nil
	}
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

// readString decodes a scalar string.
func readString(c *errs, n *yaml.Node, field string) (string, bool) {
	n = resolveAlias(n)
	if n.Kind != yaml.ScalarNode {
		c.add(n.Line, field, "expected a value, got %s", kindName(n.Kind))
		return "", false
	}
	return strings.TrimSpace(n.Value), true
}

// readStrings decodes a list of scalar strings.
func readStrings(c *errs, n *yaml.Node, field string) ([]string, bool) {
	n = resolveAlias(n)
	if n.Kind != yaml.SequenceNode {
		c.add(n.Line, field, "expected a list, got %s", kindName(n.Kind))
		return nil, false
	}
	out := make([]string, 0, len(n.Content))
	ok := true
	for i, item := range n.Content {
		s, good := readString(c, item, fmt.Sprintf("%s[%d]", field, i))
		if !good {
			ok = false
			continue
		}
		out = append(out, s)
	}
	return out, ok
}

// scanSeverities are the ceilings a scan gate may name (ADR 30).
var scanSeverities = []string{"critical", "high", "medium", "low"}

// readGates decodes a stage's gate list. An entry is an evidence type, written
// as a string, a `scan: {maxSeverity: ...}` mapping, or a
// `signature: {identities: [...], keys: [...]}` mapping. Both spellings of the
// lifecycle section read gates through here, so they cannot disagree.
func readGates(c *errs, n *yaml.Node, field string) []Gate {
	n = resolveAlias(n)
	if n.Kind != yaml.SequenceNode {
		c.add(n.Line, field, "expected a list, got %s", kindName(n.Kind))
		return nil
	}
	out := make([]Gate, 0, len(n.Content))
	scans, signatures := 0, 0
	for i, item := range n.Content {
		f := fmt.Sprintf("%s[%d]", field, i)
		item = resolveAlias(item)
		if item.Kind != yaml.MappingNode {
			if s, ok := readString(c, item, f); ok {
				if s == string(model.EvidenceSignature) {
					slog.Warn("a bare signature gate only checks that signature evidence is present; "+
						"it verifies nothing, and a later release may remove it: write signature: {identities: [...], keys: [...]} to verify (ADR 36)",
						"field", f, "line", item.Line)
				}
				out = append(out, Gate{Evidence: model.EvidenceType(s)})
			}
			continue
		}
		m, ok := readMapping(c, item, f, "scan", "signature")
		if !ok {
			continue
		}
		switch {
		case m.has("scan") && m.has("signature"):
			c.add(item.Line, f, "a gate mapping sets scan or signature, not both")
		case m.has("scan"):
			g, ok := readScanGate(c, m, f)
			if !ok {
				continue
			}
			if scans++; scans > 1 {
				c.add(m.lineOf("scan"), f+".scan", "a stage takes one scan rule")
				continue
			}
			out = append(out, Gate{Scan: g})
		case m.has("signature"):
			g, ok := readSignatureGate(c, m, f)
			if !ok {
				continue
			}
			if signatures++; signatures > 1 {
				c.add(m.lineOf("signature"), f+".signature", "a stage takes one signature rule")
				continue
			}
			out = append(out, Gate{Signature: g})
		default:
			c.add(item.Line, f, "a gate mapping must set scan or signature")
		}
	}
	return out
}

func readScanGate(c *errs, m mapping, f string) (*ScanGate, bool) {
	sm, ok := readMapping(c, m.value["scan"], f+".scan", "maxSeverity")
	if !ok {
		return nil, false
	}
	if !sm.has("maxSeverity") {
		c.add(m.lineOf("scan"), f+".scan", "must set maxSeverity")
		return nil, false
	}
	sev, ok := readString(c, sm.value["maxSeverity"], f+".scan.maxSeverity")
	if !ok {
		return nil, false
	}
	if !slices.Contains(scanSeverities, sev) {
		c.add(sm.lineOf("maxSeverity"), f+".scan.maxSeverity", "unknown severity %q, expected one of: %s", sev, strings.Join(scanSeverities, ", "))
		return nil, false
	}
	return &ScanGate{MaxSeverity: sev}, true
}

// readSignatureGate decodes `signature: {identities, keys}` and checks what a
// loader can without a trust root: that each identity is well formed, that a
// regular expression compiles, and that each key is a PEM public key (ADR 36).
func readSignatureGate(c *errs, m mapping, f string) (*SignatureGate, bool) {
	sf := f + ".signature"
	sm, ok := readMapping(c, m.value["signature"], sf, "identities", "keys")
	if !ok {
		return nil, false
	}
	g := &SignatureGate{}
	good := true
	if sm.has("identities") {
		in := resolveAlias(sm.value["identities"])
		if in.Kind != yaml.SequenceNode {
			c.add(in.Line, sf+".identities", "expected a list, got %s", kindName(in.Kind))
			return nil, false
		}
		for i, item := range in.Content {
			idf := fmt.Sprintf("%s.identities[%d]", sf, i)
			im, ok := readMapping(c, item, idf, "issuer", "subject", "subjectRegExp")
			if !ok {
				good = false
				continue
			}
			var id SignatureIdentity
			for _, kv := range []struct {
				key string
				dst *string
			}{{"issuer", &id.Issuer}, {"subject", &id.Subject}, {"subjectRegExp", &id.SubjectRegExp}} {
				if !im.has(kv.key) {
					continue
				}
				s, ok := readString(c, im.value[kv.key], idf+"."+kv.key)
				if !ok {
					good = false
					continue
				}
				*kv.dst = s
			}
			switch {
			case id.Issuer == "":
				c.add(item.Line, idf, "must set issuer")
				good = false
			case (id.Subject == "") == (id.SubjectRegExp == ""):
				c.add(item.Line, idf, "must set exactly one of subject and subjectRegExp")
				good = false
			case id.SubjectRegExp != "":
				if _, err := regexp.Compile(model.AnchoredRegExp(id.SubjectRegExp)); err != nil {
					c.add(im.lineOf("subjectRegExp"), idf+".subjectRegExp", "does not compile: %v", err)
					good = false
				}
			}
			g.Identities = append(g.Identities, id)
		}
	}
	if sm.has("keys") {
		keys, ok := readStrings(c, sm.value["keys"], sf+".keys")
		if !ok {
			return nil, false
		}
		for i, k := range keys {
			if err := model.ValidatePublicKeyPEM(k); err != nil {
				c.add(sm.lineOf("keys"), fmt.Sprintf("%s.keys[%d]", sf, i), "%v", err)
				good = false
			}
		}
		g.Keys = keys
	}
	if good && len(g.Identities) == 0 && len(g.Keys) == 0 {
		c.add(m.lineOf("signature"), sf, "needs at least one identity or key")
		good = false
	}
	return g, good
}

// readBool decodes a scalar boolean.
func readBool(c *errs, n *yaml.Node, field string) (bool, bool) {
	n = resolveAlias(n)
	var b bool
	if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" {
		c.add(n.Line, field, "expected true or false, got %q", n.Value)
		return false, false
	}
	if err := n.Decode(&b); err != nil {
		c.add(n.Line, field, "expected true or false, got %q", n.Value)
		return false, false
	}
	return b, true
}

// readDuration decodes a duration with a unit, rejecting bare numbers.
func readDuration(c *errs, n *yaml.Node, field string) (Duration, bool) {
	n = resolveAlias(n)
	var d Duration
	if err := d.UnmarshalYAML(n); err != nil {
		// The Duration error already carries "line N:"; strip it so the
		// located error does not say the line twice.
		msg := err.Error()
		if _, rest, found := strings.Cut(msg, ": "); found && strings.HasPrefix(msg, "line ") {
			msg = rest
		}
		c.add(n.Line, field, "%s", msg)
		return 0, false
	}
	return d, true
}

func join(field, key string) string {
	if field == "" {
		return key
	}
	return field + "." + key
}
