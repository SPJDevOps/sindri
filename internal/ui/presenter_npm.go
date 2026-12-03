package ui

import (
	"net/http"
	"slices"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// npmPresenter is how the UI speaks npm: packages and versions with
// dist-tags, installed with npm, pnpm, or yarn.
type npmPresenter struct{}

func (npmPresenter) vocab(model.Repository) vocab {
	return vocab{Packages: "Packages", Versions: "Versions"}
}
func (npmPresenter) orderVersions(ins []versionIn)                { sortVersions(model.ProtocolNPM, ins) }
func (npmPresenter) clients() []string                            { return []string{"npm", "pnpm", "yarn"} }
func (npmPresenter) panelTitle() string                           { return "Install" }
func (npmPresenter) bodyPartial() string                          { return "package-body-npm" }
func (npmPresenter) label(_ model.Repository, name string) string { return name }

func (npmPresenter) install(in cmdInput) []cmdStep {
	spec := in.Package
	if in.Version != "" {
		spec += "@" + in.Version
	}
	return in.npmInstall(spec)
}

func (npmPresenter) installNotes(cmdInput) []string {
	return []string{"Every request authenticates. Put your token in ~/.npmrc as the repository page shows, or this install is refused."}
}

func (npmPresenter) setup(in cmdInput) []cmdStep  { return in.npmSetup() }
func (npmPresenter) setupNotes(cmdInput) []string { return nil }

func (npmPresenter) publish(in cmdInput) []cmdStep {
	return []cmdStep{
		{Caption: "Publish a package, with the token in .npmrc as above", Text: "npm publish --registry " + in.npmRegistry()},
	}
}

// loadPackage lists what the registry holds for an npm package: every
// version with its tarball, deprecation, and verdict, and the dist-tags as
// pills on the versions they point at. A hosted repository has dist-tags; a
// proxy's rows are versions it has cached, with none. Nothing here contacts an
// upstream.
func (p npmPresenter) loadPackage(h *handler, r *http.Request, repo model.Repository, name string, data *packagePage) (string, error) {
	pkg, err := h.opts.Registry.GetNPMPackage(r.Context(), repo.Name, name)
	if err != nil {
		return "", err
	}
	ins := make([]versionIn, 0, len(pkg.Versions))
	for _, v := range pkg.Versions {
		ins = append(ins, versionIn{Version: v.Version, Deprecated: v.Deprecated, Published: v.PublishedAt, Files: []registry.PackageFile{v.File}})
	}
	tagsOf := map[string][]string{}
	for tag, version := range pkg.DistTags {
		tagsOf[version] = append(tagsOf[version], tag)
	}
	for _, tags := range tagsOf {
		slices.Sort(tags)
	}
	if data.Versions, err = h.versionRows(r, repo, name, ins, tagsOf); err != nil {
		return "", err
	}
	in := h.commandInput(r, repo)
	// The page pins only what the registry names: the latest dist-tag. Without
	// one, the client picks.
	in.Package, in.Version = pkg.Name, pkg.DistTags["latest"]
	data.Use = h.panel(r, p.panelTitle(), in, InstallCommands(in), installNotes(in))
	return "", nil
}

// artifactSteps installs the version of the URL's package that holds this
// file, under the package name the registry spells it with.
func (npmPresenter) artifactSteps(_ *handler, _ *http.Request, data *artifactPage, _ model.Repository, image string, _ model.Digest, in *cmdInput) []cmdStep {
	return installFromNames(data, image, in, true)
}

func (npmPresenter) enrichArtifact(*handler, *http.Request, *artifactPage, model.Repository, string, model.Digest) error {
	return nil
}

// npmRegistry is the repository's registry URL, with a trailing slash.
func (in cmdInput) npmRegistry() string { return in.Base + "/npm/" + in.Repo + "/" }

// npmAuthKey is the key a token line in .npmrc is filed under: the registry
// URL without its scheme.
func (in cmdInput) npmAuthKey() string { return "//" + in.hostPort() + "/npm/" + in.Repo + "/" }

func (in cmdInput) npmInstall(spec string) []cmdStep {
	switch in.Client {
	case "pnpm":
		return []cmdStep{{Text: "pnpm add " + spec + " --registry " + in.npmRegistry()}}
	case "yarn":
		return []cmdStep{{Caption: "Yarn 1. Yarn 4 has no --registry flag and reads .yarnrc.yml, shown on the repository page", Text: "yarn add " + spec + " --registry " + in.npmRegistry()}}
	default:
		return []cmdStep{{Text: "npm install " + spec + " --registry " + in.npmRegistry()}}
	}
}

func (in cmdInput) npmSetup() []cmdStep {
	if in.Client == "yarn" {
		yml := "npmRegistryServer: \"" + in.npmRegistry() + "\"\n"
		if in.plainHTTP() {
			yml += "unsafeHttpWhitelist:\n  - " + in.hostname() + "\n"
		}
		yml += "npmAlwaysAuth: true\nnpmAuthToken: \"${SINDRI_TOKEN}\""
		return []cmdStep{{Caption: ".yarnrc.yml, for Yarn 4. Yarn 1 reads the .npmrc files shown under npm", Text: yml}}
	}
	caption := "~/.npmrc keeps the token out of the project"
	if in.Client == "pnpm" {
		caption = "~/.npmrc: pnpm refuses to expand ${SINDRI_TOKEN} from a project .npmrc"
	}
	return []cmdStep{
		{Caption: ".npmrc in the project", Text: "registry=" + in.npmRegistry()},
		{Caption: caption, Text: in.npmAuthKey() + ":_authToken=${SINDRI_TOKEN}"},
	}
}
