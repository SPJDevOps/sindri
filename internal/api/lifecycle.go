package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/queue"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/scanjob"
)

// maxEvidenceBytes bounds one evidence document. SBOMs for large images run to
// tens of megabytes; anything bigger is not a document a gate needs to hold.
const maxEvidenceBytes = 64 << 20

// mountIdentity adds the subject, evidence, lifecycle, and decision routes.
func (a *api) mountIdentity(r chi.Router) {
	r.Get("/lifecycle/stages", a.listStages)
	r.Put("/lifecycle/stages", a.setStages)

	r.Route("/subjects/{digest}", func(r chi.Router) {
		r.Get("/", a.getSubject)
		r.Post("/evidence", a.attachEvidence)
		r.Get("/evidence", a.listEvidence)
		r.Get("/evidence/{id}", a.getEvidence)
		r.Post("/promote", a.promote)
		r.Post("/revoke", a.revoke)
		r.Post("/scan", a.scanSubject)
		r.Get("/events", a.listEvents)
	})

	r.Get("/decisions", a.decide)
	r.Get("/audit", a.audit)
}

// pathDigest parses the {digest} URL parameter at the edge, so the services
// below never see a malformed one.
func (a *api) pathDigest(w http.ResponseWriter, r *http.Request) (model.Digest, bool) {
	d, err := model.ParseDigest(chi.URLParam(r, "digest"))
	if err != nil {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_DIGEST", "digest must be algorithm:hex")
		return model.Digest{}, false
	}
	return d, true
}

type stageJSON struct {
	Name  string     `json:"name"`
	Gates []gateJSON `json:"gates"`
}

// gateJSON is one gate rule on the wire. It is decoded as raw JSON and parsed
// by lifecycle.ParseGateRule, the one validator for every spelling.
type gateJSON json.RawMessage

func (g *gateJSON) UnmarshalJSON(b []byte) error {
	*g = append((*g)[:0], b...)
	return nil
}

func (g gateJSON) MarshalJSON() ([]byte, error) { return json.RawMessage(g), nil }

type stagesBody struct {
	Stages []stageJSON `json:"stages"`
}

func (a *api) listStages(w http.ResponseWriter, r *http.Request) {
	stages, err := a.lifecycle.ListStages(r.Context())
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	a.writeStages(w, r, stages)
}

func (a *api) setStages(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r, "change the lifecycle stages") {
		return
	}
	var body stagesBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_JSON", "request body must be {\"stages\": [...]}")
		return
	}
	specs := make([]lifecycle.StageSpec, 0, len(body.Stages))
	for _, s := range body.Stages {
		spec := lifecycle.StageSpec{Name: s.Name}
		for _, g := range s.Gates {
			rule, err := lifecycle.ParseGateRule(g)
			if err != nil {
				a.writeLifecycleError(w, r, err)
				return
			}
			spec.Gates = append(spec.Gates, rule)
		}
		specs = append(specs, spec)
	}
	stages, err := a.lifecycle.SetStages(r.Context(), specs)
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	a.writeStages(w, r, stages)
}

func (a *api) writeStages(w http.ResponseWriter, r *http.Request, stages []lifecycle.Stage) {
	body, err := stagesResponse(stages)
	if err != nil {
		a.writeError(w, r, http.StatusInternalServerError, "INTERNAL", "internal error")
		return
	}
	a.writeJSON(w, r, http.StatusOK, body)
}

func stagesResponse(stages []lifecycle.Stage) (stagesBody, error) {
	out := stagesBody{Stages: make([]stageJSON, 0, len(stages))}
	for _, s := range stages {
		js := stageJSON{Name: s.Name, Gates: make([]gateJSON, 0, len(s.Gates))}
		for _, g := range s.Gates {
			b, err := json.Marshal(g)
			if err != nil {
				return stagesBody{}, fmt.Errorf("encoding gate %s: %w", g, err)
			}
			js.Gates = append(js.Gates, gateJSON(b))
		}
		out.Stages = append(out.Stages, js)
	}
	return out, nil
}

type subjectResponse struct {
	Digest     string               `json:"digest"`
	Kind       string               `json:"kind"`
	Size       int64                `json:"size"`
	CreatedAt  string               `json:"created_at"`
	Owners     []string             `json:"owners"`
	Provenance []provenanceResponse `json:"provenance"`
	States     []stateResponse      `json:"states"`
}

