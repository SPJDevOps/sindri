package ui

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/model"
)

func TestSignatureOf(t *testing.T) {
	here, elsewhere := uuid.New(), uuid.New()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sig := func(repo uuid.UUID, at time.Time, meta string) evidence.Evidence {
		return evidence.Evidence{Type: model.EvidenceSignature, RepoID: repo, CreatedAt: at, Metadata: json.RawMessage(meta)}
	}
	keyless := `{"producer":"sindri","verified":"true","subject":"alice@example.com","issuer":"https://issuer.example"}`
	cases := []struct {
		name   string
		evs    []evidence.Evidence
		bundle bool
		noRepo bool
		want   signatureView
	}{
		{name: "nothing is unsigned", want: signatureView{State: signatureUnsigned}},
		{name: "bundle referrer alone is present", bundle: true, want: signatureView{State: signaturePresent}},
		{name: "keyless verification names subject and issuer", evs: []evidence.Evidence{sig(here, t0, keyless)}, bundle: true,
			want: signatureView{State: signatureVerified, Signer: "alice@example.com via https://issuer.example"}},
		{name: "key verification names the key id", evs: []evidence.Evidence{sig(here, t0, `{"producer":"sindri","verified":"true","key_id":"k1"}`)},
			want: signatureView{State: signatureVerified, Signer: "key k1"}},
		{name: "verified without a signer is still verified", evs: []evidence.Evidence{sig(here, t0, `{"producer":"sindri","verified":"true"}`)},
			want: signatureView{State: signatureVerified}},
		{name: "client-attached signature with empty metadata is not verified", evs: []evidence.Evidence{sig(uuid.Nil, t0, `{}`)}, want: signatureView{State: signatureUnsigned}},
		{name: "client-attached signature with no metadata and a bundle is present", evs: []evidence.Evidence{sig(uuid.Nil, t0, ``)}, bundle: true, want: signatureView{State: signaturePresent}},
		{name: "a client cannot claim to be the producer in someone else's name", evs: []evidence.Evidence{sig(here, t0, `{"producer":"ci","verified":"true"}`)}, want: signatureView{State: signatureUnsigned}},
		{name: "verified false does not count", evs: []evidence.Evidence{sig(here, t0, `{"producer":"sindri","verified":"false"}`)}, want: signatureView{State: signatureUnsigned}},
		{name: "verification made in another repository does not count", evs: []evidence.Evidence{sig(elsewhere, t0, keyless)}, bundle: true, want: signatureView{State: signaturePresent}},
		{name: "evidence with no repository never matches an unparsed repository id", evs: []evidence.Evidence{sig(uuid.Nil, t0, keyless)}, noRepo: true, want: signatureView{State: signatureUnsigned}},
		{name: "unreadable metadata does not count", evs: []evidence.Evidence{sig(here, t0, `[`)}, want: signatureView{State: signatureUnsigned}},
		{name: "a scan is not a signature", evs: []evidence.Evidence{{Type: model.EvidenceScan, RepoID: here, Metadata: json.RawMessage(keyless)}}, want: signatureView{State: signatureUnsigned}},
		{name: "newest verified row wins", evs: []evidence.Evidence{
			sig(here, t0.Add(time.Hour), `{"producer":"sindri","verified":"true","key_id":"new"}`),
			sig(here, t0, `{"producer":"sindri","verified":"true","key_id":"old"}`),
		}, want: signatureView{State: signatureVerified, Signer: "key new"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := here
			if tc.noRepo {
				repo = uuid.Nil
			}
			if got := signatureOf(tc.evs, repo, tc.bundle); got != tc.want {
				t.Errorf("signatureOf = %+v, want %+v", got, tc.want)
			}
		})
	}
}
