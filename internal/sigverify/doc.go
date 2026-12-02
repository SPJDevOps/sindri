// Package sigverify verifies the Sigstore signatures that cosign pushes to
// Sindri as OCI referrers, for the promotion gate (ADR 36).
//
// It reads the bundles through the CAS, only after a placement check in the
// repository being promoted into (invariant I2), and verifies them with
// sigstore-go against the identities and keys a gate names. It depends on cas,
// db, and model, so lifecycle may call it.
package sigverify