type provenanceResponse struct {
	SourceType string `json:"source_type"`
	SourceRef  string `json:"source_ref,omitempty"`
	BuildRef   string `json:"build_ref,omitempty"`
	RecordedAt string `json:"recorded_at"`
}

type stateResponse struct {
	Repository string `json:"repository"`
	Stage      string `json:"stage"`
	Action     string `json:"action"`
	Actor      string `json:"actor"`
	At         string `json:"at"`
}

func (a *api) getSubject(w http.ResponseWriter, r *http.Request) {
	digest, ok := a.pathDigest(w, r)
	if !ok || !a.requireSubject(w, r, digest, auth.RoleRead) {
		return
	}
	s, err := a.lifecycle.GetSubject(r.Context(), digest)
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	all, readable, _, err := a.readableRepositories(r)
	if err != nil {
		a.writeRegistryError(w, r, err)
		return
	}
	resp := subjectResponse{
		Digest:     s.Digest.String(),
		Kind:       string(s.Kind),
		Size:       s.Size,
		CreatedAt:  timestamp(s.CreatedAt),
		Owners:     visibleOwners(s.Owners, all, readable),
		Provenance: make([]provenanceResponse, 0, len(s.Provenance)),
		States:     make([]stateResponse, 0, len(s.States)),
	}
	for _, p := range s.Provenance {
		resp.Provenance = append(resp.Provenance, provenanceResponse{
			SourceType: p.SourceType,
			SourceRef:  p.SourceRef,
			BuildRef:   p.BuildRef,
			RecordedAt: timestamp(p.RecordedAt),
		})
	}
	for _, st := range s.States {
		if !all && !readable[st.Repository] {
			continue
		}
		resp.States = append(resp.States, stateResponse{
			Repository: st.Repository,
			Stage:      st.Stage,
			Action:     string(st.Action),
			Actor:      st.Actor,
			At:         timestamp(st.At),
		})
	}
	a.writeJSON(w, r, http.StatusOK, resp)
}

type evidenceResponse struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	CreatedAt string `json:"created_at"`
	CreatedBy string `json:"created_by"`
	// Metadata is read-only here: only the worker writes it.
	Metadata json.RawMessage `json:"metadata"`
}

func evidenceJSON(ev evidence.Evidence) evidenceResponse {
	return evidenceResponse{
		ID:        ev.ID,
		Type:      string(ev.Type),
		MediaType: ev.MediaType,
		Digest:    ev.Digest.String(),
		Size:      ev.Size,
		CreatedAt: timestamp(ev.CreatedAt),
		CreatedBy: ev.CreatedBy,
		Metadata:  metadataOrEmpty(ev.Metadata),
	}
}

func metadataOrEmpty(m json.RawMessage) json.RawMessage {
	if len(m) == 0 {
		return json.RawMessage(`{}`)
	}
	return m
}

func (a *api) attachEvidence(w http.ResponseWriter, r *http.Request) {
	digest, ok := a.pathDigest(w, r)
	if !ok || !a.requireSubject(w, r, digest, auth.RoleWrite) {
		return
	}
	size := int64(-1)
	if r.ContentLength > maxEvidenceBytes {
		a.writeError(w, r, http.StatusRequestEntityTooLarge, "TOO_LARGE", "evidence document is too large")
		return
	}
	if r.ContentLength >= 0 {
		size = r.ContentLength
	}
	ev, err := a.evidence.Attach(r.Context(), evidence.AttachParams{
		Subject:   digest,
		Type:      model.EvidenceType(r.URL.Query().Get("type")),
		MediaType: r.Header.Get("Content-Type"),
		Body:      http.MaxBytesReader(w, r.Body, maxEvidenceBytes),
		Size:      size,
		Actor:     actor(r),
		// Metadata is deliberately never taken from the request: it marks
		// evidence Sindri itself produced (ADR 29), so a client gets {}.
	})
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			a.writeError(w, r, http.StatusRequestEntityTooLarge, "TOO_LARGE", "evidence document is too large")
			return
		}
		a.writeLifecycleError(w, r, err)
		return
	}
	a.writeJSON(w, r, http.StatusCreated, evidenceJSON(ev))
}

// evidenceReader is the caller's read access to the repositories that
// Sindri-produced evidence is tied to (ADR 36). Reading a subject is allowed
// through any repository that holds it; reading a verification is allowed
// only through the repository it was made in.
func (a *api) evidenceReader(r *http.Request) evidence.Reader {
	return evidence.ReadableBy(principal(r), a.reg.GetRepositoryByID, func(err error) bool { return errors.Is(err, registry.ErrNotFound) })
}

