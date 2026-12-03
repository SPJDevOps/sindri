//go:build integration

package db_test

import (
	"regexp"
	"slices"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/testsupport"
)

// TestSchema_RepositoryProtocolCheckMatchesServedProtocols fails when a
// protocol is added to model.Protocols without a migration that widens the
// repositories.protocol check, or the reverse.
func TestSchema_RepositoryProtocolCheckMatchesServedProtocols(t *testing.T) {
	database := testsupport.MigratedDB(t)
	var def string
	err := database.Pool().QueryRow(t.Context(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'repositories_protocol_check'`).Scan(&def)
	if err != nil {
		t.Fatalf("reading repositories_protocol_check: %v", err)
	}
	var inDB []string
	for _, m := range regexp.MustCompile(`'([^']+)'::text`).FindAllStringSubmatch(def, -1) {
		inDB = append(inDB, m[1])
	}
	var served []string
	for _, p := range model.Protocols() {
		served = append(served, string(p))
	}
	slices.Sort(inDB)
	slices.Sort(served)
	if !slices.Equal(inDB, served) {
		t.Errorf("repositories_protocol_check allows %q (%s), model.Protocols() is %q", inDB, def, served)
	}
}
