package ui

import (
	"net/http"
	"slices"

	"github.com/spj/sindri/internal/model"
)

// A presenter is everything the UI knows about one protocol: its words, its
// clients, its commands, how its package page loads, and which partial draws
// the package body. Pages and templates never branch on a protocol; they ask
// presenterFor and use the answer, so a protocol joins the UI by adding one
// presenter file and one entry in presenters. What stays shared is the rows,
// pills, and the verdict header. TestPresenters_EveryServedProtocolHasOne keeps
// the registry complete (ARCHITECTURE.md, "What a protocol supplies to the UI").
type presenter interface {
	// vocab is the words the templates use for a repository's packages and
	// versions. It takes the repository so a protocol can word things per
	// repository.
	vocab(repo model.Repository) vocab
	// orderVersions sorts the versions of a package page, newest first, in
	// place. PyPI and npm follow the protocol's version ordering; a protocol
	// whose revisions sort by time sorts by time.
	orderVersions(ins []versionIn)
	// clients lists the clients with commands, default first.
	clients() []string
	// panelTitle heads the pull or install section.
	panelTitle() string
	// bodyPartial names the template, defined in package.html, that draws the
	// package body. package.html calls it through the partial function, so a
	// new protocol adds its partial and no case anywhere.
	bodyPartial() string
	// label names a package for people.
	label(repo model.Repository, name string) string

	// install, installNotes, setup, setupNotes, and publish are the command
	// builders behind InstallCommands and its siblings, which validate the
	// input and choose the client first.
	install(in cmdInput) []cmdStep
	installNotes(in cmdInput) []string
	setup(in cmdInput) []cmdStep
	setupNotes(in cmdInput) []string
	publish(in cmdInput) []cmdStep

	// loadPackage fills data with the tags or versions of one package and its
	// install section. An error is translated by the page, so registry.ErrNotFound
	// is a 404. The fragment is the template an htmx request for a further page
	// of rows renders, or "" when the page has no such fragment.
	loadPackage(h *handler, r *http.Request, repo model.Repository, name string, data *packagePage) (fragment string, err error)
	// artifactSteps are the pull or install commands of an artifact page. It
	// may fill in the tag or version of in.
	artifactSteps(h *handler, r *http.Request, data *artifactPage, repo model.Repository, image string, digest model.Digest, in *cmdInput) []cmdStep
	// enrichArtifact adds what only this protocol can read from the bytes of
	// an artifact, such as an OCI manifest's layers.
	enrichArtifact(h *handler, r *http.Request, data *artifactPage, repo model.Repository, image string, digest model.Digest) error
}

// vocab is the words a template uses for a repository's packages and versions:
// the heading over the package list, and the column that counts versions.
type vocab struct {
	Packages string
	Versions string
}

var presenters = map[model.Protocol]presenter{
	model.ProtocolOCI:  ociPresenter{},
	model.ProtocolPyPI: pypiPresenter{},
	model.ProtocolNPM:  npmPresenter{},

	model.ProtocolHuggingFace: huggingFacePresenter{},
}

// presenterFor returns the presenter of a protocol, and false for one the UI
// has none for.
func presenterFor(p model.Protocol) (presenter, bool) {
	pr, ok := presenters[p]
	return pr, ok
}

// viewVocab is the vocabulary of repo, or the generic words when the UI has no
// presenter for its protocol.
func viewVocab(repo model.Repository) vocab {
	if p, ok := presenterFor(repo.Protocol); ok {
		return p.vocab(repo)
	}
	return vocab{Packages: "Packages", Versions: "Versions"}
}

// BodyPartial is the template package.html draws the body with.
func (v repoView) BodyPartial() string {
	if p, ok := presenterFor(model.Protocol(v.Protocol)); ok {
		return p.bodyPartial()
	}
	return ""
}

// sortVersions orders ins newest first under the protocol's version ordering.
// A protocol without one keeps the order it was given.
func sortVersions(proto model.Protocol, ins []versionIn) {
	cmp := model.VersionComparator(proto)
	if cmp == nil {
		return
	}
	slices.SortStableFunc(ins, func(a, b versionIn) int { return cmp(b.Version, a.Version) })
}

// installFromNames builds the install command for the version of image whose
// files include the artifact, from the names the page already loaded. The names
// say which version of the URL's package holds the file, so no second lookup
// is needed, and a link naming a package that does not hold it prints no
// command. displayName installs under the registry's spelling of the package
// instead of the URL's.
func installFromNames(data *artifactPage, image string, in *cmdInput, displayName bool) []cmdStep {
	for _, n := range data.found {
		if n.IsTag || looseName(n.Package) != looseName(image) {
			continue
		}
		in.Version = n.Ref
		if displayName {
			in.Package = n.Display
		}
		return InstallCommands(*in)
	}
	return nil
}