func (a *api) listEvidence(w http.ResponseWriter, r *http.Request) {
	digest, ok := a.pathDigest(w, r)
	if !ok || !a.requireSubject(w, r, digest, auth.RoleRead) {
		return
	}
	list, err := a.evidence.List(r.Context(), digest, a.evidenceReader(r))
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	items := make([]evidenceResponse, 0, len(list))
	for _, ev := range list {
		items = append(items, evidenceJSON(ev))
	}
	a.writeJSON(w, r, http.StatusOK, listResponse[evidenceResponse]{Items: items})
}

func (a *api) getEvidence(w http.ResponseWriter, r *http.Request) {
	digest, ok := a.pathDigest(w, r)
	if !ok || !a.requireSubject(w, r, digest, auth.RoleRead) {
		return
	}
	ev, rc, err := a.evidence.Open(r.Context(), digest, chi.URLParam(r, "id"), a.evidenceReader(r))
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Type", ev.MediaType)
	w.Header().Set("Content-Length", strconv.FormatInt(ev.Size, 10))
	w.Header().Set("X-Sindri-Digest", ev.Digest.String())
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, rc); err != nil {
		// Headers are sent; cut the connection so a short body is not
		// mistaken for a complete document (ADR 14).
		panic(http.ErrAbortHandler)
	}
}

type changeBody struct {
	Repository string `json:"repository"`
	Stage      string `json:"stage"`
	Reason     string `json:"reason"`
}

type eventResponse struct {
	ID         int64  `json:"id"`
	Digest     string `json:"digest"`
	Repository string `json:"repository"`
	Stage      string `json:"stage"`
	Action     string `json:"action"`
	Actor      string `json:"actor"`
	Reason     string `json:"reason,omitempty"`
	At         string `json:"at"`
	// EvidenceIDs are the evidence rows the stage's gates read (approve only).
	EvidenceIDs []string `json:"evidence_ids,omitempty"`
}

func eventJSON(ev lifecycle.Event) eventResponse {
	return eventResponse{
		ID:         ev.ID,
		Digest:     ev.Digest.String(),
		Repository: ev.Repository,
		Stage:      ev.Stage,
		Action:     string(ev.Action),
		Actor:      ev.Actor,
		Reason:     ev.Reason,
		At:         timestamp(ev.At),

		EvidenceIDs: ev.EvidenceIDs,
	}
}

func (a *api) promote(w http.ResponseWriter, r *http.Request) {
	a.change(w, r, a.lifecycle.Promote)
}

func (a *api) revoke(w http.ResponseWriter, r *http.Request) {
	a.change(w, r, a.lifecycle.Revoke)
}

func (a *api) change(w http.ResponseWriter, r *http.Request, apply func(context.Context, lifecycle.ChangeParams) (lifecycle.Event, error)) {
	digest, ok := a.pathDigest(w, r)
	if !ok {
		return
	}
	var body changeBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_JSON", "request body must be {\"repository\", \"stage\", \"reason\"}")
		return
	}
	// Promoting and revoking are writes to the repository whose ledger rows
	// they append.
	if _, ok := a.requireRepo(w, r, body.Repository, auth.RoleWrite); !ok {
		return
	}
	ev, err := apply(r.Context(), lifecycle.ChangeParams{
		Digest:     digest,
		Repository: body.Repository,
		Stage:      body.Stage,
		Actor:      actor(r),
		Reason:     body.Reason,
	})
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	a.writeJSON(w, r, http.StatusCreated, eventJSON(ev))
}

func (a *api) listEvents(w http.ResponseWriter, r *http.Request) {
	digest, ok := a.pathDigest(w, r)
	if !ok || !a.requireSubject(w, r, digest, auth.RoleRead) {
		return
	}
	events, err := a.lifecycle.Events(r.Context(), digest)
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	// Reading one owner of a subject is not reading every repository it was
	// promoted in: events elsewhere would disclose those repositories' names.
	all, readable, _, err := a.readableRepositories(r)
	if err != nil {
		a.writeRegistryError(w, r, err)
		return
	}
	items := make([]eventResponse, 0, len(events))
	for _, ev := range events {
		if all || readable[ev.Repository] {
			items = append(items, eventJSON(ev))
		}
	}
	a.writeJSON(w, r, http.StatusOK, listResponse[eventResponse]{Items: items})
}

