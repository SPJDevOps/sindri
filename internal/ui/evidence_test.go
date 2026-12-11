package ui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/model"
)

func TestNewEvidenceRow_SummarisesOnlySindriScans(t *testing.T) {
	cases := map[string]struct {
		typ      model.EvidenceType
		metadata string
		want     *scanSummary
	}{
		"sindri scan lists severities worst first and skips zeros": {
			typ:      model.EvidenceScan,
			metadata: `{"producer":"sindri","platform":"linux/arm64","severity_counts":{"LOW":2,"CRITICAL":1,"HIGH":0,"MEDIUM":0,"UNKNOWN":4}}`,
			want: &scanSummary{Platform: "linux/arm64", Counts: []severityCount{
				{Severity: "critical", Class: "sev-critical", N: 1},
				{Severity: "low", Class: "sev-low", N: 2},
				{Severity: "unknown", Class: "sev-unknown", N: 4},
			}},
		},
		"sindri scan with no findings is clean": {
			typ:      model.EvidenceScan,
			metadata: `{"producer":"sindri","severity_counts":{"CRITICAL":0,"HIGH":0,"MEDIUM":0,"LOW":0,"UNKNOWN":0}}`,
			want:     &scanSummary{Clean: true},
		},
		"client-attached scan gets no summary": {
			typ:      model.EvidenceScan,
			metadata: `{}`,
		},
		"scan claiming another producer gets no summary": {
			typ:      model.EvidenceScan,
			metadata: `{"producer":"ci","severity_counts":{"CRITICAL":0}}`,
		},
		"sindri scan without counts gets no summary": {
			typ:      model.EvidenceScan,
			metadata: `{"producer":"sindri"}`,
		},
		"unreadable metadata gets no summary": {
			typ:      model.EvidenceScan,
			metadata: `not json`,
		},
		"sindri sbom gets no summary": {
			typ:      model.EvidenceSBOM,
			metadata: `{"producer":"sindri","severity_counts":{"CRITICAL":1}}`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			row := newEvidenceRow(evidence.Evidence{Type: tc.typ, Metadata: json.RawMessage(tc.metadata)}, "https://sindri.example")
			if diff := cmp.Diff(tc.want, row.Scan); diff != "" {
				t.Errorf("summary mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestNewEvidenceRow_SBOMSummaryAndFetch(t *testing.T) {
	digest, err := model.ParseDigest("sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		mediaType string
		metadata  string
		want      *sbomSummary
		wantFetch bool
	}{
		{name: "sindri sbom shows format and count", mediaType: "application/vnd.cyclonedx+json", metadata: `{"producer":"sindri","component_count":42}`, want: &sbomSummary{Format: "CycloneDX", Components: "42"}},
		{name: "zero components is a count not a dash", mediaType: "application/vnd.cyclonedx+json", metadata: `{"producer":"sindri","component_count":0}`, want: &sbomSummary{Format: "CycloneDX", Components: "0"}},
		{name: "older sindri sbom shows a dash", mediaType: "application/vnd.cyclonedx+json", metadata: `{"producer":"sindri"}`, want: &sbomSummary{Format: "CycloneDX", Components: "-"}},
		{name: "unknown media type is shown as it is", mediaType: "application/x-weird", metadata: `{"producer":"sindri"}`, want: &sbomSummary{Format: "application/x-weird", Components: "-"}},
		{name: "client sbom gets no summary", mediaType: "application/spdx+json", metadata: `{}`, want: nil},
		{name: "client sbom cannot claim a count", mediaType: "application/spdx+json", metadata: `{"component_count":9}`, want: nil},
		{name: "unreadable metadata gets no summary", mediaType: "application/vnd.cyclonedx+json", metadata: `[`, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := newEvidenceRow(evidence.Evidence{ID: "ev-1", Subject: digest, Type: model.EvidenceSBOM, MediaType: tc.mediaType, Metadata: json.RawMessage(tc.metadata)}, "https://sindri.example")
			if diff := cmp.Diff(tc.want, row.SBOM); diff != "" {
				t.Errorf("summary mismatch (-want +got):\n%s", diff)
			}
			wantPath := "/api/v1/subjects/" + digest.String() + "/evidence/ev-1"
			if row.Path != wantPath {
				t.Errorf("Path = %q, want %q", row.Path, wantPath)
			}
			wantCurl := `curl -fsS -H "Authorization: Bearer $SINDRI_TOKEN" 'https://sindri.example` + wantPath + `'`
			if row.Curl != wantCurl {
				t.Errorf("Curl = %q, want %q", row.Curl, wantCurl)
			}
		})
	}
}
