package ui

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/notify"
)

// The system pages are for administrators: webhook names, targets, and the
// delivery log are operator data, not something a repository's readers should
// learn. Anyone else gets the ordinary 404 page, so the route's existence is
// not confirmed either (ADR 34).

const (
	systemHref        = Prefix + "/system"
	notificationsHref = Prefix + "/system/notifications"

	// deliveryLogLimit is how many deliveries the log shows, newest first.
	deliveryLogLimit = 100
	// artifactDeliveryLimit is how many an artifact page lists.
	artifactDeliveryLimit = 20
)

// examplePayloads are static, documented envelopes. They are not live bodies:
// a stored payload never reaches a page.
var examplePayloads = []examplePayload{
	{Event: "finding.new", Body: `{
  "id": "1042",
  "event": "finding.new",
  "occurredAt": "2026-11-16T10:00:00Z",
  "sindri": {"url": "https://sindri.example", "version": "1.6.0"},
  "subject": {"digest": "sha256:4b825dc642cb6eb9a060e54bf8d69288fbee4904cafebabedeadbeefcafebabe", "repository": "docker"},
  "data": {
    "newVulnerabilities": ["CVE-2026-0001"],
    "severityCounts": {"CRITICAL": 1, "HIGH": 0, "MEDIUM": 2, "LOW": 0, "UNKNOWN": 0},
    "platform": "linux/amd64",
    "approvedStages": ["prod"],
    "evidenceId": "0b8e5f1c-5c1e-4a43-9a43-2a7a8a0f3d11"
  }
}`},
	{Event: "lifecycle.promoted", Body: `{
  "id": "1043",
  "event": "lifecycle.promoted",
  "occurredAt": "2026-11-16T10:05:00Z",
  "sindri": {"url": "https://sindri.example", "version": "1.6.0"},
  "subject": {"digest": "sha256:4b825dc642cb6eb9a060e54bf8d69288fbee4904cafebabedeadbeefcafebabe", "repository": "docker", "stage": "prod"},
  "data": {
    "actor": "user:alice",
    "reason": "release 2.4",
    "eventId": 317,
    "evidenceIds": ["0b8e5f1c-5c1e-4a43-9a43-2a7a8a0f3d11"]
  }
}`},
}

type examplePayload struct {
	Event string
	Body  string
}

type hookRow struct {
	Name    string
	Events  string
	Target  string
	Failed  int64
	LogHref string
}

type systemPage struct {
	chrome
	Configured bool
	// StatusClass is the status dot's state: ok, warn, or bad.
	StatusClass string
	StatusText  string
	StatusHref  string
	Hooks       []hookRow
	Examples    []examplePayload

	// Instances is every serve process seen in the last day; Instances.Shown is
	// false when the page has no database to read them from.
	Instances instancesView
}

// instanceRow is one serve process on the System page.
type instanceRow struct {
	ID         string
	Host       string
	Mode       string
	Version    string
	ConfigHash string // the full keyed hash, for the tooltip
	ConfigTag  string // its short form
	StartedAt  time.Time
	LastSeenAt time.Time
	// State is live, stale, or stopped; Dot is the status dot for it.
	State string
	Dot   string
	Jobs  []instanceJob
}

// instanceJob is a running job, shown under the instance that holds it.
type instanceJob struct {
	ID    int64
	Kind  string
	Since time.Time
}

// instancesView is the Instances section.
type instancesView struct {
	Shown bool
	Rows  []instanceRow
	// VersionDrift and ConfigDrift are set when the live instances disagree.
	VersionDrift bool
	ConfigDrift  bool
	Versions     string // the distinct live versions, for the warning text
	// Orphans counts running jobs whose lease owner matches no listed
	// instance: a worker from before the instances table, or one not seen for
	// a day.
	Orphans int
}

// shortHash is the first characters of a config hash; the whole value is in the
// cell's title.
func shortHash(h string) string {
	const n = 12
	if len(h) <= n {
		return h
	}
	return h[:n]
}

// ownerBelongsTo reports whether a job's lease owner was set by instance id. A
// worker lane's owner is the instance id plus a lane suffix such as "-scan"
// (cmd/sindri/background.go). An id ends in random hex, so no other id can be
// that owner with a suffix appended.
func ownerBelongsTo(owner, id string) bool {
	return owner == id || strings.HasPrefix(owner, id+"-")
}

