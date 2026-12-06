# 38. Integration tests run in four CI shards from template databases

- **Status:** Accepted (as of merge, 2026-12-06)
- **Date:** 2026-12-06

## Context

The integration job had become the whole length of a CI run: 9½ to 12 minutes,
while every other job finished inside three. All of it ran on one 4-vCPU runner,
about 1,400 seconds of package time queued behind four cores. Within that,
three costs repeated without testing anything new:

- the UI's four scale tests each wrote the 50,000-package seed afresh, 21 to 42
  seconds apiece, which was most of `internal/ui`, the slowest package;
- every `MigratedDB` call ran all migrations on a new database, about 330 ms
  against about 30 ms for cloning one, for most of some 800 tests;
- every job shared `setup-go`'s one cache key, saved by whichever job finished
  first, so the integration job rebuilt its `-race` and `integration`-tagged
  build from nothing each run.

The quality gates were not to move: `-race`, the 64 percent coverage gate, and
every test.

## Decision

- **Four shards.** `scripts/integration_shard.py` lists the packages with
  `go list -tags=integration ./...` and deals them, longest first, into the
  lightest shard by measured CI seconds. A package missing from the weights gets
  a small default, so every package lands in exactly one shard without anyone
  listing it; the script refuses to print if the shards lose or repeat one.
  Each shard uploads its own coverage profile and the gate merges all four,
  after checking that four arrived. The repository is public, so the runners
  cost nothing.
- **Template databases.** `testsupport.TemplateDB` builds a named template once
  per test binary (migrated, then filled by an optional `build`) and gives each
  test a `CREATE DATABASE … TEMPLATE` clone. `MigratedDB` is the template with no
  `build`. The UI's seeded tests clone a template holding the base rows and the
  seed, and point the npm proxy at their own failing upstream after cloning.
  Each test still has a database of its own.
- **A cache per job.** A local composite action keys the module and build cache
  by what the job compiles (`lint`, `unit`, `integration-N`, a build target)
  and by `go.sum`.

## Rejected

- **`t.Parallel` across the integration suites.** It would gain more, but it
  touches hundreds of tests, many of which assume they own a container's
  sequence of events, and it trades minutes for flakes.
- **A shared seeded database the scale tests read together.** Faster still,
  but the tests would stop being independent; a clone costs milliseconds.
- **A hand-written package list per shard.** A new package would not run until
  someone added it, and nothing would notice.
- **Turning off `fsync` in the test Postgres.** Probably safe, but it makes the
  test database differ from production in a way no test asked for; left as a
  separate decision.
- **Dropping `-race` from integration runs, or running them only on `main`.**
  Both move a gate.

## Consequences

Integration time is bounded by the slowest shard, about four minutes, not the sum.
The weights drift as tests are added; refresh them from a CI log when one shard
finishes well after the others. A template's `build` runs once, for whichever
test calls first, so it must not depend on that test.
