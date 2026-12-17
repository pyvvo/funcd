## Verdict: pass — 0 blockers, 0 majors, 0 minors  (issue #1624, fix, model: claude-opus-5-5)

The work is commit `16aa4704` on `origin/main` (`b48a46a5`), branch `fix/1624-nerdctl-fake-etxtbsy`. The producing
session reviewed it itself, under the decider's rule that a fix's author also runs its review, so this review is not
independent.

### Verification run

| Check | Command | Result |
|---|---|---|
| Regression test, with the fix | `go test ./internal/testkit/execfile -race -count=1 -run TestIssue1624` | PASS (0.20 s) |
| Revert check | the same, with `execfile.go` overlaid without its two lock lines | FAIL: `the file was written while a fork was in flight` |
| Mutant: lock taken after the write | the same, with an overlay that writes first and locks after | FAIL: `nothing is written before the fork ends` |
| The symptom on Linux | a standalone program in the `funcd-linux-tests` VM: 4 writers write and run 4000 shell scripts while 8 goroutines fork `/bin/true` | without the read lock: 227 `text file busy`; with it: 0 |
| Touched packages | `go test -race` on `internal/testkit/execfile`, `internal/provider/nerdctl`, `cmd/funcdctl -run TestPlugin` | ok |
| Vet, lint, build | `go vet` and `golangci-lint run` on the three packages; `go build ./...` | clean; 0 issues; ok |
| Repo-wide gate | `scripts/agent/gate.sh` | not run: the host was on battery at 16 %; CI runs the full set on the PR |

### Findings

None tiered.

**Routed (not this work's):** none.

### ✅ Verified correct

- **Cause, not symptom.** The issue names the cause, and the code confirms it: `fake(t)` wrote the 0700 wrapper after
  its test called `t.Parallel()`, while the package's other tests forked processes, so a child forked in that window held
  the file open for writing until its own exec. Go 1.26's `forkExec` takes `syscall.ForkLock` for writing
  (`acquireForkLock`), so writing under its read lock removes the window. No retry, timeout or skip was added.
- **Siblings.** Every test that writes a file with an executable mode was checked: the funcdctl plugin tests (`pluginDir`
  in 9 tests, and two direct writes) write after `t.Parallel()` while that package's tests fork processes, the same
  cause, and now use the same helper. The other sites write before their test turns parallel, or in a test that never
  does, when no other test of the package runs.
- **Reuse.** No helper in the repository already wrote an executable this way; the standard library's
  `syscall.ForkLock` is the mechanism, and one 18-line package serves both call sites, which change only the function
  they call. The plugin writes lose their `//nolint:gosec`, since `os.WriteFile` with an executable mode moved into the
  helper.
- **Determinism.** The regression test holds the fork lock for writing, as `forkExec` does, and checks both that `Write`
  does not return and that the file does not exist while it holds the lock. It is not parallel, so no other test of the
  package forks meanwhile. The symptom itself cannot be produced on demand in Go, since nothing can pause a forked child
  before its exec; the Linux run above shows it, and its absence with the lock.
- **Scope and shape.** Only the issue and its sibling changed; no test was weakened. One commit carries `Fixes #1624` and
  the attribution trailer. Its subject is `test(testkit):` rather than `fix(<scope>):`, as for earlier test-only flake
  fixes (`f7e40c89`), so that no release note names it.

### Limits

- A mutant that takes and releases the read lock before writing would pass the regression test: catching it needs a
  hook inside `os.WriteFile`, which a test helper does not warrant. The Linux run covers that behavior.
- The Linux checks, the e2e suite and the bloat audit ran neither here nor through the gate; CI runs them on the PR.

### Checklist

11 of the 12 items that apply hold. Item 8 (Linux build, lint and tests, and e2e) waits for CI; item 13 does not apply,
since no design spec models these tests.

### Recommendation

Open the PR and merge it once CI is green.
