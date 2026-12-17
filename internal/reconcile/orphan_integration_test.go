//go:build integration

package reconcile_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/reconcile"
	"github.com/spj/sindri/internal/registry"
)

func hosted(names ...string) string {
	docs := make([]string, 0, len(names))
	for _, n := range names {
		docs = append(docs, "kind: Repository\nmetadata: { name: "+n+" }\nspec: { type: hosted, protocol: pypi }\n")
	}
	return strings.Join(docs, "---\n")
}

func virtual(name, member string) string {
	return "---\nkind: Repository\nmetadata: { name: " + name + " }\nspec: { type: virtual, protocol: pypi, members: [{ ref: hosted/" + member + " }] }\n"
}

func (e *recEnv) orphaned(t *testing.T, name string) bool {
	t.Helper()
	repo, err := e.reg.GetRepository(t.Context(), name)
	if err != nil {
		t.Fatalf("GetRepository %s: %v", name, err)
	}
	return repo.Orphaned
}

// A repository the file no longer lists may be deleted through the API, and
// only then (SIN-160, ADR 17). Listing it again takes the permission back.
func TestDeleteRepository_OnlyOnceTheFileNoLongerListsIt(t *testing.T) {
	env := newRecEnv(t)
	file := reconcile.Options{Source: model.SourceFile}
	env.apply(t, parse(t, hosted("a", "b")), file)
	if err := env.reg.DeleteRepository(t.Context(), "b"); !errors.Is(err, registry.ErrConfigManaged) {
		t.Fatalf("deleting a repository the file lists: %v", err)
	}

	dry := file
	dry.DryRun = true
	env.apply(t, parse(t, hosted("a")), dry)
	if env.orphaned(t, "b") {
		t.Fatal("a dry run marked the repository as orphaned")
	}

	env.apply(t, parse(t, hosted("a")), file)
	if !env.orphaned(t, "b") || env.orphaned(t, "a") {
		t.Fatal("want b orphaned and a not")
	}

	res := env.apply(t, parse(t, hosted("a", "b")), file)
	if env.orphaned(t, "b") {
		t.Fatal("listing the repository again left it orphaned")
	}
	if len(res.Repositories.Updated) != 0 {
		t.Fatalf("listing it again reports drift: %+v", res.Repositories.Updated)
	}
	if err := env.reg.DeleteRepository(t.Context(), "b"); !errors.Is(err, registry.ErrConfigManaged) {
		t.Fatalf("deleting a repository the file lists again: %v", err)
	}

	env.apply(t, parse(t, hosted("a")), file)
	res = env.apply(t, parse(t, hosted("a")), file)
	if !slices.Equal(res.Repositories.Orphaned, []string{"b"}) {
		t.Fatalf("a second reconcile no longer reports the orphan: %+v", res.Repositories)
	}
	if err := env.reg.DeleteRepository(t.Context(), "b"); err != nil {
		t.Fatalf("deleting the orphan: %v", err)
	}
	if _, err := env.reg.GetRepository(t.Context(), "b"); !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("the orphan still exists: %v", err)
	}
}

// sindri apply has --prune for this, and the API stays out of its rows.
func TestDeleteRepository_RefusesAnOrphanOfSindriApply(t *testing.T) {
	env := newRecEnv(t)
	env.apply(t, parse(t, hosted("a", "b")), reconcile.Options{})
	env.apply(t, parse(t, hosted("a")), reconcile.Options{})
	if err := env.reg.DeleteRepository(t.Context(), "b"); !errors.Is(err, registry.ErrConfigManaged) || !strings.Contains(err.Error(), "--prune") {
		t.Fatalf("deleting an orphan sindri apply owns: %v", err)
	}
}

// Deleting a repository that other configuration still names would make the next
// start fail validation, so it is refused while anything names it.
func TestDeleteRepository_RefusesAnOrphanStillInUse(t *testing.T) {
	file := reconcile.Options{Source: model.SourceFile}

	t.Run("MemberOfAVirtual", func(t *testing.T) {
		env := newRecEnv(t)
		env.apply(t, parse(t, hosted("a")+virtual("all", "a")), file)
		env.apply(t, parse(t, virtual("all", "a")[4:]), file)
		if !env.orphaned(t, "a") {
			t.Fatal("a is not orphaned")
		}
		if err := env.reg.DeleteRepository(t.Context(), "a"); !errors.Is(err, registry.ErrInUse) || !strings.Contains(err.Error(), "all") {
			t.Fatalf("deleting a member: %v", err)
		}
	})

	t.Run("MandatoryInTheOrgPolicy", func(t *testing.T) {
		env := newRecEnv(t)
		env.apply(t, parse(t, hosted("a", "b")), file)
		env.apply(t, parse(t, "kind: OrgPolicy\nspec: { mode: hybrid, mandatoryRepos: [{ name: b }] }\n"), reconcile.Options{})
		env.apply(t, parse(t, hosted("a")), file)
		if err := env.reg.DeleteRepository(t.Context(), "b"); !errors.Is(err, registry.ErrInUse) || !strings.Contains(err.Error(), "mandatory") {
			t.Fatalf("deleting a mandatory repository: %v", err)
		}
	})
}

// A file whose repos section is gone lists nothing, so everything it declared
// before is orphaned. Rows of the other owners are not its business.
func TestOrphanFileRepositories_MarksOnlyWhatTheFileDeclared(t *testing.T) {
	env := newRecEnv(t)
	env.apply(t, parse(t, hosted("from-file")), reconcile.Options{Source: model.SourceFile})
	env.apply(t, parse(t, hosted("from-apply")), reconcile.Options{})
	if _, err := env.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "from-api", Type: model.RepoTypeHosted, Protocol: model.ProtocolPyPI,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := env.rec.OrphanFileRepositories(t.Context())
	if err != nil || !slices.Equal(got, []string{"from-file"}) {
		t.Fatalf("OrphanFileRepositories = %v, %v; want from-file", got, err)
	}
	if !env.orphaned(t, "from-file") || env.orphaned(t, "from-apply") || env.orphaned(t, "from-api") {
		t.Fatal("want only from-file orphaned")
	}
}
