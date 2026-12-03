package huggingface

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateCardMetadata_ReadsTheFrontMatterOfAModelCard(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr bool
	}{
		{"NoMetadata", "# A model\n", false},
		{"Empty", "", false},
		{"EmptyBlock", "---\n---\n# A model\n", false},
		{"CommentOnlyBlock", "---\n# nothing here\n---\n", false},
		{"Mapping", "---\nlicense: apache-2.0\nlanguage:\n- en\ntags: [a, b]\n---\n# A model\n", false},
		{"WindowsLineEndings", "---\r\nlicense: mit\r\n---\r\ntext\r\n", false},
		{"ByteOrderMark", "\uFEFF---\nlicense: mit\n---\n", false},
		{"UnterminatedBlockIsBodyText", "---\nlicense: [\n", false},
		{"DashesLaterAreNotMetadata", "text\n---\n: : :\n---\n", false},
		{"BlockJustUnderTheCap", "---\n# " + strings.Repeat("a", maxCardMetadata-100) + "\n---\n", false},
		{"BlockOverTheCap", "---\n# " + strings.Repeat("a", maxCardMetadata+10) + "\n---\n", true},
		{"BlockOverTheCapWithNoClosingLineIsRefusedToo", "---\n# " + strings.Repeat("a", maxCardMetadata+10) + "\n", true},
		{"BigBodyAfterASmallBlockIsNotParsed", "---\nlicense: mit\n---\n" + strings.Repeat("b", 2*maxCardMetadata), false},
		{"BrokenYAML", "---\nlicense: [unclosed\n---\n", true},
		{"ListAtTheRoot", "---\n- a\n- b\n---\n", true},
		{"ScalarAtTheRoot", "---\njust text\n---\n", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCardMetadata(tc.content)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateCardMetadata = %v, want error %v", err, tc.wantErr)
			}
		})
	}
	if err := validateCardMetadata("---\n- a\n---\n"); !errors.Is(err, errCardMetadata) {
		t.Errorf("a list at the root = %v, want errCardMetadata", err)
	}
	if err := validateCardMetadata("---\n# " + strings.Repeat("a", maxCardMetadata+10) + "\n---\n"); !errors.Is(err, errCardMetadataTooLarge) {
		t.Errorf("an oversized block = %v, want errCardMetadataTooLarge", err)
	}
}
