package ui

import (
	"net/http"
	"strings"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// pypiPresenter is how the UI speaks PyPI: projects and versions, installed
// with pip, uv, or poetry.
type pypiPresenter struct{}

func (pypiPresenter) vocab(model.Repository) vocab {
	return vocab{Packages: "Packages", Versions: "Versions"}
}
func (pypiPresenter) orderVersions(ins []versionIn)                { sortVersions(model.ProtocolPyPI, ins) }
func (pypiPresenter) clients() []string                            { return []string{"pip", "uv", "poetry"} }
func (pypiPresenter) panelTitle() string                           { return "Install" }
func (pypiPresenter) bodyPartial() string                          { return "package-body-pypi" }
func (pypiPresenter) label(_ model.Repository, name string) string { return name }

func (pypiPresenter) install(in cmdInput) []cmdStep {
	spec := in.Package
	if in.Version != "" {
		spec += "==" + in.Version
	}
	return in.pypiInstall(spec)
}

func (pypiPresenter) installNotes(cmdInput) []string {
	return []string{"The token travels as the password of the index URL, so $SINDRI_TOKEN must be set in your shell."}
}

func (pypiPresenter) setup(in cmdInput) []cmdStep  { return in.pypiSetup() }
func (pypiPresenter) setupNotes(cmdInput) []string { return nil }

func (pypiPresenter) publish(in cmdInput) []cmdStep {
	return []cmdStep{
		{Caption: "Publish a distribution", Text: "python -m twine upload \\\n  --repository-url " + in.Base + "/pypi/" + in.Repo + "/upload \\\n  -u token -p \"$SINDRI_TOKEN\" dist/*"},
	}
}

// loadPackage lists the versions of one project, from its files.
func (p pypiPresenter) loadPackage(h *handler, r *http.Request, repo model.Repository, name string, data *packagePage) (string, error) {
	files, err := h.opts.Registry.ListPackageFiles(r.Context(), repo.Name, name)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", registry.ErrNotFound
	}
	var ins []versionIn
	for _, f := range files {
		if n := len(ins); n == 0 || ins[n-1].Version != f.Version {
			ins = append(ins, versionIn{Version: f.Version, Published: f.PublishedAt})
		}
		g := &ins[len(ins)-1]
		g.Files = append(g.Files, f)
	}
	if data.Versions, err = h.versionRows(r, repo, name, ins, nil); err != nil {
		return "", err
	}
	in := h.commandInput(r, repo)
	in.Package = name
	data.Use = h.panel(r, p.panelTitle(), in, InstallCommands(in), installNotes(in))
	return "", nil
}

// artifactSteps installs the version of the URL's package that holds this file.
func (pypiPresenter) artifactSteps(_ *handler, _ *http.Request, data *artifactPage, _ model.Repository, image string, _ model.Digest, in *cmdInput) []cmdStep {
	return installFromNames(data, image, in, false)
}

func (pypiPresenter) enrichArtifact(*handler, *http.Request, *artifactPage, model.Repository, string, model.Digest) error {
	return nil
}

// pypiIndex is the simple index of the repository, without credentials.
func (in cmdInput) pypiIndex() string { return in.Base + "/pypi/" + in.Repo + "/simple/" }

// pypiIndexWithToken carries the token as the password of the URL, which is
// how pip and uv send Basic credentials. The shell expands $SINDRI_TOKEN, so
// the command must be pasted where double quotes expand.
func (in cmdInput) pypiIndexWithToken() string { return in.pypiIndexAs("token:$SINDRI_TOKEN") }

// pypiIndexAs is the simple index with userinfo in front of the host.
func (in cmdInput) pypiIndexAs(userinfo string) string {
	scheme, _, _ := strings.Cut(in.Base, "://")
	return scheme + "://" + userinfo + "@" + in.hostPort() + "/pypi/" + in.Repo + "/simple/"
}

func (in cmdInput) pypiInstall(spec string) []cmdStep {
	switch in.Client {
	case "uv":
		return []cmdStep{{Text: `uv pip install --index-url "` + in.pypiIndexWithToken() + `" ` + spec}}
	case "poetry":
		return []cmdStep{
			{Caption: "Once per project", Text: `poetry source add --priority=primary sindri "` + in.pypiIndex() + `"`},
			{Text: `poetry config http-basic.sindri token "$SINDRI_TOKEN"`},
			{Text: "poetry add " + spec},
		}
	default:
		cmd := `pip install --index-url "` + in.pypiIndexWithToken() + `"`
		if in.plainHTTP() {
			cmd += " --trusted-host " + in.hostPort()
		}
		return []cmdStep{{Text: cmd + " " + spec}}
	}
}

func (in cmdInput) pypiSetup() []cmdStep {
	switch in.Client {
	case "uv":
		return []cmdStep{{
			Caption: "uv.toml, in the project or in ~/.config/uv/",
			Text:    "[[index]]\nurl = \"" + in.pypiIndexAs("token:YOUR_TOKEN") + "\"\ndefault = true",
		}}
	case "poetry":
		return []cmdStep{
			{Caption: "Once per project", Text: `poetry source add --priority=primary sindri "` + in.pypiIndex() + `"`},
			{Text: `poetry config http-basic.sindri token "$SINDRI_TOKEN"`},
		}
	default:
		conf := "[global]\nindex-url = " + in.pypiIndexAs("token:YOUR_TOKEN")
		if in.plainHTTP() {
			conf += "\ntrusted-host = " + in.hostPort()
		}
		return []cmdStep{{Caption: "pip.conf: ~/.config/pip/pip.conf, or pip.ini on Windows. Use one index, never --extra-index-url", Text: conf}}
	}
}
