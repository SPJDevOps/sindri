package ui

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// Global search (SIN-101). The header form and /ui/-/search share one handler:
// a normal GET renders the full page, and an htmx GET renders only the live
// dropdown. Everything is scoped to repositories auth.Authorize allows, so a
// name, tag, version, or digest in a repository the caller may not read answers
// exactly as an absent one does.
const (
	searchMaxLen       = 200
	searchDropdownRows = 8
	searchPageRows     = 50
	searchMinDigest    = 8
)

type searchKind int

const (
	searchText searchKind = iota
	searchDigest
	searchReference
	searchCVE
)

// searchInput is a typed query after classification. A zero Kind is plain text.
type searchInput struct {
	Raw      string
	Kind     searchKind
	Digest   string
	Protocol model.Protocol
	Name     string // package as typed
	Version  string
	Repo     string // OCI reference parts, when resolved
	Image    string
	Tag      string
}

type searchPage struct {
	chrome
	Query    string
	Groups   []searchGroup
	Dropdown []searchRow
	Empty    bool
}

type searchGroup struct {
	ID    string
	Label string
	Rows  []searchRow
}

type searchRow struct {
	Kind       string
	Label      string
	Href       string
	Repository string
	Protocol   string
}

func (h *handler) search(w http.ResponseWriter, r *http.Request) {
	q := clipSearch(strings.TrimSpace(strings.ToValidUTF8(r.URL.Query().Get("q"), "")))
	data := searchPage{chrome: h.chrome(r, "Search"), Query: q}
	data.SearchQuery = q
	partial := "search-dropdown"
	if r.Header.Get("HX-History-Restore-Request") == "true" {
		partial = ""
	}
	if q == "" {
		h.render(w, r, "search", partial, http.StatusOK, data)
		return
	}

	// A history restore is a whole page, even though htmx sent the request.
	hx := r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-History-Restore-Request") != "true"
	limit := int32(searchPageRows)
	if hx {
		limit = searchDropdownRows
	}

	all, err := h.opts.Registry.AllRepositories(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	repos := make([]model.Repository, 0, len(all))
	names := make([]string, 0, len(all))
	for _, repo := range all {
		if readable(r, repo) {
			repos = append(repos, repo)
			names = append(names, repo.Name)
		}
	}

	in := parseSearch(q)
	if in.Kind == searchReference && in.Protocol == model.ProtocolOCI {
		in.Repo, in.Image, in.Tag, _ = parseOCIReference(in.Raw, names)
	}
	switch in.Kind {
	case searchDigest:
		hits, err := h.opts.Registry.SearchDigestPlacements(r.Context(), names, in.Digest, limit)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		data.Groups = digestGroups(hits)
		if len(hits) == 1 && !hx {
			if d, err := model.ParseDigest(hits[0].Digest); err == nil {
				h.searchRedirect(w, r, artifactHref(hits[0].Repository, "", d))
				return
			}
		}
	case searchReference:
		hits, err := h.resolveReference(r.Context(), in, names, limit)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		data.Groups = referenceGroups(hits)
		if len(hits) == 1 && !hx {
			if href := referenceHref(hits[0]); href != "" {
				h.searchRedirect(w, r, href)
				return
			}
		}
	case searchCVE:
		// SIN-103: no CVE index or page exists yet. A CVE id is answered by the
		// normal no-result state rather than a destination this build cannot
		// honour; the ticket adds it, not a placeholder here.
	default:
		hits, err := h.opts.Registry.SearchText(r.Context(), names, q, limit)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		data.Groups = textGroups(matchRepos(repos, q, limit), hits)
	}
	data.Empty = len(data.Groups) == 0
	if hx {
		data.Dropdown = flattenGroups(data.Groups, searchDropdownRows)
	}
	h.render(w, r, "search", partial, http.StatusOK, data)
}

func (h *handler) searchRedirect(w http.ResponseWriter, r *http.Request, target string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Cookie, Authorization")
	// G710: the target is built from artifactHref or packageHref, never from
	// the request URL.
	http.Redirect(w, r, target, http.StatusFound) //nolint:gosec // see above
}

func (h *handler) resolveReference(ctx context.Context, in searchInput, repoNames []string, limit int32) ([]registry.SearchHit, error) {
	if in.Protocol == model.ProtocolOCI {
		if in.Repo == "" {
			return nil, nil
		}
		return h.opts.Registry.FindTag(ctx, []string{in.Repo}, in.Image, in.Tag, limit)
	}
	return h.opts.Registry.FindVersion(ctx, repoNames, in.Protocol,
		registry.NormalizeName(in.Protocol, in.Name), in.Version, limit)
}

// parseSearch classifies what a person pasted. A digest, a PyPI or npm
// requirement, an OCI pull reference, and a CVE id are recognised before plain
// text; anything else searches names. An OCI-looking reference whose repository
// the caller cannot read resolves to nothing rather than falling through to a
// text search, so the answer never depends on a repository they cannot see.
func parseSearch(raw string) searchInput {
	in := searchInput{Raw: raw}
	if isCVE(raw) {
		in.Kind = searchCVE
		return in
	}
	if digestPrefix(raw) {
		in.Kind = searchDigest
		in.Digest = raw
		return in
	}
	if name, version, ok := strings.Cut(raw, "=="); ok && isRefPart(name) && isRefVersion(version) {
		in.Kind, in.Protocol, in.Name, in.Version = searchReference, model.ProtocolPyPI, name, version
		return in
	}
	if name, version, ok := npmReference(raw); ok {
		in.Kind, in.Protocol, in.Name, in.Version = searchReference, model.ProtocolNPM, name, version
		return in
	}
	if looksOCI(raw) {
		in.Kind, in.Protocol = searchReference, model.ProtocolOCI
		// The repository is matched against the readable set by the handler,
		// which is the only place that set exists.
	}
	return in
}

// isCVE reports whether s is a CVE id. It is a separate shape because the
// answer is deliberately "no results" until SIN-103 gives it a destination.
func isCVE(s string) bool {
	s = strings.ToUpper(s)
	if !strings.HasPrefix(s, "CVE-") {
		return false
	}
	year, number, ok := strings.Cut(s[4:], "-")
	if !ok || len(year) != 4 || len(number) < 4 {
		return false
	}
	for _, c := range year + number {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// digestPrefix accepts the one algorithm Sindri writes, a prefix of at least
// eight hex characters, and a full digest. Eight characters is enough to be
// unambiguous in practice; a shorter prefix would be a text search.
func digestPrefix(s string) bool {
	algo, hex, ok := strings.Cut(s, ":")
	if !ok || algo != string(model.AlgorithmSHA256) || len(hex) < searchMinDigest || len(hex) > 64 {
		return false
	}
	for _, c := range hex {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// npmReference reads @scope/name@version, and the unscoped name@version form.
func npmReference(s string) (name, version string, ok bool) {
	i := strings.LastIndex(s, "@")
	if i <= 0 {
		return "", "", false
	}
	name, version = s[:i], s[i+1:]
	if !isRefVersion(version) || strings.ContainsAny(name, " \t") {
		return "", "", false
	}
	if strings.HasPrefix(name, "@") {
		return name, version, strings.Contains(name[1:], "/")
	}
	return name, version, isRefPart(name)
}

func isRefPart(s string) bool { return s != "" && !strings.ContainsAny(s, " \t/") }

func isRefVersion(s string) bool { return s != "" && !strings.ContainsAny(s, " \t/") }

// looksOCI reports whether s has the shape host/repo/image:tag: a colon after
// the last slash, with a path before it. It does not resolve the repository.
func looksOCI(s string) bool {
	i := strings.LastIndex(s, ":")
	return i > 0 && i < len(s)-1 && i > strings.LastIndex(s, "/") && strings.Contains(s[:i], "/")
}

// parseOCIReference matches the path against the readable repository names,
// longest first, and drops one host component when the whole path does not
// match. The remainder is the image; an empty image is the repository itself.
func parseOCIReference(s string, repoNames []string) (repo, image, tag string, ok bool) {
	i := strings.LastIndex(s, ":")
	if i <= 0 || i >= len(s)-1 {
		return "", "", "", false
	}
	path, tag := s[:i], s[i+1:]
	match := func(p string) (string, string, bool) {
		best := ""
		for _, name := range repoNames {
			if len(name) > len(best) && (p == name || strings.HasPrefix(p, name+"/")) {
				best = name
			}
		}
		if best == "" {
			return "", "", false
		}
		return best, strings.Trim(strings.TrimPrefix(p, best), "/"), true
	}
	if repo, image, ok = match(path); ok {
		return repo, ociImage(image), tag, true
	}
	if j := strings.Index(path, "/"); j > 0 {
		host := path[:j]
		if host == "localhost" || strings.ContainsAny(host, ".:") {
			if repo, image, ok = match(path[j+1:]); ok {
				return repo, ociImage(image), tag, true
			}
		}
	}
	return "", "", "", false
}

func ociImage(image string) string {
	image = strings.Trim(image, "/")
	if image == "" {
		return registry.OCIRootPackage
	}
	return image
}

// matchRepos finds repositories by name, prefix first, then substring. The
// repository list has already been filtered by auth.Authorize.
func matchRepos(repos []model.Repository, q string, limit int32) []searchRow {
	q = strings.ToLower(q)
	type match struct {
		repo   model.Repository
		prefix bool
	}
	matches := make([]match, 0, len(repos))
	for _, repo := range repos {
		if i := strings.Index(strings.ToLower(repo.Name), q); i >= 0 {
			matches = append(matches, match{repo: repo, prefix: i == 0})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].prefix != matches[j].prefix {
			return matches[i].prefix
		}
		return matches[i].repo.Name < matches[j].repo.Name
	})
	if len(matches) > int(limit) {
		matches = matches[:limit]
	}
	rows := make([]searchRow, 0, len(matches))
	for _, m := range matches {
		rows = append(rows, searchRow{
			Kind: "repository", Label: m.repo.Name, Href: repoHref(m.repo.Name),
			Repository: m.repo.Name, Protocol: string(m.repo.Protocol),
		})
	}
	return rows
}

func textGroups(repoRows []searchRow, hits []registry.SearchHit) []searchGroup {
	groups := make([]searchGroup, 0, 4)
	if len(repoRows) > 0 {
		groups = append(groups, searchGroup{ID: "repositories", Label: "Repositories", Rows: repoRows})
	}
	var packages, tags, versions []searchRow
	for _, hit := range hits {
		row := searchRow{Repository: hit.Repository, Protocol: string(hit.Protocol)}
		switch hit.Kind {
		case "package":
			row.Kind, row.Label, row.Href = "package", packageName(hit), packageHref(hit.Repository, hit.Package)
			packages = append(packages, row)
		case "tag":
			row.Kind, row.Label = "tag", tagLabel(hit)
			if d, err := model.ParseDigest(hit.Digest); err == nil {
				row.Href = artifactTagHref(hit.Repository, tagImageArg(hit), d, hit.Name)
			}
			tags = append(tags, row)
		case "version":
			row.Kind, row.Label = "version", packageName(hit)+" "+hit.Name
			row.Href = packageHref(hit.Repository, hit.Package)
			versions = append(versions, row)
		}
	}
	for _, g := range []searchGroup{
		{ID: "packages", Label: "Packages", Rows: packages},
		{ID: "tags", Label: "Tags", Rows: tags},
		{ID: "versions", Label: "Versions", Rows: versions},
	} {
		if len(g.Rows) > 0 {
			groups = append(groups, g)
		}
	}
	return groups
}

func digestGroups(hits []registry.SearchHit) []searchGroup {
	rows := make([]searchRow, 0, len(hits))
	for _, hit := range hits {
		d, err := model.ParseDigest(hit.Digest)
		if err != nil {
			continue
		}
		rows = append(rows, searchRow{
			Kind: "digest", Label: shortDigest(d.String()), Href: artifactHref(hit.Repository, "", d),
			Repository: hit.Repository, Protocol: string(hit.Protocol),
		})
	}
	if len(rows) == 0 {
		return nil
	}
	return []searchGroup{{ID: "artifacts", Label: "Artifacts", Rows: rows}}
}

func referenceGroups(hits []registry.SearchHit) []searchGroup {
	rows := make([]searchRow, 0, len(hits))
	for _, hit := range hits {
		href := referenceHref(hit)
		if href == "" {
			continue
		}
		rows = append(rows, searchRow{
			Kind: "reference", Label: referenceLabel(hit), Href: href,
			Repository: hit.Repository, Protocol: string(hit.Protocol),
		})
	}
	if len(rows) == 0 {
		return nil
	}
	return []searchGroup{{ID: "references", Label: "References", Rows: rows}}
}

func referenceHref(hit registry.SearchHit) string {
	if hit.Kind == "tag" {
		d, err := model.ParseDigest(hit.Digest)
		if err != nil {
			return ""
		}
		return artifactTagHref(hit.Repository, tagImageArg(hit), d, hit.Name)
	}
	return packageHref(hit.Repository, hit.Package)
}

func referenceLabel(hit registry.SearchHit) string {
	if hit.Kind == "tag" {
		return tagLabel(hit)
	}
	return packageName(hit) + " " + hit.Name
}

func packageName(hit registry.SearchHit) string {
	if hit.Display != "" {
		return hit.Display
	}
	return hit.Package
}

func tagLabel(hit registry.SearchHit) string {
	return tagImage(hit) + ":" + hit.Name
}

func tagImage(hit registry.SearchHit) string {
	if hit.Package == registry.OCIRootPackage {
		return hit.Repository
	}
	return hit.Package
}

func tagImageArg(hit registry.SearchHit) string {
	if hit.Package == registry.OCIRootPackage {
		return ""
	}
	return hit.Package
}

func flattenGroups(groups []searchGroup, max int) []searchRow {
	rows := make([]searchRow, 0, max)
	for _, group := range groups {
		for _, row := range group.Rows {
			if len(rows) == max {
				return rows
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func clipSearch(q string) string {
	if utf8.RuneCountInString(q) <= searchMaxLen {
		return q
	}
	return string([]rune(q)[:searchMaxLen])
}
