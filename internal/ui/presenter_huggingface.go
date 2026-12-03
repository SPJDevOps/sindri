package ui

import (
	"net/http"
	"slices"
	"strings"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// huggingFaceFilesShown bounds how many files of a commit its page lists. A
// dataset commit can hold a hundred thousand; the rest are counted, not drawn.
const huggingFaceFilesShown = 50

// huggingFacePresenter is how the UI speaks the Hub: models and datasets, whose
// revisions are commits, downloaded with the hf command or from_pretrained.
type huggingFacePresenter struct{}

func (huggingFacePresenter) vocab(model.Repository) vocab {
	return vocab{Packages: "Models and datasets", Versions: "Revisions"}
}

// orderVersions puts the newest commit first: a commit id is a hash, so there is
// no version order, only the time each was made.
func (huggingFacePresenter) orderVersions(ins []versionIn) {
	slices.SortStableFunc(ins, func(a, b versionIn) int { return b.Published.Compare(a.Published) })
}
func (huggingFacePresenter) clients() []string                            { return []string{"hf", "python"} }
func (huggingFacePresenter) panelTitle() string                           { return "Download" }
func (huggingFacePresenter) bodyPartial() string                          { return "package-body-huggingface" }
func (huggingFacePresenter) label(_ model.Repository, name string) string { return name }

// hfSpec splits a package name, "models/acme/x" or "datasets/acme/x", into the
// kind and the repository id a client is given. A name with neither prefix is a
// model, which is what a bare id means to the client.
func hfSpec(pkg string) (kind model.HFKind, id string) {
	if k, rest, ok := model.ParseHFPackage(pkg); ok {
		return k, rest
	}
	return model.HFModels, pkg
}

// hfEndpoint is HF_ENDPOINT for the repository: the adapter's mount, then the
// repository's name.
func (in cmdInput) hfEndpoint() string { return in.Base + "/huggingface/" + in.Repo }

func (huggingFacePresenter) install(in cmdInput) []cmdStep {
	kind, id := hfSpec(in.Package)
	if in.Client == "python" {
		return in.hfPython(kind, id)
	}
	cmd := "HF_ENDPOINT=" + in.hfEndpoint() + " hf download " + id
	if kind == model.HFDatasets {
		cmd += " --repo-type dataset"
	}
	if in.Version != "" {
		cmd += " --revision " + in.Version
	}
	return []cmdStep{{Text: cmd}}
}

func (in cmdInput) hfPython(kind model.HFKind, id string) []cmdStep {
	rev := ""
	if in.Version != "" {
		rev = `, revision="` + in.Version + `"`
	}
	snippet := "from transformers import AutoModel\nmodel = AutoModel.from_pretrained(\"" + id + "\"" + rev + ")"
	if kind == model.HFDatasets {
		snippet = "from datasets import load_dataset\ndata = load_dataset(\"" + id + "\"" + rev + ")"
	}
	return []cmdStep{
		{Caption: "Point the client at this repository first", Text: "export HF_ENDPOINT=" + in.hfEndpoint()},
		{Text: snippet},
	}
}

func (huggingFacePresenter) installNotes(cmdInput) []string {
	return []string{"Every request authenticates. Set HF_TOKEN to $SINDRI_TOKEN, or this download is refused."}
}

func (huggingFacePresenter) setup(in cmdInput) []cmdStep {
	return []cmdStep{
		{Caption: "Point the Hugging Face client at this repository", Text: "export HF_ENDPOINT=" + in.hfEndpoint()},
		{Caption: "The token is sent on every call, as a Bearer credential", Text: `export HF_TOKEN="$SINDRI_TOKEN"`},
	}
}
func (huggingFacePresenter) setupNotes(cmdInput) []string { return nil }

// xetNote is on every upload command: the client picks Xet when hf_xet is
// installed, and Sindri serves Xet upload from v1.11.0 (ADR 37 decision 4).
const xetNote = "HF_HUB_DISABLE_XET=1 is needed until Xet upload arrives in v1.11.0"

// publish shows the first upload to a hosted repository: the hf command and the
// same through Python. Both turn Xet off, because a client with hf_xet installed
// would otherwise try the Xet protocol, which this release does not serve.
func (huggingFacePresenter) publish(in cmdInput) []cmdStep {
	endpoint := in.hfEndpoint()
	return []cmdStep{
		{
			Caption: "Upload a directory as a model; " + xetNote,
			Text:    "HF_HUB_DISABLE_XET=1 HF_ENDPOINT=" + endpoint + " hf upload ORG/NAME ./dir",
		},
		{
			Caption: "The same from Python; " + xetNote,
			Text: "import os\nos.environ[\"HF_HUB_DISABLE_XET\"] = \"1\"\nos.environ[\"HF_ENDPOINT\"] = \"" + endpoint + "\"\n" +
				"from huggingface_hub import HfApi\n\napi = HfApi()\napi.create_repo(\"ORG/NAME\", exist_ok=True)\n" +
				"api.upload_folder(folder_path=\"./dir\", repo_id=\"ORG/NAME\")",
		},
	}
}

// loadPackage lists the commits of a repository id, newest first, with the refs
// that point at each. The newest commit also lists its files, up to a bound. A
// hosted commit's verdict is that of its manifest, the subject the lifecycle
// promotes; a proxy's commits carry none. Nothing here contacts an upstream.
func (p huggingFacePresenter) loadPackage(h *handler, r *http.Request, repo model.Repository, name string, data *packagePage) (string, error) {
	kind, id, ok := model.ParseHFPackage(strings.ToLower(name))
	if !ok {
		return "", registry.ErrNotFound
	}
	if refused, err := h.opts.Registry.HFProxyPackageRefused(r.Context(), repo.Name, kind, id); err != nil {
		return "", err
	} else if refused {
		return "", registry.ErrNotFound
	}
	commits, err := h.opts.Registry.HFCommits(r.Context(), repo.Name, kind, id)
	if err != nil {
		return "", err
	}
	if len(commits) == 0 {
		return "", registry.ErrNotFound
	}
	ins := make([]versionIn, 0, len(commits))
	refsOf := map[string][]string{}
	for _, c := range commits {
		in := versionIn{Version: c.ID, Published: c.PublishedAt}
		in.Files = []registry.PackageFile{{Digest: c.Manifest, Size: c.Size}}
		ins = append(ins, in)
		for _, ref := range c.Refs {
			refsOf[c.ID] = append(refsOf[c.ID], ref.Name)
		}
	}
	for _, refs := range refsOf {
		slices.Sort(refs)
	}
	if data.Versions, err = h.versionRows(r, repo, name, ins, refsOf); err != nil {
		return "", err
	}
	counts := map[string]int64{}
	for _, c := range commits {
		counts[c.ID] = c.Files
	}
	for i := range data.Versions {
		row := &data.Versions[i]
		row.FileCount = counts[row.Version]
		// The row's files are the manifest standing in for the commit's
		// verdict; what the page lists are the commit's own files.
		row.Files = nil
		if i != 0 {
			continue
		}
		files, err := h.opts.Registry.HFCommitFiles(r.Context(), repo.Name, kind, id, row.Version)
		if err != nil {
			return "", err
		}
		for j, f := range files {
			if j == huggingFaceFilesShown {
				row.MoreFiles = int64(len(files) - j)
				break
			}
			row.Files = append(row.Files, fileRow{Filename: f.Path, Size: f.Size, Href: artifactHref(repo.Name, name, f.Digest)})
		}
	}
	in := h.commandInput(r, repo)
	in.Package = name
	data.Use = h.panel(r, p.panelTitle(), in, InstallCommands(in), installNotes(in))
	return "", nil
}

// artifactSteps downloads the commit that holds this file, pinned by its id.
func (huggingFacePresenter) artifactSteps(_ *handler, _ *http.Request, data *artifactPage, _ model.Repository, image string, _ model.Digest, in *cmdInput) []cmdStep {
	return installFromNames(data, image, in, false)
}

// enrichArtifact refuses the page of a file that is cached only for packages the
// adapter refuses: a gated, private or disabled upstream repository with
// allowGated off. A file placed in an allowed package as well is still shown.
func (huggingFacePresenter) enrichArtifact(h *handler, r *http.Request, data *artifactPage, repo model.Repository, _ string, _ model.Digest) error {
	if repo.Type != model.RepoTypeProxy {
		return nil
	}
	for _, n := range data.found {
		kind, id, ok := model.ParseHFPackage(n.Package)
		if !ok {
			continue
		}
		refused, err := h.opts.Registry.HFProxyPackageRefused(r.Context(), repo.Name, kind, id)
		if err != nil {
			return err
		}
		if !refused {
			return nil
		}
	}
	return registry.ErrNotFound
}
