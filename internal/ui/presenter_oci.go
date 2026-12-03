package ui

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// ociPresenter is how the UI speaks OCI: images and tags, pulled with docker,
// podman, or crane. An image has tags and no version ordering.
type ociPresenter struct{}

func (ociPresenter) vocab(model.Repository) vocab {
	return vocab{Packages: "Images", Versions: "Tags"}
}

// orderVersions: tags are names with no ordering, and OCI never lists versions.
func (ociPresenter) orderVersions([]versionIn) {}
func (ociPresenter) clients() []string         { return []string{"docker", "podman", "crane"} }
func (ociPresenter) panelTitle() string        { return "Pull" }
func (ociPresenter) bodyPartial() string       { return "package-body-oci" }

// label names an image for people. An image pushed to the root of a
// repository, docker push host/team/app, is stored under the placeholder
// package "_"; the page calls it by the repository's name instead.
func (ociPresenter) label(repo model.Repository, name string) string {
	if name == registry.OCIRootPackage {
		return repo.Name
	}
	return name
}

func (ociPresenter) install(in cmdInput) []cmdStep {
	ref := in.ociRef()
	if in.Tag != "" {
		ref += ":" + in.Tag
	}
	return []cmdStep{{Text: in.pull(ref)}}
}

func (ociPresenter) installNotes(in cmdInput) []string {
	return append([]string{"Run the login on the repository page first."}, ociPlainHTTPNote(in)...)
}

func (ociPresenter) setup(in cmdInput) []cmdStep { return in.ociSetup() }

// setupNotes are the cautions that go with a client's OCI commands.
func (ociPresenter) setupNotes(in cmdInput) []string { return ociPlainHTTPNote(in) }

func ociPlainHTTPNote(in cmdInput) []string {
	if !in.plainHTTP() || in.loopback() {
		return nil
	}
	return []string{"This server speaks plain http. Docker refuses that unless " + in.hostPort() + " is listed under insecure-registries in its daemon configuration."}
}

func (ociPresenter) publish(in cmdInput) []cmdStep {
	ref := in.ociRef() + "/IMAGE:TAG"
	return []cmdStep{
		{Caption: "Push an image. Sign in first, as above", Text: "docker tag IMAGE:TAG " + ref + "\ndocker push " + ref},
	}
}

// loadPackage lists the tags of one image, a page at a time.
func (p ociPresenter) loadPackage(h *handler, r *http.Request, repo model.Repository, name string, data *packagePage) (string, error) {
	tags, err := h.opts.Registry.ListTagTargets(r.Context(), registry.ListTagsParams{
		Repo: repo.Name, Image: name, After: data.Cursor, Limit: pageSize,
	})
	if err != nil {
		return "", err
	}
	if data.Tags, err = h.tagRows(r, repo, name, tags.Items); err != nil {
		return "", err
	}
	if len(data.Tags) > 0 {
		in := h.commandInput(r, repo)
		in.Package, in.Tag = name, data.Tags[0].Name
		data.Use = h.panel(r, p.panelTitle(), in, InstallCommands(in), installNotes(in))
	}
	if tags.NextCursor != "" {
		data.More = packageHref(repo.Name, name) + "&" + url.Values{"cursor": {tags.NextCursor}}.Encode()
	}
	return "tag-rows", nil
}

// artifactSteps pulls by digest, and by tag when the URL names one that
// really points at this digest.
func (ociPresenter) artifactSteps(h *handler, r *http.Request, _ *artifactPage, repo model.Repository, image string, digest model.Digest, in *cmdInput) []cmdStep {
	if tag := r.URL.Query().Get("tag"); tag != "" {
		if d, err := h.opts.Registry.ResolveTag(r.Context(), repo.Name, image, tag); err == nil && d == digest {
			in.Tag = tag
		}
	}
	return PullCommands(*in)
}

// enrichArtifact reads the manifest of a document small enough to be one, for
// the layers and platforms an image page shows.
func (ociPresenter) enrichArtifact(h *handler, r *http.Request, data *artifactPage, repo model.Repository, image string, digest model.Digest) error {
	if data.Size > maxDocument {
		return nil
	}
	if err := h.manifest(r, data, repo, image, digest); err != nil {
		return fmt.Errorf("reading manifest %s: %w", digest, err)
	}
	return nil
}

// ociRef is the repository, and the image under it when there is one, the way
// a client names it after the host. The adapter splits it back at the
// repository boundary (resolve.SplitOCIPath).
func (in cmdInput) ociRef() string {
	ref := in.hostPort() + "/" + in.Repo
	if in.Package != "" && in.Package != registry.OCIRootPackage {
		ref += "/" + in.Package
	}
	return ref
}

// PullCommands are the commands that pull one OCI artifact: by digest, and by
// tag when the page was reached through one. The tool is the chosen client.
func PullCommands(in cmdInput) []cmdStep {
	if !in.valid() || in.Protocol != model.ProtocolOCI || in.Digest == "" {
		return nil
	}
	in.Client = pickClient(in.Protocol, in.Client)
	refs := []cmdStep{{Text: in.pull(in.ociRef() + "@" + in.Digest)}}
	if in.Tag != "" {
		refs = append(refs, cmdStep{Caption: "Or by tag, which can move", Text: in.pull(in.ociRef() + ":" + in.Tag)})
	}
	return refs
}

// pull is one pull of ref with the chosen client.
func (in cmdInput) pull(ref string) string {
	switch in.Client {
	case "podman":
		if in.plainHTTP() {
			return "podman pull --tls-verify=false " + ref
		}
		return "podman pull " + ref
	case "crane":
		// crane writes the image to a file, since it has no local daemon.
		insecure := ""
		if in.plainHTTP() {
			insecure = "--insecure "
		}
		return "crane pull " + insecure + ref + " image.tar"
	default:
		return "docker pull " + ref
	}
}

func (in cmdInput) ociSetup() []cmdStep {
	host := in.hostPort()
	var login string
	switch in.Client {
	case "podman":
		flag := ""
		if in.plainHTTP() {
			flag = " --tls-verify=false"
		}
		login = `echo "$SINDRI_TOKEN" | podman login ` + host + " -u token --password-stdin" + flag
	case "crane":
		login = `echo "$SINDRI_TOKEN" | crane auth login ` + host + " -u token --password-stdin"
	default:
		login = `echo "$SINDRI_TOKEN" | docker login ` + host + " -u token --password-stdin"
	}
	return []cmdStep{
		{Caption: "Sign in once. The user name is ignored; the password is your token", Text: login},
		{Caption: "Then pull by tag", Text: in.pull(in.ociRef() + "/IMAGE:TAG")},
	}
}
