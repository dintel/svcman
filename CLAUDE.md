# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

svcman is a Go daemon, run as a root systemd service, that syncs podman quadlet files from a git repo's `main` branch into `/etc/containers/systemd` and starts/restarts/stops the generated units. `README.md` is the user-facing reference (config keys, supported quadlet subset, operations, limitations); the original design and its rationale are in `docs/plans/completed/2026-11-20-svcman.md`.

## Commands

```sh
task build                 # CGO_ENABLED=0 static binary → bin/svcman, version from git describe via -X main.version
task test                  # go test ./...
task lint                  # installed golangci-lint v2 (default linters, no config file)
task check                 # vet + race tests + no-os/exec grep + lint — run before committing; this is what CI runs
go test ./internal/reconcile -run 'TestApplyFaultsConverge/commit_change/after_write_1' -v   # single test / subtest
go test ./internal/quadlet -run TestUnitNamesMatchQuadlet -v   # unit names vs podman's generator (skips without quadlet 5.8+)
```

## Hard constraints

- **Never shell out.** No `os/exec` in production code: git goes through go-git, systemd through D-Bus (`go-systemd/dbus`), status through sd_notify. This is a deliberate design requirement, not an oversight. The single exception is the opt-in test `internal/quadlet/quadlet_dryrun_test.go`, which runs `/usr/libexec/podman/quadlet -dryrun` (no root needed, `QUADLET_UNIT_DIRS=<tmpdir>`) and skips when it isn't installed; `grep -rn '"os/exec"' --include=*.go .` must match only that file.
- **Tests must not need a `git` binary, root, or systemd.** Git tests serve repos through go-git's in-process server transport; systemd is replaced by `systemd.Fake`.
- **go-git transports are process-wide.** `gitsync.Options.Transport` is installed with `client.InstallProtocol` for the URL's scheme (tests use `svcmantest://`). Tests that install different transports for the same scheme must not run in parallel.
- The real D-Bus path (`systemd.DBus` connection) and git over a real SSH server are only tested manually.

## Architecture

Data flow for one reconcile (`internal/daemon/worker.go`, `Worker.reconcile`):

```
gitsync.Sync → head sha
  → target = head, or last_applied_sha if head == rejected_sha (drift correction only)
  → gitsync.Files(old=last_applied_sha, new=target)  (old may be "unknown")
  → reconcile.CollectHostView(target_dir)
  → reconcile.MakePlan(old, new, manifest, hostview, PlanState)   — pure logic
  → reconcile.Applier.Apply                                       — side effects
  → state.json updated, sd_notify STATUS
```

Packages, in dependency order:

- `quadlet` — parsing and **validation of the restricted quadlet subset** (unit names are computed only from the base filename + `ServiceName=` in the base file's type section, last value wins, `.service` appended as is; drop-ins can't rename). `ServiceName=` values must be plain tokens (`[A-Za-z0-9:_.-]+`, non-empty, no `@`, not on a `\`-continued line): quadlet unquotes and unescapes values and svcman deliberately doesn't, so anything else is rejected rather than predicted. A top-level `users/` dir (rootless search path) is rejected. `Validate(tree)` returns a `*Report` (classified files, path→unit map, unit→`Policy`, issues). `Policy`: `PolicyAuto` when the base file + drop-ins leave a non-empty `WantedBy=`/`RequiredBy=`/`UpheldBy=` in `[Install]` (empty value resets, as quadlet does), `PolicyManual` otherwise, `PolicyNever` for `.build`; `TestPoliciesMatchQuadlet` checks this against the real generator's `.wants` links. `AffectedUnits(paths, report)` maps changed paths to units to restart; a support file maps only to units whose quadlet file or drop-ins name it (or a parent dir) by relative path (`Report.refersTo`), unreferenced ones restart nothing and warn; `CheckName` is the shared path-component rule (also rejects the `.svcman-tmp` temp suffix) used by both `ReadDir` (CI `validate`) and gitsync's tree walk — keep them in agreement so CI never passes what the daemon rejects.
- `gitsync` — bare clone at `<state_dir>/repo.git` (go-git never prunes, so old commits stay until a re-clone), forced refspec fetch (handles force-push), reads files from commit trees (never a worktree). `ErrTreeUnavailable` means a missing commit/clone/object; its own `CommitError` (missing or non-directory `repo.path`, symlinks, submodules, unsafe names, crafted trees with duplicate entries or wrong object types, files over `MaxFileSize` 8 MiB / `MaxTotalSize` 64 MiB) is converted to `reconcile.CommitError` by the worker. Anything a crafted commit can cause must be a `CommitError`, never a transient or host error that retries forever.
- `hostkeys` — `trust-host` scanning and `known_hosts` writing; also owns `ParseURL`, the single SSH URL parser shared with gitsync (trust-host and gitsync must agree on host:port).
- `systemd` — `Manager` interface (`Reload`, `Stop`, `StartOrRestart(start, restart, tryRestart)`; try-restart restarts only running units), D-Bus implementation that submits all jobs then waits (at most `DefaultJobWait`, 30m, per call; unfinished jobs become per-unit errors) and reconnects lazily on the next call after the bus connection drops (a failed reconnect is a call-level, transient error), and `Fake` for tests. Cancellation is returned as a call-level error, never as per-unit errors.
- `reconcile` — `Manifest` (owned files → sha256 + unit names), `MakePlan` (writes/deletes/adopts/stops/starts/restarts/try-restarts/reload), `Applier.Apply`.
- `state` — `state.json` and `svcman status` formatting.
- `daemon` — `Worker` (single goroutine, 1-buffered coalescing trigger channel), `Poll`, and `Run(ctx, cfg, Deps)` which wires everything; `Deps` is the injection point for the syncer factory, systemd manager, notifier and an optional pre-bound webhook listener.
- `server` — `POST /webhook` only, HMAC-SHA256 (GitHub / Gitea / Forgejo headers), payload ignored.
- `fsutil` — the one atomic-write helper (temp file + fsync + rename + dir fsync). Use it; don't add another.
- `cmd/svcman` — subcommand dispatch and flag/config handling only. Exit codes: 0 ok, 1 error, 2 usage.

### Invariants that are easy to break

- **Error kinds drive retry behaviour** (`reconcile.Kind`, `KindOf(err)`): `KindCommit` → the head sha is rejected and not retried until `main` moves, the svcman version changes, or the daemon restarts (`Worker.rechecked`: a rejection can come from the config, e.g. `repo.path`, so each new `Worker` re-validates a rejected head once); `KindHost` / `KindTransient` → retried every run; per-unit start/restart failures don't fail the run (the commit is applied and the units are retried via `unit_errors`). Classify new errors deliberately. A rejection of a head other than the current one is cleared as soon as the head is known, whatever the run's outcome.
- **Crash safety**: `last_applied_sha` advances only after `StartOrRestart` completes. Restarts are computed from the git diff `last_applied_sha → target` (plus drift), and `pending_stops` (`Plan.PendingStops` = this plan's stops ∪ earlier pending stops) and `pending_restarts` are persisted before any unit or file is touched, and cleared only by a completed apply. The next plan restarts every pending stop, pending restart and failed unit that is still in its tree — even if the head moved (e.g. a revert after a failed stop). Don't derive restarts from disk-vs-manifest.
- **Apply order**: save pending stops+restarts → stop vanished units → delete/write files (manifest saved after each) → daemon-reload (always, even after a partial write) → start/restart. A failed stop is a host error that aborts before any file is touched (deleting the file would orphan a running unit).
- **Reload** happens when the diff, writes or deletes are non-empty, a file is adopted (it may never have been loaded), pending restarts exist, or a failed unit is retried (it may have failed as "unit not found").
- **Start vs restart**: a unit already in the manifest gets a restart (StartUnit is a no-op on an active unit); only never-deployed units get a plain start. Failed units, pending restarts and pending stops are retried as restarts (a restart of an inactive unit starts it). The unit's `Policy` is applied last, at the end of `planUnits`: manual units drop starts and turn restarts into try-restarts, never (`.build`) units drop both; stops ignore policy. `pending_restarts` holds restarts ∪ try-restarts and is mapped through the policy again on the next plan.
- **Unknown old tree** with a non-empty manifest (lost state, pruned sha) restarts every managed unit.
- **Ownership**: only files in the manifest are touched. Unowned identical files are adopted; differing ones, base-filename or unit-name collisions, unowned drop-ins setting `ServiceName=`, and unowned drop-ins with the same (drop-in dir name, conf name) as a managed one are host errors. Only `target_dir` is scanned; `/run/containers/systemd` and `/usr/share/containers/systemd` are not (documented limitation).
- **Path safety**: tree entry names are checked with `CheckName`, and `Applier.path` additionally enforces `filepath.IsLocal` — svcman runs as root, so never join an unchecked repo path onto `target_dir`.
- Temp files are named `.<base>.svcman-tmp` (never a quadlet extension) and cleaned on startup.
- An empty plan with an unchanged manifest writes nothing to `target_dir` or `manifest.json` and makes no systemd call. `state.json` is still saved after every run (it records `last_attempt_time`).
- File modes: everything is written 0644 (dirs 0755); git's executable bit is dropped (documented). `state_dir` is 0700 (`run.go`, gitsync, hostkeys, `StateDirectoryMode=0700`): it holds the private repo's clone.

### Testing aids

- `reconcile.Applier` has an unexported fault-injection hook (fail after stop / after write N / delete N / before reload / before restarts); `TestApplyFaultsConverge` re-runs after each fault — with the same tree, or a different one when the head moved (revert, rename-then-revert, move on) — and asserts convergence of disk, manifest and unit state. Add new apply steps to this matrix.
- `systemd.Fake` models unit state: `Active(u)`, `Current(u)` (running and (re)started after the last successful `Reload`, i.e. on the current config), `ActiveUnits()`. Start of an active unit is a no-op and try-restart of an inactive one too, like systemd; `Reset` clears only the recorded calls. Use it to assert "left stopped" / "still on old config", not just the call list.
- `internal/daemon/integration_test.go` drives the real worker, gitsync and apply through a scripted commit history against an in-memory repo, a temp target dir and `systemd.Fake`.
- `Worker` takes injectable plan/apply funcs and a `Syncer` interface for state-transition tests.

## Packaging

Go 1.27; builds and CI go through `Taskfile.yml` (go-task, no Makefile). `task lint` runs the golangci-lint on PATH; it must be built with Go ≥ the module's (prebuilt binaries refuse newer modules), so CI installs a pinned v2 with `go install`. Code uses `errors.AsType` rather than `errors.As`; keep `go fix ./...` clean. Releases: pushing a `v*` tag runs `.github/workflows/release.yml` (`task test:race`, `task deb` (which runs `task package`) for amd64/arm64, `gh release create` with the archives, `.deb`s, `dist/install.sh` and `SHA256SUMS`). The `.deb` is built by nfpm (`go run`, pinned in `Taskfile.yml`) from `dist/nfpm.yaml` and `dist/deb/` maintainer scripts; it installs `/usr/bin/svcman` and a copy of `dist/svcman.service` with `ExecStart` rewritten from `/usr/local/bin` by `sed`, so keep that path literal in the unit file. `.github/workflows/ci.yml` runs `task check` and `task build` on PRs and `main`. The module path is `github.com/dintel/svcman` (must match the GitHub repo for `go install` in `dist/validate.yml`).

Open source under Apache-2.0 (`LICENSE`); `SECURITY.md` points to GitHub private vulnerability reporting. The `.deb` ships `LICENSE` as `/usr/share/doc/svcman/copyright` and the release archives include it. Commits must use the repo-local GitHub noreply email (`git config user.email` in this repo), never the personal address: GitHub's email privacy setting rejects pushes of commits that carry it. The pre-publication history (and PR #1) lives in the private archive repo `dintel/svcman-private`; don't push to it or copy its history into this repo. `main` is protected (required `test` check, no force-push or deletion); the owner can push directly. Known issue: `svcman version` prints `dev` for `go install` builds, since the version is only set via `-ldflags` in `task build` and releases.

`dist/svcman.service` (Type=notify, `ProtectSystem=strict`, `ProtectHome=yes`; `StateDirectory=svcman` (`StateDirectoryMode=0700`) and `ConfigurationDirectory=containers/systemd` (0755) make those dirs writable), `dist/config.example.yaml` (loaded and validated by `internal/config/example_test.go` — keep them in sync), `dist/validate.yml` (CI example for the managed repo). Changing `target_dir`/`state_dir` defaults requires matching unit-file changes.