// buildInstances joins the instance rows to the running jobs and decides the
// drift warnings, which look at live instances only: a stopped replica from the
// last rollout is not drift.
func buildInstances(rows []db.ListInstancesRow, jobs []db.ListRunningJobOwnersRow) instancesView {
	view := instancesView{Shown: true}
	versions := map[string]bool{}
	hashes := map[string]bool{}
	for _, in := range rows {
		row := instanceRow{
			ID: in.ID, Host: in.Host, Mode: in.Mode, Version: in.Version,
			ConfigHash: in.ConfigHash, ConfigTag: shortHash(in.ConfigHash),
			StartedAt: in.StartedAt, LastSeenAt: in.LastSeenAt,
		}
		switch {
		case in.StoppedAt.Valid:
			row.State, row.Dot = "stopped", "none"
		case in.Live:
			row.State, row.Dot = "live", "ok"
			versions[in.Version] = true
			hashes[in.ConfigHash] = true
		default:
			row.State, row.Dot = "stale", "warn"
		}
		for _, j := range jobs {
			if j.LeaseOwner.Valid && ownerBelongsTo(j.LeaseOwner.String, in.ID) {
				row.Jobs = append(row.Jobs, instanceJob{ID: j.ID, Kind: j.Kind, Since: j.StartedAt.Time})
			}
		}
		view.Rows = append(view.Rows, row)
	}
	for _, j := range jobs {
		held := false
		for _, in := range rows {
			if j.LeaseOwner.Valid && ownerBelongsTo(j.LeaseOwner.String, in.ID) {
				held = true
				break
			}
		}
		if !held {
			view.Orphans++
		}
	}
	view.VersionDrift = len(versions) > 1
	view.ConfigDrift = len(hashes) > 1
	view.Versions = strings.Join(slices.Sorted(maps.Keys(versions)), ", ")
	return view
}

// requireAdmin answers 404 to anyone but an administrator.
func (h *handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !principal(r).Admin {
		h.notFound(w, r)
		return false
	}
	return true
}

func (h *handler) queries() *db.Queries {
	if h.opts.NotifyDB == nil {
		return nil
	}
	return h.opts.NotifyDB.Queries()
}

func (h *handler) system(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	data := systemPage{
		chrome:   h.chrome(r, "System", crumb{"system", ""}),
		Examples: examplePayloads,
	}
	var hooks []notify.Webhook
	if h.opts.Notifier != nil {
		hooks = h.opts.Notifier.Webhooks()
	}
	stats := map[string]db.WebhookDeliveryStatsRow{}
	if q := h.queries(); q != nil {
		rows, err := q.WebhookDeliveryStats(r.Context())
		if err != nil {
			h.fail(w, r, err)
			return
		}
		for _, row := range rows {
			stats[row.Webhook] = row
		}
	}
	// A webhook is failing while its newest finished delivery failed. Only
	// configured webhooks count: one removed from the file cannot be fixed.
	failing := 0
	data.Configured = len(hooks) > 0
	for _, wh := range hooks {
		data.Hooks = append(data.Hooks, hookRow{
			Name:    wh.Name,
			Events:  strings.Join(wh.Events, ", "),
			Target:  model.URLHost(wh.URL),
			Failed:  stats[wh.Name].Failed,
			LogHref: logHref(wh.Name, ""),
		})
	}
	for _, wh := range hooks {
		if stats[wh.Name].Failing {
			failing++
		}
	}
	switch n := failing; {
	case n > 0:
		data.StatusClass = "bad"
		data.StatusText = plural(n, "webhook") + " failing"
		data.StatusHref = logHref("", "failed")
	case data.Configured:
		data.StatusClass = "ok"
		data.StatusText = "All webhooks delivering"
		data.StatusHref = logHref("", "")
	default:
		data.StatusClass = "none"
		data.StatusText = "No webhooks configured"
		data.StatusHref = logHref("", "")
	}
	if q := h.queries(); q != nil {
		rows, err := q.ListInstances(r.Context())
		if err != nil {
			h.fail(w, r, err)
			return
		}
		jobs, err := q.ListRunningJobOwners(r.Context())
		if err != nil {
			h.fail(w, r, err)
			return
		}
		data.Instances = buildInstances(rows, jobs)
	}
	h.render(w, r, "system", "", http.StatusOK, data)
}

// logHref is the delivery log, filtered by webhook and state when they are set.
func logHref(webhook, state string) string {
	q := url.Values{}
	if webhook != "" {
		q.Set("webhook", webhook)
	}
	if state != "" {
		q.Set("state", state)
	}
	if len(q) == 0 {
		return notificationsHref
	}
	return notificationsHref + "?" + q.Encode()
}

type deliveryRow struct {
	ID         int64
	Webhook    string
	Event      string
	Digest     string
	Href       string // the artifact page; empty when it is not linkable
	Repository string
	State      string
	Dot        string
	Status     string
	Attempts   int32
	At         time.Time
	NextRetry  time.Time
	Error      string
	Redeliver  string // a copyable command, set on failed rows only
}

type stateFilter struct {
	Label  string
	Href   string
	Active bool
}

