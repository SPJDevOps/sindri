package huggingface

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"gopkg.in/yaml.v3"
)

// maxCardBody bounds the README.md a client sends to validate-yaml. A model card
// is text, and the Hub itself keeps them small.
const maxCardBody = 4 << 20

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

// errCardMetadata is a metadata block that is not a YAML mapping.
var errCardMetadata = errors.New("the metadata block is not a YAML mapping")

// validateCardMetadata reads the YAML block a README.md may start with, between
// two lines of "---". A card without one is valid, as are an empty block and a
// block of comments.
func validateCardMetadata(content string) error {
	content = strings.TrimPrefix(content, "\uFEFF")
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if strings.TrimRight(lines[0], " \t") != "---" {
		return nil
	}
	end := -1
	for i, line := range lines[1:] {
		if strings.TrimRight(line, " \t") == "---" {
			end = i + 1
			break
		}
	}
	if end < 0 {
		return nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:end], "\n")), &doc); err != nil {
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
