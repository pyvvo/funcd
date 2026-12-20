## Verdict: pass — 0 blockers, 0 majors, 0 minors  (DuckDB pins fix, no issue, model: claude-opus-5-5)

Change: branch `docs/adr-0377-backchannel-logout` (PR #1642), commit ddadc1c3 `fix(images): build the duckdb runtime
image from the DuckDB 2.0.0 wheel its extension pins name`, on f153cd74 (3 files: the image's `requirements.txt`,
`.github/dependabot.yml` and a new test). Reviewed by the session that wrote the fix, under the decider's standing rule
of no review agents: not independent.

No issue exists. The defect was found on the way: the funcd-addons lane `addon-rauthy-backchannel` built funcd's runtime
images from scratch, and the duckdb image failed with `sha256sum: v2.0.0/linux_arm64/httpfs.duckdb_extension: No such
file or directory`, the same for `ducklake` and `quack`. #1616 (dependabot, 2026-12-17) bumped the duckdb wheel from
2.0.0 to 2.0.1 alone. The wheel installs the extensions under its own version, `v2.0.1/`, while `duckdb.sha256` pins
the `v2.0.0` bundle. No CI job builds this image, so #1616's checks passed; the Lima lanes build it.

### 🔴 Blockers

None.

### 🟡 Majors

None.

### Minors

None.

### ✅ Verified correct (keep it)

- **The regression test fails without the fix, for the defect's reason.** On f153cd74, `TestDuckDBImagePinsOneRelease`
  failed and reported each of `duckdb.sha256`'s 16 pins as "not a file of the wheel's DuckDB 2.0.1". The test reads
  the files at runtime, so it ran on the tree before and after the commit instead of through an overlay.
- **It passes with the fix**, with `go test -race -count=1 ./internal/runtime/embedimg/` ok.
- **The mutants fail the test.** M1 bumps the wheel alone (the defect), M2 moves one extension pin to `v2.0.1`, and
  M3 moves the Lake engine's default in `scripts/fetch-lake-engine.sh` to 2.0.1. Each fails it.
- **The image builds again.** The lane's run on ddadc1c3 passed `build-runtime-images` and reached its Venom suite.
- **Cause, not symptom.** The wheel is back on the release that ADR-0263 pins: the 2.0.0 bundle that the Dockerfile
  installs, that the shim was verified against, and that `fetch-lake-engine.sh` fetches for the Lake engine.
  Dependabot's pip updates now leave duckdb alone, since a bump moves three pins by hand; the comment says so and names
  the test.
- **Scope.** Three files. boto3 and botocore keep #1616's bump: against #1616's parent, the requirements differ only
  in those two pins.
- **Siblings.** The only other pinned runtime image, rqlite, takes its version and commit from `rqlite.pin` as build
  arguments. Dependabot does not edit that file; its docker updates move the base images' digests only.
- **Reuse.** The test sits beside `TestIssue998_ShimCheckpointsPerCommit`, which already reads the duckdb image's
  files, and follows that file's plain `testing` style.
- **ADRs.** No ADR file changed. ADR-0263 pins the 2.0.0 bundle, and the fix restores that.
- **Checks.** `go vet` and `golangci-lint` (0 issues) on `internal/runtime/embedimg`;
  `TestDependabotMovesEveryRuntimeImage` (`scripts`) ok after the dependabot change.
- **Shape.** One commit, `fix(images): …`, whose body states the cause, the fix and the regression test, with the
  attribution trailer. With no issue there is no `Fixes #N` and no `TestIssue<N>_…` name. The PR comment records the
  defect.

### Definition of Done

12 of 12 applicable items hold. Items 1 and 11 hold in the form that fits a fix with no issue. Item 13 does not apply:
no design spec models the image's pins. CI runs the rest on the PR.

### Model scorecard

A ledger row under the slug `duckdb-pins`, as the `problem-detail` fix had.

### Recommendation

Pass.