type deliveriesPage struct {
	chrome
	Webhook string
	State   string
	Filters []stateFilter
	Rows    []deliveryRow
	Limit   int
	HasMore bool
	Clear   string
}

func dotFor(state string) string {
	switch state {
	case "delivered":
		return "ok"
	case "failed":
		return "bad"
	default:
		return "warn"
	}
}

func (h *handler) deliveryRows(ctx context.Context, rows []db.ListWebhookDeliveriesRow, link func(repo string, d model.Digest) string) []deliveryRow {
	out := make([]deliveryRow, 0, len(rows))
	for _, row := range rows {
		dr := deliveryRow{
			ID: row.ID, Webhook: row.Webhook, Event: row.Event, Digest: row.SubjectDigest,
			Repository: row.Repository, State: row.State, Dot: dotFor(row.State),
			Attempts: row.Attempts, At: row.CreatedAt, Error: row.LastError.String,
		}
		if row.LastStatus.Valid {
			dr.Status = strconv.Itoa(int(row.LastStatus.Int32))
		}
		if row.State == "pending" && row.JobRunAfter.Valid {
			dr.NextRetry = row.JobRunAfter.Time
		}
		if d, err := model.ParseDigest(row.SubjectDigest); err == nil && link != nil {
			dr.Href = link(row.Repository, d)
		}
		if row.State == "failed" {
			dr.Redeliver = h.redeliverCommand(row.ID)
		}
		out = append(out, dr)
	}
	return out
}

// redeliverCommand is what an administrator copies to redeliver; the UI never
// changes state itself.
func (h *handler) redeliverCommand(id int64) string {
	base := strings.TrimRight(h.opts.PublicURL, "/")
	if base == "" {
		base = "$SINDRI_URL"
	}
	return `curl -X POST -H "Authorization: Bearer $TOKEN" ` + base + "/api/v1/notifications/deliveries/" + strconv.FormatInt(id, 10) + "/redeliver"
}

// artifactLinker returns a link builder that only links a repository the
// caller may read, and remembers the answer for the request.
func (h *handler) artifactLinker(r *http.Request) func(repo string, d model.Digest) string {
	seen := map[string]bool{}
	return func(repo string, d model.Digest) string {
		ok, known := seen[repo]
		if !known {
			rp, err := h.opts.Registry.GetRepository(r.Context(), repo)
			ok = err == nil && readable(r, rp)
			seen[repo] = ok
		}
		if !ok {
			return ""
		}
		return artifactHref(repo, "", d)
	}
}

func (h *handler) notificationLog(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	webhook := r.URL.Query().Get("webhook")
	state := r.URL.Query().Get("state")
	switch state {
	case "pending", "delivered", "failed":
	default:
		state = ""
	}
	data := deliveriesPage{
		chrome:  h.chrome(r, "Notifications", crumb{"system", systemHref}, crumb{"notifications", ""}),
		Webhook: webhook, State: state, Limit: deliveryLogLimit,
	}
	for _, f := range []struct{ label, state string }{{"all", ""}, {"pending", "pending"}, {"delivered", "delivered"}, {"failed", "failed"}} {
		data.Filters = append(data.Filters, stateFilter{Label: f.label, Href: logHref(webhook, f.state), Active: f.state == state})
	}
	if webhook != "" {
		data.Clear = logHref("", state)
	}
	if q := h.queries(); q != nil {
		params := db.ListWebhookDeliveriesParams{RowLimit: deliveryLogLimit + 1}
		if webhook != "" {
			params.Webhook = pgtype.Text{String: webhook, Valid: true}
		}
		if state != "" {
			params.State = pgtype.Text{String: state, Valid: true}
		}
		rows, err := q.ListWebhookDeliveries(r.Context(), params)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		if len(rows) > deliveryLogLimit {
			rows, data.HasMore = rows[:deliveryLogLimit], true
		}
		data.Rows = h.deliveryRows(r.Context(), rows, h.artifactLinker(r))
	}
	h.render(w, r, "deliveries", "", http.StatusOK, data)
}

// artifactDeliveries lists the deliveries about one subject, for an
// administrator's artifact page. Anyone else gets nothing, because the webhook
// names are operator data.
func (h *handler) artifactDeliveries(r *http.Request, digest model.Digest) ([]deliveryRow, error) {
	q := h.queries()
	if q == nil || !principal(r).Admin {
		return nil, nil
	}
	rows, err := q.ListWebhookDeliveries(r.Context(), db.ListWebhookDeliveriesParams{
		SubjectDigest: pgtype.Text{String: digest.String(), Valid: true},
		RowLimit:      artifactDeliveryLimit,
	})
	if err != nil {
		return nil, err
	}
	return h.deliveryRows(r.Context(), rows, nil), nil
}