type decisionResponse struct {
	Digest      string             `json:"digest"`
	Environment string             `json:"environment"`
	Decision    string             `json:"decision"`
	Reason      string             `json:"reason"`
	Approvals   []approvalResponse `json:"approvals"`
}

type approvalResponse struct {
	Repository string `json:"repository"`
	Actor      string `json:"actor"`
	Reason     string `json:"reason,omitempty"`
	At         string `json:"at"`
}

// decide answers "is exactly this digest approved for this environment?" It
// always answers 200 with approved or denied for a well-formed question, so
// an admission controller never has to interpret a 404 as a policy decision.
//
// Every answer is recorded with the caller's subject (ADR 40). The optional
// cluster, namespace and workload query parameters say where the question
// came from and are recorded with it; they never change the answer.
//
// The answer is for any authenticated caller, since an admission controller
// asks with whatever credential it holds. The approvals behind it are not:
// each names a repository, an actor, and a reason, so only those from
// repositories the caller may read are listed (ADR 18).
func (a *api) decide(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	digest, err := model.ParseDigest(query.Get("digest"))
	if err != nil {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_DIGEST", "digest must be algorithm:hex")
		return
	}
	environment := query.Get("environment")
	if environment == "" {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "environment is required")
		return
	}
	// The environment is recorded and shown to other readers, so it is
	// validated like the context parameters (security rule 5).
	if !validContext(environment) {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT",
			"environment must be at most 253 characters of letters, digits, '-', '_', '.', ':' or '/'")
		return
	}
	caller := lifecycle.DecisionCaller{Subject: actor(r)}
	for _, f := range []struct {
		param string
		dst   *string
	}{{"cluster", &caller.Cluster}, {"namespace", &caller.Namespace}, {"workload", &caller.Workload}} {
		v := query.Get(f.param)
		if !validContext(v) {
			a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT",
				f.param+" must be at most 253 characters of letters, digits, '-', '_', '.', ':' or '/'")
			return
		}
		*f.dst = v
	}
	d, err := a.lifecycle.Decide(r.Context(), digest, environment, caller)
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	all, readable, _, err := a.readableRepositories(r)
	if err != nil {
		a.writeError(w, r, http.StatusInternalServerError, "INTERNAL", "internal error")
		return
	}
	resp := decisionResponse{
		Digest:      d.Digest.String(),
		Environment: d.Environment,
		Decision:    "denied",
		Reason:      d.Reason,
		Approvals:   make([]approvalResponse, 0, len(d.Approvals)),
	}
	if d.Approved {
		resp.Decision = "approved"
	}
	for _, ap := range d.Approvals {
		if !all && !readable[ap.Repository] {
			continue
		}
		resp.Approvals = append(resp.Approvals, approvalResponse{
			Repository: ap.Repository,
			Actor:      ap.Actor,
			Reason:     ap.Reason,
			At:         timestamp(ap.At),
		})
	}
	a.writeJSON(w, r, http.StatusOK, resp)
}

// maxContextLen is the longest cluster, namespace or workload a caller may
// name: a Kubernetes DNS subdomain.
const maxContextLen = 253

// validContext accepts the empty string (the parameter is optional) and
// Kubernetes-name-like values. They are stored and shown, so the charset is
// narrow rather than whatever a URL can carry.
func validContext(v string) bool {
	if len(v) > maxContextLen {
		return false
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == ':', c == '/':
		default:
			return false
		}
	}
	return true
}

func (a *api) writeLifecycleError(w http.ResponseWriter, r *http.Request, err error) {
	var gate *lifecycle.GateError
	switch {
	case errors.As(err, &gate):
		a.writeJSON(w, r, http.StatusConflict, ErrorBody{
			Code:      "GATE_FAILED",
			Message:   gate.Error(),
			RequestID: a.requestID(r.Context()),
			Missing:   gate.Missing,

			Violations: gate.Violations,
		})
	case errors.Is(err, lifecycle.ErrSubjectNotFound), errors.Is(err, evidence.ErrSubjectNotFound):
		a.writeError(w, r, http.StatusNotFound, "SUBJECT_NOT_FOUND", "no hosted artifact has this digest")
	case errors.Is(err, lifecycle.ErrRepositoryNotFound):
		a.writeError(w, r, http.StatusNotFound, "NOT_FOUND", err.Error())
	case errors.Is(err, lifecycle.ErrNotPlaced):
		a.writeError(w, r, http.StatusNotFound, "NOT_PLACED", err.Error())
	case errors.Is(err, evidence.ErrNotFound):
		a.writeError(w, r, http.StatusNotFound, "NOT_FOUND", "evidence not found")
	case errors.Is(err, lifecycle.ErrUnknownStage):
		a.writeError(w, r, http.StatusBadRequest, "UNKNOWN_STAGE", err.Error())
	case errors.Is(err, lifecycle.ErrNotPromotable):
		a.writeError(w, r, http.StatusConflict, "NOT_PROMOTABLE", err.Error())
	case errors.Is(err, lifecycle.ErrNotApproved):
		a.writeError(w, r, http.StatusConflict, "NOT_APPROVED", err.Error())
	case errors.Is(err, lifecycle.ErrStageInUse):
		a.writeError(w, r, http.StatusConflict, "STAGE_IN_USE", err.Error())
	case errors.Is(err, lifecycle.ErrInvalidInput), errors.Is(err, evidence.ErrInvalidInput):
		a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
	default:
		a.writeError(w, r, http.StatusInternalServerError, "INTERNAL", "internal error")
	}
}

func timestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// scanSubject enqueues a scan of one subject (ADR 31). The caller needs write
// on a hosted repository that owns it; the scan job carries that repository,
// because the scanner reads only blobs the repository places (I2). A scan
// already queued or running is returned instead of a second one.
func (a *api) scanSubject(w http.ResponseWriter, r *http.Request) {
	digest, ok := a.pathDigest(w, r)
	if !ok {
		return
	}
	if !a.requireSubject(w, r, digest, auth.RoleWrite) {
		return
	}
	if !a.scanEnabled {
		a.writeError(w, r, http.StatusConflict, "SCANNING_DISABLED", "scanning is not enabled on this server")
		return
	}
	s, err := a.lifecycle.GetSubject(r.Context(), digest)
	if err != nil {
		a.writeLifecycleError(w, r, err)
		return
	}
	repo, found, err := a.writableOwner(r, digest, s.Owners)
	if err != nil {
		a.writeRegistryError(w, r, err)
		return
	}
	if !found {
		a.writeError(w, r, http.StatusConflict, "NO_HOSTED_REPOSITORY", "no hosted repository holds this subject")
		return
	}
	args, err := json.Marshal(scanjob.Args{Digest: digest.String(), Kind: string(s.Kind), Repository: repo})
	if err != nil {
		a.writeError(w, r, http.StatusInternalServerError, "INTERNAL", "internal error")
		return
	}
	job, _, err := a.queue.Enqueue(r.Context(), queue.EnqueueParams{
		Kind:      scanjob.JobKind,
		Args:      args,
		DedupeKey: scanjob.DedupeKey(digest.String()),
		CreatedBy: scanjob.Actor,
	})
	if err != nil {
		a.writeError(w, r, http.StatusInternalServerError, "INTERNAL", "internal error")
		return
	}
	if !principal(r).Admin {
		// GET /jobs/{id} is administrator-only, and attempts and last_error
		// are job internals.
		a.writeJSON(w, r, http.StatusAccepted, scanAccepted{ID: job.ID, Kind: job.Kind, State: string(job.State)})
		return
	}
	w.Header().Set("Location", "/api/v1/jobs/"+strconv.FormatInt(job.ID, 10))
	a.writeJSON(w, r, http.StatusAccepted, jobJSON(job))
}

// scanAccepted is the re-scan response for a caller who is not an
// administrator.
type scanAccepted struct {
	ID    int64  `json:"id"`
	Kind  string `json:"kind"`
	State string `json:"state"`
}

// writableOwner returns the lowest-named hosted owner repository among owners
// the caller may write (an administrator may write any) that still places the
// subject. Owner rows outlive a placement, so placement is checked with
// Registry.CheckPlacement (invariant I2).
func (a *api) writableOwner(r *http.Request, digest model.Digest, owners []string) (string, bool, error) {
	var names []string
	for _, o := range owners {
		if name, ok := strings.CutPrefix(o, registry.OwnerPrefix); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	p := principal(r)
	for _, name := range names {
		repo, err := a.reg.GetRepository(r.Context(), name)
		if errors.Is(err, registry.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if repo.Type != model.RepoTypeHosted {
			continue
		}
		if auth.Authorize(p, repo, auth.RoleWrite) != nil {
			continue
		}
		err = a.reg.CheckPlacement(r.Context(), name, digest)
		if errors.Is(err, registry.ErrNotPlaced) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		return name, true, nil
	}
	return "", false, nil
}
