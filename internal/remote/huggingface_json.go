package remote

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spj/sindri/internal/model"
)

// maxHFJSONDepth bounds nesting in an upstream document. The Hub's own
// documents nest a handful of levels; anything deeper is not one.
const maxHFJSONDepth = 16

// errHFDocument marks an upstream document Sindri refuses to read.
var errHFDocument = errors.New("unusable Hugging Face document")

// checkStrictJSON walks a document's tokens and refuses duplicate keys in any
// object and nesting over maxHFJSONDepth. Go's decoder accepts the first, and a
// document read two ways is how a verified value and a served one come apart.
// (Non-string keys are not JSON, so the tokenizer refuses them itself.)
func checkStrictJSON(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	type frame struct {
		object bool
		keys   map[string]struct{}
		wantK  bool
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if len(stack) != 0 {
				return fmt.Errorf("%w: truncated", errHFDocument)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errHFDocument, err)
		}
		// A value is complete when it is a scalar or a closing bracket; in an
		// object the next token after it is a key.
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{', '[':
				if len(stack) >= maxHFJSONDepth {
					return fmt.Errorf("%w: nested over %d levels", errHFDocument, maxHFJSONDepth)
				}
				if n := len(stack); n > 0 && stack[n-1].object {
					stack[n-1].wantK = true
				}
				stack = append(stack, frame{object: t == '{', keys: map[string]struct{}{}, wantK: t == '{'})
			default:
				stack = stack[:len(stack)-1]
			}
		case string:
			if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].wantK {
				if _, dup := stack[n-1].keys[t]; dup {
					return fmt.Errorf("%w: duplicate key %q", errHFDocument, truncate(t, 40))
				}
				stack[n-1].keys[t] = struct{}{}
				stack[n-1].wantK = false
				continue
			}
			if n := len(stack); n > 0 && stack[n-1].object {
				stack[n-1].wantK = true
			}
		default:
			if n := len(stack); n > 0 && stack[n-1].object {
				stack[n-1].wantK = true
			}
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// strictObject reads a document that must be one JSON object. Keys match
// exactly, as map keys do.
func strictObject(body []byte) (map[string]json.RawMessage, error) {
	if err := checkStrictJSON(body); err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%w: not an object", errHFDocument)
	}
	return obj, nil
}

// strictArray reads a document that must be a JSON array of objects.
func strictArray(body []byte) ([]map[string]json.RawMessage, error) {
	if err := checkStrictJSON(body); err != nil {
		return nil, err
	}
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(body, &arr); err != nil {
		return nil, fmt.Errorf("%w: not a list of objects", errHFDocument)
	}
	return arr, nil
}

func rawString(m map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func rawInt(m map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	var n int64
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&n); err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// rawFlag reads a boolean the Hub may spell as false, true, or (for gated) a
// string such as "auto" or "manual". Anything but false and absent is true.
func rawFlag(m map[string]json.RawMessage, key string) (bool, error) {
	raw, ok := m[key]
	if !ok {
		return false, nil
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s != "", nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false, nil
	}
	return false, fmt.Errorf("%w: %s is not a flag", errHFDocument, key)
}

// parseHFRevision keeps the allowlisted fields of an upstream repository
// document and refuses one whose sha or paths break the rules (ADR 37
// decision 5). Everything else in the document, xetHash and every other field,
// is dropped.
func parseHFRevision(body []byte) (model.HFRevision, error) {
	obj, err := strictObject(body)
	if err != nil {
		return model.HFRevision{}, err
	}
	var rev model.HFRevision
	id, ok := rawString(obj, "id")
	if !ok || model.ValidHFRepoID(id, false) != nil {
		return model.HFRevision{}, fmt.Errorf("%w: no usable id", errHFDocument)
	}
	rev.ID = id
	sha, ok := rawString(obj, "sha")
	if !ok || !model.IsCommitID(sha) {
		return model.HFRevision{}, fmt.Errorf("%w: sha is not 40 lowercase hex", errHFDocument)
	}
	rev.SHA = sha
	if rev.Private, err = rawFlag(obj, "private"); err != nil {
		return model.HFRevision{}, err
	}
	if rev.Gated, err = rawFlag(obj, "gated"); err != nil {
		return model.HFRevision{}, err
	}
	if rev.Disabled, err = rawFlag(obj, "disabled"); err != nil {
		return model.HFRevision{}, err
	}
	if raw, ok := obj["siblings"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		siblings, err := strictArray(raw)
		if err != nil {
			return model.HFRevision{}, err
		}
		for _, s := range siblings {
			name, ok := rawString(s, "rfilename")
			if !ok || model.ValidHFFilePath(name) != nil {
				return model.HFRevision{}, fmt.Errorf("%w: a sibling has no usable rfilename", errHFDocument)
			}
			rev.Siblings = append(rev.Siblings, name)
		}
	}
	return rev, nil
}

// parseHFTreePage keeps the file entries of one page of a tree listing and
// checks every entry, directories included: an entry that fails refuses the page.
func parseHFTreePage(body []byte) ([]model.HFEntry, error) {
	arr, err := strictArray(body)
	if err != nil {
		return nil, err
	}
	var out []model.HFEntry
	for _, obj := range arr {
		typ, _ := rawString(obj, "type")
		path, ok := rawString(obj, "path")
		if !ok || model.ValidHFFilePath(path) != nil {
			return nil, fmt.Errorf("%w: an entry has no usable path", errHFDocument)
		}
		switch typ {
		case "directory":
			continue
		case "file":
		default:
			return nil, fmt.Errorf("%w: an entry has type %q", errHFDocument, truncate(typ, 20))
		}
		size, ok := rawInt(obj, "size")
		if !ok {
			return nil, fmt.Errorf("%w: %s has no usable size", errHFDocument, truncate(path, 60))
		}
		oid, ok := rawString(obj, "oid")
		if !ok || !model.IsCommitID(oid) {
			return nil, fmt.Errorf("%w: %s has no usable oid", errHFDocument, truncate(path, 60))
		}
		entry := model.HFEntry{Type: "file", Path: path, Size: size, OID: oid}
		if raw, has := obj["lfs"]; has && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			lfs, err := strictObject(raw)
			if err != nil {
				return nil, err
			}
			loid, ok1 := rawString(lfs, "oid")
			lsize, ok2 := rawInt(lfs, "size")
			psize, ok3 := rawInt(lfs, "pointerSize")
			if !ok1 || !ok2 || !ok3 || len(loid) != 64 || strings.ToLower(loid) != loid || lsize != size {
				return nil, fmt.Errorf("%w: %s has unusable lfs data", errHFDocument, truncate(path, 60))
			}
			oid, err := model.ParseDigest("sha256:" + loid)
			if err != nil {
				return nil, fmt.Errorf("%w: %s has an lfs oid that is not sha256", errHFDocument, truncate(path, 60))
			}
			entry.LFS = &model.HFLFS{OID: oid, Size: lsize, PointerSize: psize}
		}
		out = append(out, entry)
	}
	return out, nil
}
