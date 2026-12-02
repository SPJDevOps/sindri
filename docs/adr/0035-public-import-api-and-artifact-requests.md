# 35. A public import API and artifact requests, for air-gapped upstreams

- **Status:** Proposed
- **Date:** 2026-11-30
- **Relates to:** [ADR 14](0014-proxy-cache-and-virtual-resolution.md),
  [ADR 18](0018-authentication-and-rbac-in-v1.md),
  [ADR 33](0033-open-source-boundary-and-cncf.md),
  [ADR 34](0034-webhook-notifications.md)

## Context

An air-gapped Sindri has no upstream it can reach, so its proxy repositories have nothing
to fetch from. Artifacts still get in, through a transfer tool on the connected side such as
Fridr's commercial Bifröst, a data diode, or a person carrying files across. How that works
depends on the site. The tool may run entirely on the connected (low) side, where Sindri
cannot call it, or have its API on the same side as Sindri. The artifact may land on a
share, in a bucket, or on another system the customer's own flow controls.

Sindri should be able to sit at the end of any of these setups without knowing which tool
is on the other side. ADR 33 keeps the open project complete by itself: paid products are
built beside it, not inside it.

## Decision

1. **Sindri integrates through a public, versioned API only.** No code in Sindri names a
   particular transfer tool. Bifröst is one client among others, along with customers' own
   scripts.
2. **Import API.** `POST /api/v1/import` takes either a bundle (a tar holding
   `manifest.json` and the files) or a single format-native file plus the same metadata,
   and imports it into the hosted repository configured for that format.
   - It uses a normal Sindri token, and RBAC applies (ADR 18).
   - Imported artifacts go through the same publish checks, scanning and lifecycle as an
     upload.
   - The manifest holds: spec version, format, name, version, files with sha256, source
     URL, an optional external request id, and created-at.
   - Sindri hashes the bytes and compares them with the manifest before committing.
   - A format Sindri does not host yet is refused with a clear error.
   - The API and the manifest are published as an OpenAPI spec, with a reference import
     script that a customer's flow can call from a share or bucket. Watching folders stays
     outside Sindri.
3. **Artifact requests.** A proxy repository can have an upstream of kind `offline`.
   - A cache miss there, or a user's explicit request, records an *artifact request*
     (`GET /api/v1/requests`, with status `open | fulfilled | cancelled`).
   - Recording a request emits an `artifact.requested` webhook event. That is an additive
     event on ADR 34.
   - An import carrying the request's id marks the request fulfilled.
4. **Layouts this supports.**
   - When the transfer tool's API is reachable from Sindri's side, a small adapter owned
     by that tool receives the webhook and starts the download. This works end to end
     with no person involved.
   - When the tool runs entirely on the connected side, a person reads the request list
     and submits the requests there. The import path is unchanged.

## Consequences

- Customers can automate imports with any tool, and Bifröst ships its own adapter and
  import script without changing Sindri.
- The manifest becomes a compatibility contract. It is versioned, and changes to it are
  additive.
- A cache miss on an `offline` upstream returns a not-found error and records a request.
  It never blocks waiting for the artifact.
- Request rows need a retention rule, like webhook deliveries in ADR 34.

## Alternatives rejected

- **A Bifröst-specific importer or upstream kind in Sindri.** It ties the open project to
  a paid product and would block other tools. That breaks ADR 33.
- **Sindri calling the transfer tool's API directly.** It only works when that API is on
  Sindri's side, and it needs credentials and a client for each tool. A webhook plus a
  request list covers both layouts.
- **Folder or bucket watching inside Sindri.** Every site's drop zone is different. A
  script calling the API handles them all, and leaves Sindri with no filesystem polling
  to secure.
- **Importing by pushing through the native protocols only (OCI push, twine, npm
  publish).** That works for single artifacts, but it loses the request id and the
  manifest's provenance, and the importer then needs a separate client for every format.
