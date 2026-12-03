package huggingface

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"gopkg.in/yaml.v3"
)

// The bounds on validate-yaml. The YAML parser holds a block in memory at about a
// hundred times its size, so the body is capped at 1 MiB and the metadata block
// alone at 256 KiB. A model card is text, and the Hub itself keeps them small.
const (
	maxCardBody     = 1 << 20
	maxCardMetadata = 256 << 10
)

// handleValidateYAML answers huggingface_hub's check of a README.md before an
// upload (HfApi._validate_yaml). It carries no repository id, so it authorizes
// as a write to the hosted repository the endpoint names, like the upload it
// precedes. Sindri checks that the metadata block is YAML with a mapping at
// its root and nothing more: the Hub's per-field rules belong to the Hub, and
// a card an air-gapped site holds was valid where it was written.
func (h *handler) handleValidateYAML(w http.ResponseWriter, r *http.Request, rt route) {
	if _, ok := h.hosted(w, r, rt, false); !ok {
		return
	}
	var body struct {
		Content  string `json:"content"`
		RepoType string `json:"repoType"`
	}
	if !decodeBody(w, r, maxCardBody, &body) {
		return
	}
	switch body.RepoType {
	case "", "model", "dataset":
	default:
		writeAPIError(w, hubError{http.StatusBadRequest, "", "only models and datasets have a model card"})
		return
	}
	if err := validateCardMetadata(body.Content); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string][]map[string]string{
			"errors": {{"message": shorten(err.Error(), 300)}},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string][]map[string]string{"errors": {}, "warnings": {}})
}

var (
	// errCardMetadata is a metadata block that is not a YAML mapping.
	errCardMetadata = errors.New("the metadata block is not a YAML mapping")
	// errCardMetadataTooLarge is a metadata block over maxCardMetadata.
	errCardMetadataTooLarge = errors.New("the metadata block is too large")
)

// validateCardMetadata reads the YAML block a README.md may start with, between
// two lines of "---". A card without one is valid, as are an empty block and a
// block of comments. It scans only as far as the closing line, and refuses a
// block over maxCardMetadata before the parser sees it.
func validateCardMetadata(content string) error {
	content = strings.TrimPrefix(content, "\uFEFF")
	first, rest, _ := strings.Cut(content, "\n")
	if strings.TrimRight(first, " \t\r") != "---" {
		return nil
	}
	var block strings.Builder
	closed := false
	for rest != "" {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		if strings.TrimRight(line, " \t\r") == "---" {
			closed = true
			break
		}
		block.WriteString(strings.TrimSuffix(line, "\r"))
		block.WriteByte('\n')
		if block.Len() > maxCardMetadata {
			return errCardMetadataTooLarge
		}
	}
	if !closed {
		return nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(block.String()), &doc); err != nil {
		return fmt.Errorf("the metadata block is not valid YAML: %w", err)
	}
	if doc.Kind == 0 {
		return nil
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return errCardMetadata
	}
	return nil
}
