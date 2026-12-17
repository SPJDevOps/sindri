//go:build integration

package huggingface

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// historyRepo drives one hosted id for the history tests.
type historyRepo struct {
	f    *fixture
	id   string
	base string
}

func newHistoryRepo(f *fixture, id string) historyRepo {
	f.t.Helper()
	f.createID(writerToken, hostedRepo, id)
	return historyRepo{f: f, id: id, base: "/huggingface/" + hostedRepo + "/api/models/" + id}
}

// put commits one file to a branch and returns the commit.
func (h historyRepo) put(branch, summary, path string) string {
	h.f.t.Helper()
	return h.f.wantCommit(h.f.commitRoute(writerToken, hostedRepo, h.id, branch, commitBody(summary, "", []commitFile{{path: path, content: path}})))
}

// drop commits the deletion of one file.
func (h historyRepo) drop(branch, summary, path string) string {
	h.f.t.Helper()
	return h.f.wantCommit(h.f.commitRoute(writerToken, hostedRepo, h.id, branch, commitBody(summary, "", nil, path)))
}

func (h historyRepo) branch(name, start string) {
	h.f.t.Helper()
	h.f.wantStatus(h.f.postJSON(writerToken, h.base+"/branch/"+url.PathEscape(name), map[string]string{"startingPoint": start}), http.StatusOK)
}

func (h historyRepo) commits(rev string) []commitDoc {
	h.f.t.Helper()
	var docs []commitDoc
	h.f.wantStatus(h.f.get(h.base+"/commits/"+url.PathEscape(rev)), http.StatusOK).json(h.f.t, &docs)
	return docs
}

// wantTitles checks the history of a revision by the titles of its commits.
func (h historyRepo) wantTitles(rev string, want ...string) {
	h.f.t.Helper()
	got := []string{}
	for _, d := range h.commits(rev) {
		got = append(got, d.Title)
	}
	if !slices.Equal(got, want) {
		h.f.t.Errorf("history of %s = %q, want %q", rev, got, want)
	}
}

func TestHFCommits_ListsABranchNewestFirstInTheHubsShape(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	h := newHistoryRepo(f, "acme/widget")
	first := h.put("main", "one", "a.txt")
	second := h.put("main", "two\n\nwhy it changed", "b.txt")

	docs := h.commits("main")
	if len(docs) != 2 || docs[0].ID != second || docs[1].ID != first {
		t.Fatalf("history = %+v, want %s then %s", docs, second, first)
	}
	if docs[0].Title != "two" || docs[0].Message != "why it changed" || docs[1].Message != "" {
		t.Errorf("messages = %+v", docs)
	}
	if len(docs[0].Authors) != 1 || docs[0].Authors[0].User != "token:writer" {
		t.Errorf("authors = %+v, want the recorded actor", docs[0].Authors)
	}
	if at, err := time.Parse(commitDateFormat, docs[0].Date); err != nil || time.Since(at) > time.Hour {
		t.Errorf("date = %q: %v", docs[0].Date, err)
	}
	// The same history at the full ref name, at a commit, and through the virtual
	// repository.
	h.wantTitles("refs/heads/main", "two", "one")
	h.wantTitles(second, "two", "one")
	h.wantTitles(first, "one")
	v := f.wantStatus(f.get("/huggingface/"+virtualRepo+"/api/models/acme/widget/commits/main"), http.StatusOK)
	if d := f.get(h.base + "/commits/main"); string(d.body) != string(v.body) {
		t.Errorf("virtual = %s, want %s", v.body, d.body)
	}
}

func TestHFCommits_ARevertListsTheCommitTwiceAndAnEmptyCommitNotAtAll(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	h := newHistoryRepo(f, "acme/widget")
	first := h.put("main", "one", "a.txt")
	h.put("main", "two", "b.txt")
	h.put("main", "nothing new", "b.txt")
	if back := h.drop("main", "revert", "b.txt"); back != first {
		t.Fatalf("the revert is %s, want %s", back, first)
	}
	h.wantTitles("main", "revert", "two", "one")
}

func TestHFCommits_ABranchContinuesWhereItWasCreated(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	h := newHistoryRepo(f, "acme/widget")
	first := h.put("main", "one", "a.txt")
	h.put("main", "two", "b.txt")
	h.branch("dev", first)
	h.put("main", "three", "c.txt")
	h.wantTitles("dev", "one")
	h.put("dev", "dev one", "d.txt")
	h.branch("feature/x", "dev")
	h.put("dev", "dev two", "e.txt")
	h.put("feature/x", "feature", "f.txt")

	h.wantTitles("feature/x", "feature", "dev one", "one")
	h.wantTitles("dev", "dev two", "dev one", "one")
	h.wantTitles("main", "three", "two", "one")

	// A branch deleted and created again has the history of where it starts now.
	f.wantStatus(f.do(writerToken, http.MethodDelete, h.base+"/branch/dev", nil), http.StatusOK)
	h.branch("dev", "main")
	h.wantTitles("dev", "three", "two", "one")
}

