package huggingface

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func ndjson(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

const sampleOID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseCommit_ReadsEveryOperationKind(t *testing.T) {
	body := ndjson(
		`{"key":"header","value":{"summary":"add things","description":"d","parentCommit":"abc"}}`,
		fmt.Sprintf(`{"key":"file","value":{"path":"a/config.json","content":%q,"encoding":"base64"}}`, base64.StdEncoding.EncodeToString([]byte("{}"))),
		`{"key":"lfsFile","value":{"path":"model.bin","algo":"sha256","oid":"`+sampleOID+`","size":42}}`,
		`{"key":"lfsFile","value":{"path":"copied.bin","algo":"sha256","oid":"`+sampleOID+`"}}`,
		`{"key":"deletedFile","value":{"path":"old.txt"}}`,
		`{"key":"deletedFolder","value":{"path":"old/"}}`,
	)
	ops, herr := parseCommit(strings.NewReader(body))
	if herr != nil {
		t.Fatalf("parseCommit: %+v", herr)
	}
	if ops.summary != "add things\n\nd" || ops.parent != "abc" || len(ops.files) != 1 || string(ops.files[0].content) != "{}" ||
		len(ops.lfs) != 2 || ops.lfs[0].size != 42 || ops.lfs[1].size != -1 ||
		len(ops.deleteFiles) != 1 || len(ops.deleteFolders) != 1 || ops.deleteFolders[0] != "old" {
		t.Errorf("ops = %+v", ops)
	}
}

func TestParseCommit_RefusesWhatBreaksTheRules(t *testing.T) {
	header := `{"key":"header","value":{"summary":"s"}}`
	inline := func(path string, n int) string {
		return fmt.Sprintf(`{"key":"file","value":{"path":%q,"content":%q,"encoding":"base64"}}`, path, base64.StdEncoding.EncodeToString(make([]byte, n)))
	}
	tests := []struct {
		name   string
		body   string
		status int
	}{
		{"NoHeader", ndjson(`{"key":"file","value":{"path":"a","content":"","encoding":"base64"}}`), http.StatusBadRequest},
		{"Empty", "", http.StatusBadRequest},
		{"NotJSON", "not json\n", http.StatusBadRequest},
		{"UnknownKey", ndjson(header, `{"key":"copy","value":{"path":"a"}}`), http.StatusBadRequest},
		{"TraversalPath", ndjson(header, inline("../x", 1)), http.StatusBadRequest},
		{"GitSegment", ndjson(header, inline(".git/config", 1)), http.StatusBadRequest},
		{"InlineAtTheThreshold", ndjson(header, inline("big.bin", lfsThreshold)), http.StatusBadRequest},
		{"InlineJustUnder", ndjson(header, inline("ok.bin", lfsThreshold-1)), 0},
		{"BadBase64", ndjson(header, `{"key":"file","value":{"path":"a","content":"!!!","encoding":"base64"}}`), http.StatusBadRequest},
		{"UnknownEncoding", ndjson(header, `{"key":"file","value":{"path":"a","content":"","encoding":"rot13"}}`), http.StatusBadRequest},
		{"ShortOID", ndjson(header, `{"key":"lfsFile","value":{"path":"a","algo":"sha256","oid":"abc","size":1}}`), http.StatusBadRequest},
		{"UppercaseOID", ndjson(header, `{"key":"lfsFile","value":{"path":"a","algo":"sha256","oid":"`+strings.ToUpper(sampleOID)+`","size":1}}`), http.StatusBadRequest},
		{"OtherAlgorithm", ndjson(header, `{"key":"lfsFile","value":{"path":"a","algo":"md5","oid":"`+sampleOID+`","size":1}}`), http.StatusBadRequest},
		{"NegativeSize", ndjson(header, `{"key":"lfsFile","value":{"path":"a","algo":"sha256","oid":"`+sampleOID+`","size":-1}}`), http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, herr := parseCommit(strings.NewReader(tc.body))
			switch {
			case tc.status == 0 && herr != nil:
				t.Fatalf("parseCommit refused it: %+v", herr)
			case tc.status != 0 && (herr == nil || herr.status != tc.status):
				t.Fatalf("parseCommit = %+v, want status %d", herr, tc.status)
			}
		})
	}
}

func TestParseCommit_RefusesMoreOperationsThanTheBound(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"key":"header","value":{"summary":"s"}}` + "\n")
	for i := 0; i <= maxOperations; i++ {
		fmt.Fprintf(&b, `{"key":"deletedFile","value":{"path":"f%d"}}`+"\n", i)
	}
	if _, herr := parseCommit(strings.NewReader(b.String())); herr == nil || herr.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("%d operations = %+v, want 413", maxOperations+1, herr)
	}
}

func TestCleanSummary_MakesAMessageStorable(t *testing.T) {
	if got := cleanSummary("a\x00b\xffc"); got != "abc" {
		t.Errorf("cleanSummary = %q, want %q", got, "abc")
	}
	if got := cleanSummary(strings.Repeat("x", maxSummaryLen+10)); len(got) != maxSummaryLen {
		t.Errorf("cleanSummary kept %d bytes, want %d", len(got), maxSummaryLen)
	}
}
