# svcman

GitOps sync of podman quadlets. svcman is a small Go daemon, run as a root systemd service, that keeps `/etc/containers/systemd` in sync with the quadlet files on the `main` branch of a git repo.

Podman services drift on hosts, and hand-made changes leave no history. With svcman, git is the single source of truth: every change goes through a pull request with review (including changes proposed by AI agents), and the git history is the audit log.

- Triggers: polling (default every 60s) plus an optional HMAC-verified webhook. A single worker serializes reconciles and coalesces triggers that arrive while one is running.
- Pure Go, no external tools: go-git (bare clone) for fetching, D-Bus for systemd unit control, sd_notify for status. It never shells out to `git`, `systemctl` or `podman`.
- Only a restricted subset of quadlet is accepted (see [Supported quadlet subset](#supported-quadlet-subset)), so svcman can always predict unit names. Anything outside it fails validation, on the host and in CI.

## How it works

```
push to main → poll or webhook
  → fetch (bare clone, forced refspec, 2m timeout)
  → validate the commit and compute a plan against the last applied commit
  → stop units that disappeared
  → delete/write files in target_dir (atomic writes)
  → systemctl daemon-reload (if anything changed)
  → start new units, restart affected units
  → record the applied commit in state.json, report via sd_notify STATUS
```

Each file in the repo is owned by svcman once written; ownership is tracked in `/var/lib/svcman/manifest.json`. Files in `target_dir` that svcman didn't write are left alone.

Every run also corrects drift: an owned file that was edited or deleted on the host is rewritten, and its unit restarted.

A commit that fails validation is **rejected** and not retried until a new commit arrives (or svcman is upgraded). Drift correction against the last applied commit keeps running meanwhile. Host problems (a file collision, a failed daemon-reload, a network error) are **retried** on every run.

svcman is crash-safe: the applied commit only advances after the start/restart phase completes, and pending restarts are persisted before files are touched, so a crash at any point is converged on the next run.

## Managed repo layout

The managed repo is separate from svcman. Put one app per subdirectory, so that support-file changes only restart that app:

```
system/
  container.d/10-common.conf        # type-wide drop-in → restarts all containers
  web/
    nginx.container
    nginx.container.d/10-limits.conf
    conf/nginx.conf                  # support file → restarts units in web/
  db/
    postgres.container
    pgdata.volume
  backend.network
```

Everything under `repo.path` (here `system/`) is mirrored into `target_dir`, keeping relative paths. Quadlet searches subdirectories.

What a change restarts:

| Changed file | Restarted units |
|---|---|
| quadlet file (`foo.container`, `.volume`, `.network`, `.pod`, `.kube`, `.build`, `.image`, `.artifact`) | its own unit (a new file is started, a removed one stopped) |
| per-unit drop-in `foo.container.d/*.conf` | that unit |
| prefix drop-in `foo-.container.d/*.conf` | every unit of that type whose base filename starts with `foo-` |
| type-wide drop-in `container.d/*.conf` | every unit of that type |
| support file (kube YAML, Containerfile, config) | every unit in the nearest directory (itself or an ancestor) that contains quadlet files |

Unit names follow quadlet: `foo.container` and `foo.kube` → `foo.service`; `foo.volume` → `foo-volume.service`, and likewise for `.network`, `.pod`, `.build`, `.image` and `.artifact`. `ServiceName=` in the base file overrides the name.

## Supported quadlet subset

Enforced by `svcman validate` and by the daemon:

- unit name comes from the base filename, optionally overridden by `ServiceName=` in the base file only
- no `ServiceName=` in drop-ins
- base filenames are unique across the whole tree, even in different subdirectories (quadlet silently drops duplicates)
- drop-in `(dir name, .conf filename)` pairs are unique (quadlet masks duplicates)
- no templates (`@` in a quadlet filename or drop-in dir)
- every per-unit drop-in has a matching base file
- every quadlet file has its type section (`[Container]`, `[Volume]`, …) and parses
- no two files resolve to the same unit name
- no symlinks or submodules

A prefix drop-in that matches no unit is a warning. Podman's quadlet generator remains the real validator for everything else (see [Operations](#operations)).

## Install

1. Build and install the binary:

   ```sh
   make build
   install -m 0755 bin/svcman /usr/local/bin/svcman
   ```

2. Create `/etc/svcman/` and put the config and secrets there. The service runs with `ProtectHome=yes`, so nothing under `/root` or `/home` is readable.

   ```sh
   install -d -m 0700 /etc/svcman
   install -m 0600 dist/config.example.yaml /etc/svcman/config.yaml
   ssh-keygen -t ed25519 -N '' -f /etc/svcman/deploy_key   # add deploy_key.pub as a read-only deploy key
   ```

3. For SSH repos, trust the host keys once. This scans the host, prints the fingerprints, asks `Trust these keys? [y/N]` and writes `/var/lib/svcman/known_hosts`:

   ```sh
   svcman trust-host
   ```

   Compare the fingerprints with the ones your forge publishes. Re-run it if the host keys change; old and new fingerprints are shown.

4. Install and start the unit:

   ```sh
   install -m 0644 dist/svcman.service /etc/systemd/system/svcman.service
   systemctl daemon-reload
   systemctl enable --now svcman
   systemctl status svcman      # STATUS shows e.g. "applied abc1234", or "applied abc1234 (1 unit error)"
   ```

The unit creates `/var/lib/svcman` (`StateDirectory=`) and `/etc/containers/systemd` (`ConfigurationDirectory=`), and hardens the service with `ProtectSystem=strict`.

## Configuration

`/etc/svcman/config.yaml` (override with `-config`). Unknown keys are rejected. See [`dist/config.example.yaml`](dist/config.example.yaml).

| Key | Default | Notes |
|---|---|---|
| `repo.url` | required | `ssh://…`, scp-style `git@host:org/repo.git`, or `https://…`. Everything else is rejected: `http://`, `git://`, `file://` and any other scheme, local paths, and scp-style URLs with a one-letter host (read as a Windows drive letter) |
| `repo.branch` | `main` | branch to deploy |
| `repo.path` | `.` | directory in the repo mirrored into `target_dir`; relative, no `..` |
| `repo.auth.ssh_key_file` | | private key, ssh URLs only |
| `repo.auth.token_file` | | access token, https URLs only. Exactly one of `ssh_key_file`/`token_file` |
| `repo.auth.token_user` | `x-access-token` | basic-auth user sent with the token |
| `poll_interval` | `60s` | minimum `10s` |
| `webhook.listen` | (off) | e.g. `127.0.0.1:8080` |
| `webhook.secret_file` | | HMAC secret; required when `listen` is set |
| `target_dir` | `/etc/containers/systemd` | absolute. Changing it requires editing `ConfigurationDirectory=` in the unit |
| `state_dir` | `/var/lib/svcman` | absolute; holds `repo.git`, `known_hosts`, `manifest.json`, `state.json`. Changing it requires editing `StateDirectory=` (or adding the path to `ReadWritePaths=`) in the unit |

svcman warns (but starts) if the config or a secret file is group- or world-readable, or lives under `/root` or `/home`.

## CI validation

Run the same validation the daemon uses in the managed repo's CI, so a PR svcman would reject fails before merge:

```sh
svcman validate system/
```

It prints every error as `file:line: message`, warnings separately, and a summary of the files and units found. It exits 1 on errors, 0 otherwise (warnings alone don't fail).

[`dist/validate.yml`](dist/validate.yml) is an example GitHub/Forgejo Actions workflow. Copy it to `.github/workflows/` or `.forgejo/workflows/`, replace the `@vX.Y.Z` placeholder in its `go install` line with the svcman version your hosts run (it won't install as is), and make the check required on `main`.

## Commands

```
svcman run        [-config path]   run the sync daemon (what the systemd unit starts)
svcman trust-host [-config path]   scan and confirm the repo's SSH host keys
svcman status     [-config path]   print the last reconcile state
svcman validate   <dir>            validate a quadlet directory (for CI)
svcman version                     print the version (also --version, -version)
```

`-config` defaults to `/etc/svcman/config.yaml`. `svcman help` or `svcman <command> -h` prints usage. Exit codes: 0 on success, 1 on an error (including validation errors and declined host keys), 2 on wrong usage (unknown command, bad flags or arguments).

## Status

```sh
svcman status
```

prints the last reconcile state from `state.json`: last applied commit, last attempt and success times, last error, a rejected commit and its reason, pending restarts, per-unit errors and warnings. The same summary is in the `STATUS=` line of `systemctl status svcman`, and details are in `journalctl -u svcman`.

## Webhook

Polling alone works fine. A webhook only makes syncs immediate after a push.

1. Generate a secret and enable the listener:

   ```sh
   openssl rand -hex 32 > /etc/svcman/webhook_secret && chmod 0600 /etc/svcman/webhook_secret
   ```

   ```yaml
   webhook:
     listen: 127.0.0.1:8080
     secret_file: /etc/svcman/webhook_secret
   ```

2. The listener speaks plain HTTP and the default address is `127.0.0.1`, so expose it through a reverse proxy with TLS (nginx, Caddy) or a tunnel. Forward only `POST /webhook`; every other path returns 404.

3. In the forge, add a push webhook to `https://<your-proxy>/webhook` with content type `application/json` and the same secret:
   - GitHub: verified via `X-Hub-Signature-256`
   - Forgejo/Gitea: verified via `X-Forgejo-Signature` / `X-Gitea-Signature`

A valid signature returns 202 and triggers a sync; a bad or missing one returns 401. Request bodies are limited to 1 MiB; a larger one returns 413 (forge push payloads are far smaller). The payload is not used for anything else: svcman always fetches the configured branch itself.

## Security

- **Protect `main`**: require pull request reviews, disallow direct and force pushes, and make the `svcman validate` check required. Whoever can push to `main` can run any container as root on every host.
- **svcman runs as root**, because it writes `/etc/containers/systemd` and controls system units. Use a read-only deploy key or token, scoped to the one repo.
- **Never put secrets in git.** Create them out of band on the host with `podman secret create` and reference them with `Secret=` in the quadlet.
- Keep keys, tokens and the webhook secret in `/etc/svcman/` with mode 0600.
- SSH host keys are pinned in `/var/lib/svcman/known_hosts` by `svcman trust-host`; svcman refuses to connect without them.

## Operations

- **Failed units are retried on every run.** A unit that fails to start or restart is recorded as a unit error (shown in `svcman status`) and started again on the next poll. Quadlet generator errors show up the same way, as "unit not found"; the generator's own message is in the journal (`journalctl -b | grep quadlet`).
- **A unit that won't stop blocks the apply.** When a removed or renamed unit fails to stop, svcman keeps its file (deleting it would leave the service running without a unit), reports a host conflict and retries the stop on every run.
- **Unowned files on the host.** Files in `target_dir` that svcman didn't write are left alone. An unowned drop-in that applies to a managed unit is shown as a warning. It blocks applying (retried every run) if it sets `ServiceName=`, or if an unowned quadlet file collides with a managed one by base filename or unit name. A new repo file that already exists on disk with different content also blocks until it's removed; identical content is adopted.
- **Removing every service.** A commit that would leave zero units while svcman manages some is rejected, as a guard against an accidental mass deletion. To remove everything on purpose, commit a `.svcman-allow-empty` file at the top of `repo.path`.
- **Lost state.** If `state.json` is lost, or the last applied commit is gone after a force-push, svcman restarts every managed unit on the next run, since it can't tell what changed.
- **Rejected commit.** `svcman status` shows the rejected commit and the reason. Push a fix; svcman picks it up on the next poll.

## Limitations

- Templates (`foo@.container`) aren't supported.
- Restarting a `.volume` or `.network` unit doesn't recreate the volume or network, and doesn't restart the containers that depend on it.
- A support-file change restarts every unit in the nearest quadlet directory, hence one app per subdirectory.
- Image updates under the same tag aren't detected. Use `AutoUpdate=registry` with `podman-auto-update.timer`.
- Units without an `[Install]` section are started now but not at boot.
- `.timer` and `.socket` units can't be managed from this directory (quadlet doesn't generate them).
- Changing `target_dir` or `repo.path` leaves the files svcman wrote at the old location behind.

## Development

```sh
make test    # go test ./... (no git binary, root or systemd needed)
make lint    # golangci-lint
make build   # static binary in bin/svcman, version from git describe
```