func TestHFCommits_ATagShowsTheHistoryFromWhenItWasSet(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	h := newHistoryRepo(f, "acme/widget")
	h.put("main", "one", "a.txt")
	f.wantStatus(f.postJSON(writerToken, h.base+"/tag/main", map[string]string{"tag": "v1"}), http.StatusOK)
	h.put("main", "two", "b.txt")
	h.drop("main", "revert", "b.txt")
	h.wantTitles("v1", "one")
	h.wantTitles("refs/tags/v1", "one")
}

func TestHFCommits_AnIDCommittedInTwoSpellingsHasOneHistory(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	h := newHistoryRepo(f, "Acme/Widget")
	h.put("main", "one", "a.txt")
	lower := historyRepo{f: f, id: "acme/widget", base: "/huggingface/" + hostedRepo + "/api/models/acme/widget"}
	lower.put("main", "two", "b.txt")
	h.put("main", "three", "c.txt")
	h.wantTitles("main", "three", "two", "one")
	lower.wantTitles("main", "three", "two", "one")
}

func TestHFCommits_ANameUsedAgainDoesNotShowItsPredecessorsHistory(t *testing.T) {
	t.Run("the id was emptied", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{})
		h := newHistoryRepo(f, "acme/widget")
		first := h.put("main", "old one", "a.txt")
		h.put("main", "old two", "b.txt")
		if _, err := f.reg.DeleteHFRepoID(t.Context(), hostedRepo, model.HFModels, "acme/widget", "admin"); err != nil {
			t.Fatalf("DeleteHFRepoID: %v", err)
		}
		// The same tree, so the same commit id as the predecessor's first commit.
		if again := h.put("main", "new one", "a.txt"); again != first {
			t.Fatalf("commit = %s, want %s", again, first)
		}
		h.wantTitles("main", "new one")
		h.wantTitles(first, "new one")
	})
	t.Run("a commit that waited for the deletion is kept", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{})
		h := newHistoryRepo(f, "acme/widget")
		h.put("main", "old one", "a.txt")
		if _, err := f.reg.DeleteHFRepoID(t.Context(), hostedRepo, model.HFModels, "acme/widget", "admin"); err != nil {
			t.Fatalf("DeleteHFRepoID: %v", err)
		}
		h.put("main", "waited", "a.txt")
		// Its transaction began before the deletion's and took the lock after it, so
		// its time is the earlier of the two. The table refuses the update otherwise.
		for _, sql := range []string{
			`ALTER TABLE hf_ref_events DISABLE TRIGGER hf_ref_events_no_update_or_delete`,
			`UPDATE hf_ref_events SET at = (SELECT max(deleted_at) FROM hf_repo_deletions) - interval '1 millisecond' WHERE message = 'waited'`,
			`ALTER TABLE hf_ref_events ENABLE TRIGGER hf_ref_events_no_update_or_delete`,
		} {
			if _, err := f.data.Pool().Exec(t.Context(), sql); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		h.wantTitles("main", "waited")
	})
	t.Run("an emptied id that had no ref left", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{})
		h := newHistoryRepo(f, "acme/widget")
		h.put("dev", "old one", "a.txt")
		f.wantStatus(f.do(writerToken, http.MethodDelete, h.base+"/branch/dev", nil), http.StatusOK)
		if _, err := f.reg.DeleteHFRepoID(t.Context(), hostedRepo, model.HFModels, "acme/widget", "admin"); err != nil {
			t.Fatalf("DeleteHFRepoID: %v", err)
		}
		h.put("main", "new one", "a.txt")
		h.wantTitles("main", "new one")
	})
	t.Run("the repository was deleted", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{})
		commit := func(message string) {
			t.Helper()
			if _, err := f.reg.CommitHF(t.Context(), registry.CommitHFParams{
				Repo: "hf-temp", Kind: model.HFModels, ID: "acme/widget", Actor: "seed", Message: message,
				Put: []registry.HFPut{{Path: "a.txt", Body: strings.NewReader("a"), Size: 1}},
			}); err != nil {
				t.Fatalf("CommitHF: %v", err)
			}
		}
		f.create(registry.CreateRepositoryParams{Name: "hf-temp", Type: model.RepoTypeHosted})
		commit("old")
		if err := f.reg.DeleteRepository(t.Context(), "hf-temp"); err != nil {
			t.Fatalf("DeleteRepository: %v", err)
		}
		f.create(registry.CreateRepositoryParams{Name: "hf-temp", Type: model.RepoTypeHosted})
		commit("new")
		h := historyRepo{f: f, id: "acme/widget", base: "/huggingface/hf-temp/api/models/acme/widget"}
		h.wantTitles("main", "new")
	})
}

