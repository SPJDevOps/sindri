package ui

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/spj/sindri/internal/model"
)

// This file is the one place that writes a command for a person to paste. The
// functions are pure: they take a cmdInput and return text, so a table test per
// protocol and repository kind pins every command, and the pages only choose
// which builder to call. Every URL shape here is the one the protocol adapter
// serves (/v2 for OCI, /pypi/{repo}/simple/ for PyPI, /npm/{repo}/ for npm,
// /api/v1/subjects/{digest}/... for the management API).
//
// No builder is given a credential. A command names $SINDRI_TOKEN, which the
// reader's shell expands, or a placeholder in a config file, so a rendered
// page never holds a token (security rule 4).

// cmdInput is everything a builder reads.
type cmdInput struct {
	// Base is the origin clients reach the server at: scheme://host[:port],
	// with no trailing slash.
	Base     string
	Repo     string
	Protocol model.Protocol
	Kind     model.RepoType
	// Package is the OCI image under the repository ("" and "_" mean the
	// repository itself), the PyPI project, or the npm package name.
	Package string
	Version string
	Digest  string
	Tag     string
	Client  string
	// Fallback records that Base came from the request and not from
	// publicUrl, which the page says. It changes no command.
	Fallback bool
}

// cmdStep is one command, or one block of configuration, with an optional
// caption above it.
type cmdStep struct {
	Caption string
	Text    string
}

// clientsFor lists the clients a protocol has commands for, default first.
func clientsFor(p model.Protocol) []string {
	if pr, ok := presenterFor(p); ok {
		return pr.clients()
	}
	return nil
}

// pickClient returns want when it is one of the protocol's clients, and the
// default otherwise.
func pickClient(p model.Protocol, want string) string {
	clients := clientsFor(p)
	for _, c := range clients {
		if c == want {
			return c
		}
	}
	if len(clients) == 0 {
		return ""
	}
	return clients[0]
}

// safeWord is what a name, version, digest, or tag may look like to be put
// in a command unquoted. Registry validation already holds everything stored to
// this, so a value outside it means something is wrong, and the safe answer
// is no command at all rather than an escaped one.
var safeWord = regexp.MustCompile(`^[A-Za-z0-9@+=:,./_-]+$`)

// safeHost is the same for the origin: letters, digits, dots, hyphens, a colon
// for the port, and brackets for an IPv6 literal.
var safeHost = regexp.MustCompile(`^[A-Za-z0-9.:\[\]-]+$`)

func (in cmdInput) valid() bool {
	u, err := url.Parse(in.Base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || !safeHost.MatchString(u.Host) || u.Path != "" {
		return false
	}
	for _, w := range []string{in.Repo, in.Package, in.Version, in.Digest, in.Tag} {
		if w != "" && !safeWord.MatchString(w) {
			return false
		}
	}
	return in.Repo != ""
}

// hostPort is the registry host as OCI clients and .npmrc write it: no scheme.
func (in cmdInput) hostPort() string {
	u, err := url.Parse(in.Base)
	if err != nil {
		return ""
	}
	return u.Host
}

func (in cmdInput) hostname() string {
	u, err := url.Parse(in.Base)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func (in cmdInput) plainHTTP() bool { return strings.HasPrefix(in.Base, "http://") }

// loopback reports an address that docker and friends treat as a trusted
// plain-http registry without being told.
func (in cmdInput) loopback() bool {
	switch in.hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// InstallCommands are the commands that install one package, or one version of
// it, with the chosen client. An OCI package is pulled by name, at the tag when
// one is given. Version may be empty for the newest the index offers.
func InstallCommands(in cmdInput) []cmdStep {
	p, ok := presenterFor(in.Protocol)
	if !ok || !in.valid() || in.Package == "" {
		return nil
	}
	in.Client = pickClient(in.Protocol, in.Client)
	return p.install(in)
}

// installNotes tell the reader what the install command leaves to their
// configuration: the server authenticates every request.
func installNotes(in cmdInput) []string {
	p, ok := presenterFor(in.Protocol)
	if !ok || !in.valid() {
		return nil
	}
	return p.installNotes(in)
}

// setupNotes are the cautions that go with the setup commands of a repository.
func setupNotes(in cmdInput) []string {
	p, ok := presenterFor(in.Protocol)
	if !ok || !in.valid() {
		return nil
	}
	return p.setupNotes(in)
}

// SetupCommands are what a person puts in place once so that a client talks to
// this repository: login for OCI, an index for PyPI, a registry for npm.
func SetupCommands(in cmdInput) []cmdStep {
	p, ok := presenterFor(in.Protocol)
	if !ok || !in.valid() {
		return nil
	}
	in.Client = pickClient(in.Protocol, in.Client)
	return p.setup(in)
}

// PublishCommands are the commands that put the first artifact into an empty
// hosted repository. They take no client choice: the page shows them where the
// list would be, and a proxy or virtual repository has none, since nothing is
// published into either.
func PublishCommands(in cmdInput) []cmdStep {
	p, ok := presenterFor(in.Protocol)
	if !ok || !in.valid() || in.Kind != model.RepoTypeHosted {
		return nil
	}
	return p.publish(in)
}

// manageInput is what the management commands for one artifact need.
type manageInput struct {
	Base       string
	Repo       string
	Digest     string
	PromoteTo  string // a stage to promote into
	RevokeFrom string // a stage the artifact is approved in
	// Rescan includes the re-scan command, which exists only with scanning on.
	Rescan bool
	// NoPromote omits the promote command, for an artifact whose next stage
	// is blocked or already approved.
	NoPromote bool
}

// ManageCommands are the management API calls for a hosted artifact:
// promote, revoke, and re-scan. A stage left empty becomes a placeholder.
// Proxy content has none of the three, which the caller decides by passing no
// manageInput at all.
func ManageCommands(in manageInput) []cmdStep {
	probe := cmdInput{Base: in.Base, Repo: in.Repo, Digest: in.Digest}
	if !probe.valid() || in.Digest == "" {
		return nil
	}
	call := func(action string, body string) string {
		cmd := "curl -fsS -X POST " + in.Base + "/api/v1/subjects/" + in.Digest + "/" + action +
			` -H "Authorization: Bearer $SINDRI_TOKEN"`
		if body != "" {
			cmd += ` -H "Content-Type: application/json" -d ` + shellSingleQuote(body)
		}
		return cmd
	}
	change := func(stage string) string {
		if stage == "" {
			stage = "STAGE"
		}
		b, _ := json.Marshal(struct {
			Repository string `json:"repository"`
			Stage      string `json:"stage"`
			Reason     string `json:"reason"`
		}{in.Repo, stage, "from the web interface"})
		return string(b)
	}
	steps := make([]cmdStep, 0, 3)
	if !in.NoPromote {
		steps = append(steps, cmdStep{Caption: "Promote into a stage, which runs its gates", Text: call("promote", change(in.PromoteTo))})
	}
	steps = append(steps, cmdStep{Caption: "Revoke an approval", Text: call("revoke", change(in.RevokeFrom))})
	if in.Rescan {
		steps = append(steps, cmdStep{Caption: "Scan again with the current vulnerability database", Text: call("scan", "")})
	}
	return steps
}

// shellSingleQuote quotes s for a POSIX shell.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
