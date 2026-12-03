package ui

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
)

// bodyMarkers say what each protocol's package body must and must not contain
// when it is rendered with seeded tags and versions. A protocol with no entry
// fails the test below, so adding one means saying what its page looks like.
var bodyMarkers = map[model.Protocol]struct{ want, reject []string }{
	model.ProtocolOCI:  {want: []string{`id="tags"`, "seeded-tag"}, reject: []string{"seeded-version"}},
	model.ProtocolPyPI: {want: []string{"Versions of this package", "seeded-version"}, reject: []string{"seeded-tag"}},
	model.ProtocolNPM:  {want: []string{"Versions of this package", "seeded-version"}, reject: []string{"seeded-tag"}},

	model.ProtocolHuggingFace: {want: []string{"Revisions of this repository", "seeded-version"}, reject: []string{"seeded-tag"}},
}

// noPublishYet lists the protocols whose hosted repositories take no upload in
// this release, so there is no first-publish command to show. Hugging Face
// uploads arrive with SIN-130; delete the entry then.
var noPublishYet = map[model.Protocol]bool{model.ProtocolHuggingFace: true}

// TestPresenters_EveryServedProtocolHasOne fails when a protocol is added to
// model.Protocols without a presenter, or when a presenter is incomplete: no
// vocabulary, no client, no commands, or a body partial the package page
// cannot draw.
func TestPresenters_EveryServedProtocolHasOne(t *testing.T) {
	pages, err := parsePages()
	if err != nil {
		t.Fatal(err)
	}
	for _, proto := range model.Protocols() {
		t.Run(string(proto), func(t *testing.T) {
			p, ok := presenterFor(proto)
			if !ok {
				t.Fatalf("protocol %q is served but has no presenter", proto)
			}
			repo := model.Repository{Name: "r", Type: model.RepoTypeHosted, Protocol: proto}
			if v := p.vocab(repo); v.Packages == "" || v.Versions == "" {
				t.Errorf("vocab is incomplete: %+v", v)
			}
			if len(p.clients()) == 0 {
				t.Error("no clients")
			}
			if p.panelTitle() == "" {
				t.Error("no panel title")
			}
			in := cmdInput{Base: "https://sindri.example.com", Repo: "r", Protocol: proto, Kind: model.RepoTypeHosted, Package: "p", Version: "1.0"}
			if len(InstallCommands(in)) == 0 || len(SetupCommands(in)) == 0 || (len(PublishCommands(in)) == 0 && !noPublishYet[proto]) {
				t.Error("a command builder returned nothing for a valid input")
			}

			markers, ok := bodyMarkers[proto]
			if !ok {
				t.Fatalf("bodyMarkers has no entry for %q: say what its package body contains", proto)
			}
			data := packagePage{
				chrome:   chrome{Title: "t"},
				Repo:     withVocab(repoView{Name: "r", Type: "hosted", Protocol: string(proto)}),
				Package:  "p",
				Tags:     []tagRow{{Name: "seeded-tag", Digest: "sha256:abc", Shared: 1}},
				Versions: []versionRow{{Version: "seeded-version", Files: []fileRow{{Filename: "f", Href: "/f"}}}},
			}
			var buf bytes.Buffer
			if err := pages["package"].ExecuteTemplate(&buf, "layout", data); err != nil {
				t.Fatalf("rendering the package page: %v", err)
			}
			out := buf.String()
			if strings.TrimSpace(out) == "" {
				t.Fatal("empty page")
			}
			for _, w := range markers.want {
				if !strings.Contains(out, w) {
					t.Errorf("page lacks %q, which %s's partial %q draws", w, proto, p.bodyPartial())
				}
			}
			for _, w := range markers.reject {
				if strings.Contains(out, w) {
					t.Errorf("page holds %q, which %s's partial %q must not draw", w, proto, p.bodyPartial())
				}
			}
		})
	}
}

func TestPresenters_NoneWithoutAServedProtocol(t *testing.T) {
	for proto := range presenters {
		if !slices.Contains(model.Protocols(), proto) {
			t.Errorf("presenter registered for %q, which model.Protocols does not list", proto)
		}
	}
}