func TestHFCommits_PagesThroughTheLinkHeader(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	var want []string
	for i := range 2*commitsPageSize + 1 {
		content := fmt.Sprint(i)
		res, err := f.reg.CommitHF(t.Context(), registry.CommitHFParams{
			Repo: hostedRepo, Kind: model.HFDatasets, ID: "acme/data", Actor: "seed", Message: content,
			Put: []registry.HFPut{{Path: "n.txt", Body: strings.NewReader(content), Size: int64(len(content))}},
		})
		if err != nil {
			t.Fatalf("CommitHF: %v", err)
		}
		want = append(want, res.Commit)
	}
	slices.Reverse(want)

	base := "/huggingface/" + hostedRepo + "/api/datasets/acme/data/commits/"
	var got []string
	var sizes []int
	for path := base + "refs%2Fheads%2Fmain"; path != ""; {
		r := f.wantStatus(f.get(path), http.StatusOK)
		var docs []commitDoc
		r.json(t, &docs)
		sizes = append(sizes, len(docs))
		for _, d := range docs {
			got = append(got, d.ID)
		}
		link := r.header.Get("Link")
		if link == "" {
			break
		}
		target, ok := strings.CutPrefix(link, "<"+f.ts.URL+base+"refs%2Fheads%2Fmain?")
		query, end := strings.CutSuffix(target, `>; rel="next"`)
		if !ok || !end {
			t.Fatalf("Link = %s, want an absolute URL on publicUrl", link)
		}
		path = base + "refs%2Fheads%2Fmain?" + query
	}
	if !slices.Equal(sizes, []int{commitsPageSize, commitsPageSize, 1}) {
		t.Errorf("page sizes = %v", sizes)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the pages hold %d commits that differ from the %d made", len(got), len(want))
	}
}

func TestHFCommits_AChainOfBranchesLongerThanOneWalkEndsAtItsCommit(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	h := newHistoryRepo(f, "acme/widget")
	h.put("main", "one", "a.txt")
	h.put("main", "two", "b.txt")
	prev := "main"
	// One more than a walk, so that a walk ends on a branch creation.
	for i := range hfWalkForTest + 1 {
		name := fmt.Sprintf("b%d", i)
		if err := f.reg.AddHFRef(t.Context(), hostedRepo, model.HFModels, "acme/widget", name, "branch", prev, "seed", ""); err != nil {
			t.Fatalf("AddHFRef: %v", err)
		}
		prev = name
	}
	h.wantTitles(prev, "two", "one")
}

// hfWalkForTest is the registry's hfHistoryBatch.
const hfWalkForTest = 100

func TestHFCommits_WithoutAPublicURLOnlyASecondPageFails(t *testing.T) {
	f := newFixture(t, fixtureOptions{noPublicURL: true})
	path := "/huggingface/" + hostedRepo + "/api/models/acme/widget/commits/main"
	for i := range commitsPageSize + 1 {
		f.commit(hostedRepo, "acme/widget", map[string]string{"n.txt": fmt.Sprint(i)})
		if i == commitsPageSize-1 {
			f.wantStatus(f.get(path), http.StatusOK)
		}
	}
	f.wantStatus(f.get(path), http.StatusInternalServerError)
}

func TestHFCommits_Refusals(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	h := newHistoryRepo(f, "acme/widget")
	h.put("main", "one", "a.txt")
	other := newHistoryRepo(f, "acme/other")
	other.put("main", "other", "z.txt")
	foreign := f.count(`SELECT max(id) FROM hf_ref_events WHERE package = 'models/acme/other'`)

	for _, tt := range []struct {
		name, token, path string
		status            int
		code              string
	}{
		{"a reader", readerToken, h.base + "/commits/main", http.StatusOK, ""},
		{"a caller who may not read", outsiderToken, h.base + "/commits/main", http.StatusNotFound, "RepoNotFound"},
		{"a missing revision", readerToken, h.base + "/commits/nope", http.StatusNotFound, "RevisionNotFound"},
		{"a missing id", readerToken, "/huggingface/" + hostedRepo + "/api/models/acme/none/commits/main", http.StatusNotFound, "RepoNotFound"},
		{"a model id asked for as a dataset", readerToken, "/huggingface/" + hostedRepo + "/api/datasets/acme/widget/commits/main", http.StatusNotFound, "RepoNotFound"},
		{"a cursor that is not a number", readerToken, h.base + "/commits/main?cursor=x", http.StatusBadRequest, ""},
		{"a cursor of another id", readerToken, fmt.Sprintf("%s/commits/main?cursor=%d", h.base, foreign), http.StatusBadRequest, ""},
		{"a proxy", adminToken, "/huggingface/" + proxyRepo + "/api/models/upstream/model/commits/main", http.StatusNotFound, "EntryNotFound"},
		{"an id only the proxy member could have", adminToken, "/huggingface/" + virtualRepo + "/api/models/upstream/model/commits/main", http.StatusNotFound, "EntryNotFound"},
		{"an id of a claimed organisation", adminToken, "/huggingface/" + virtualRepo + "/api/models/acme/none/commits/main", http.StatusNotFound, "RepoNotFound"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := f.do(tt.token, http.MethodGet, tt.path, nil)
			if r.status != tt.status || r.header.Get("X-Error-Code") != tt.code {
				t.Errorf("= %d %q %s, want %d %q", r.status, r.header.Get("X-Error-Code"), r.body, tt.status, tt.code)
			}
		})
	}
}
