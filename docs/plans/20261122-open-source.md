# Publish svcman as open source

## Overview
- Make `github.com/dintel/svcman` a public repository under Apache-2.0.
- Fixes everything that broke on a private repo: `go install` (quadlets CI `validate`), `install.sh` and the `curl` install commands in README and release notes.
- Keep the personal email address out of public commit and tag metadata: history is rewritten to the GitHub noreply address and published to a **new** repo, because GitHub keeps merged PR #1's commits under the read-only `refs/pull/1/head` forever, which a force-push can't remove.
- Not a goal: hiding the address entirely. It is already public through the GPG keys on the GitHub profile, which stay as they are.

## Context (from discovery)
- 33 commits, 56 files; history scanned for tokens and private keys: none. No commit message or tracked file contains the personal address. Host-specific names appear only as generic test fixtures.
- Every commit has the personal address as author and committer. The PR #1 merge commit (`44ef872`) has committer name `GitHub` and GitHub's web-flow signature. Noreply address: `213088+dintel@users.noreply.github.com`.
- Global git config: `user.email` is the personal address, `commit.gpgsign=true`, signing key `8F9AAF757F5D9EB8` (already uploaded to GitHub; its only UID is the personal address).
- Tag `v0.1.0`: annotated, signed, tagger = personal address, points at `9708b8b`.
- Direct dependencies are permissive (go-git, go-systemd: Apache-2.0; godbus, x/crypto: BSD-3; yaml.v3: MIT/Apache-2.0), all compatible with Apache-2.0.
- `dist/nfpm.yaml` has no `license:` field and `maintainer:` without an email.
- Remote branches: `main`, `svcman` (PR #1 head). v0.1.0 was never fetched successfully through the Go module proxy (private repo), so the version can be reused in the new repo.
- `git filter-repo` isn't installed; `git filter-branch` (git 2.53) is enough for 33 commits.
- quadlets repo: commit `209e777` (unpushed) switched `validate.yml` to a token-based release download; once svcman is public that goes back to `go install`.

## Development Approach
- **testing approach**: regular; the only code change is a test fixture. Code tasks end with `task check` (and `task deb` where packaging changes).
- complete each task fully before moving to the next; all checks must pass before the next task.
- Tasks 4–5 change remote GitHub state: confirm with the user before running them.
- This plan file is committed to the public repo: never write the personal address, host names or home paths into it.
- update this plan when scope changes.

## Testing Strategy
- unit tests: `task check` (vet, race tests, no-os/exec rule, lint).
- packaging: `task deb VERSION=v0.1.0`, `dpkg-deb -f build/svcman_0.1.0_amd64.deb License`.
- history rewrite: see Task 2's verification list; repeated on a fresh clone of the public repo after the last commit (Task 6).

## Progress Tracking
- mark completed items with `[x]` immediately when done
- add newly discovered tasks with ➕ prefix
- document issues/blockers with ⚠️ prefix

## Solution Overview
1. Add the license and public-repo files on `main` (normal commits, still private).
2. Set the repo-local email to noreply, rewrite the whole history to it, re-sign every commit, recreate the signed `v0.1.0` tag on the rewritten head.
3. Prepare the quadlets CI change (pushed in Task 4).
4. Rename the current repo to `dintel/svcman-private` (stays private, keeps PR #1 and the old release), create a new public `dintel/svcman`, push explicit refs, let `release.yml` publish v0.1.0, then verify public installs.
5. Configure the public repo.

## Technical Details
- License: Apache-2.0, `LICENSE` with the unmodified text from https://www.apache.org/licenses/LICENSE-2.0.txt; `Copyright 2026 Dmitry Zbarski` in README's License section. No NOTICE file and no per-file headers.
- nfpm: `license: Apache-2.0`, `maintainer: Dmitry Zbarski <213088+dintel@users.noreply.github.com>`; the `.deb` ships `/usr/share/doc/svcman/copyright` (copy of LICENSE).
- Release archive (`task package`) includes `LICENSE`.
- Email rewrite: `git config user.email 213088+dintel@users.noreply.github.com` (repo-local) **first**, so rebase, amend and `git tag` use it. Then `git filter-branch --env-filter` sets `GIT_AUTHOR_EMAIL` and `GIT_COMMITTER_EMAIL` to the noreply address on every commit.
- Re-sign: `git rebase --root --rebase-merges --force-rebase --committer-date-is-author-date -S main`. `--force-rebase` makes it rewrite (and sign) even unchanged commits, `--rebase-merges` recreates the PR #1 merge with both parents, and dates are kept because there's no amend loop. Committer name of the merge becomes the user's.
- Merge message: the same `filter-branch` run gets a `--msg-filter` that turns the first line "Merge pull request #1 from dintel/svcman" into "Merge branch 'svcman'" (it would otherwise link to the new repo's unrelated #1). Every other message passes through unchanged.
- Tag: `v0.1.0` is recreated on the rewritten head (which includes LICENSE), not on the mapped `9708b8b`, deliberately: the release archive should contain LICENSE.
- Module proxy: once anything fetches `@v0.1.0` through proxy.golang.org, sum.golang.org records it permanently and the tag can never move. So the tag is pushed only after `ci` on the new `main` is green, and nothing fetches it through the proxy (verify step, quadlets push) until the `release` workflow has succeeded. A transient proxy 404 (cached from the private-repo attempts) is retried or checked with `GOPROXY=direct`.
- Stale refs: after switching `origin` to the new repo, `refs/remotes/origin/*` still point at old commits; they're deleted before any push, and only `main` and `v0.1.0` are pushed by name (never `--all`, `--tags`, `--mirror`).

## What Goes Where
- **Implementation Steps**: repo files, history rewrite, pushes and `gh` settings (Tasks 4–5 after user confirmation).
- **Post-Completion**: GPG UID, host install, other clones.

## Implementation Steps

### Task 1: License and public-repo files

**Files:**
- Create: `LICENSE`
- Create: `SECURITY.md`
- Modify: `README.md`
- Modify: `dist/nfpm.yaml`
- Modify: `Taskfile.yml`
- Modify: `internal/config/config_test.go`

- [x] add `LICENSE` (Apache-2.0, verbatim)
- [x] add `SECURITY.md`: report vulnerabilities through GitHub private vulnerability reporting, not issues; supported version = latest release
- [x] README: License section, CI and release badges at the top
- [x] `dist/nfpm.yaml`: `license: Apache-2.0`, maintainer with the noreply address, LICENSE shipped as `/usr/share/doc/svcman/copyright`; `Taskfile.yml` `package`: copy LICENSE into the archive
- [x] replace the home-directory path in the `internal/config/config_test.go` fixture with `/home/user/token` (cosmetic: old commits keep it)
- [x] run `task check` and `task deb VERSION=v0.1.0`; check `dpkg-deb -f … License Maintainer` and that `dpkg-deb -c` lists `copyright`
  - ⚠️ nfpm's deb packager writes no `License` control field (Debian control has none; `/usr/share/doc/svcman/copyright` is the Debian way), so only `Maintainer` and `copyright` are checked
- [x] commit on `main`, push to the (still private) repo, CI green

### Task 2: Rewrite history to the noreply address

**Files:** none (git metadata only)

- [x] `git config user.email 213088+dintel@users.noreply.github.com` in this repo (before anything else in this task)
- [x] record the old head `old=$(git rev-parse main)`; back up with `git bundle create ../svcman-private.bundle --all`
- [x] delete local branch `svcman` and local tag `v0.1.0`; rewrite `main` with `filter-branch --env-filter` (author and committer email → noreply) and `--msg-filter` (merge message, see Technical Details)
- [x] re-sign: `git rebase --root --rebase-merges --force-rebase --committer-date-is-author-date -S`
- [x] verify:
  - `git diff $old main` empty (same tree)
  - `git log --format='%ae %ce' | sort -u` → only noreply
  - `git log --format='%an|%cn' | sort -u` → only the user's name
  - `git log --format=%B | grep -ci gmail` → 0
  - `git log --format='%G? %h' | grep -v '^G'` → empty (every commit, including the merge, signed by the user)
  - `git log --format='%h %ad %cd' --date=raw | awk '$2!=$4'` → empty (dates kept)
  - `git log --merges --format=%P | wc -w` → 2 (merge has both parents)
- [x] recreate the tag on the rewritten head: `git tag -s v0.1.0 -m "Version 0.1.0"`; `git cat-file -p v0.1.0 | grep ^tagger` shows the noreply address
  - the tag is created after the commit that marks this task done, so it points at `main`'s tip
- [x] delete `refs/original/*`, run `git reflog expire --expire=now --all && git gc --prune=now`
- [x] run `task check` on the rewritten `main`

### Task 3: Quadlets CI back to `go install`

**Files:**
- Modify: `~/projects/quadlets/.github/workflows/validate.yml`
- Modify: `~/projects/quadlets/CLAUDE.md`

- [x] replace the unpushed token-based workflow (`209e777`) with `setup-go` + `go install github.com/dintel/svcman/cmd/svcman@v0.1.0` (amend; it was never pushed)
- [x] remove the `SVCMAN_TOKEN` text from CLAUDE.md; keep the note to bump the version when hosts are upgraded
- [x] set the repo-local `user.email` to the noreply address in the quadlets repo too (its commits stay private, no rewrite)
- [x] if a `SVCMAN_TOKEN` secret or PAT was created: delete the secret (`gh secret delete SVCMAN_TOKEN -R dintel/quadlets`) and revoke the PAT (no secret found; if a PAT was created, revoke it at github.com/settings/personal-access-tokens)

### Task 4: Publish the new public repo ⚠️ confirm with user first

- [x] `gh repo rename svcman-private -R dintel/svcman` (stays private; old PR, release, commits, deploy keys and secrets stay there; the new repo needs none: `release.yml` uses only `GITHUB_TOKEN`)
- [x] `gh repo create dintel/svcman --public --description "GitOps sync of podman quadlets into systemd"`; `git remote set-url origin git@github.com:dintel/svcman.git`
- [x] delete stale tracking refs: `git update-ref -d refs/remotes/origin/main`, `git update-ref -d refs/remotes/origin/svcman` (and `origin/HEAD`)
- [x] `git push -u origin main`; wait for `ci` green
- [x] `git push origin v0.1.0`; wait for `release` green; set the release notes from the earlier summary (title "Version 0.1.0")
- [x] only now verify public installs: `go install github.com/dintel/svcman/cmd/svcman@v0.1.0` (proxy; retry or `GOPROXY=direct` on a transient 404), `curl -fsSLO https://github.com/dintel/svcman/releases/latest/download/install.sh`, download assets and `sha256sum -c SHA256SUMS`
- [x] push the quadlets repo; its `validate` run passes
- [x] from now on `v0.1.0` must never be moved; fixes go into v0.1.1
- outcomes: `ci` and `release` passed on the first run; all six release assets download without auth and pass `sha256sum -c SHA256SUMS`; `go install ...@v0.1.0` through the default proxy worked on the first try; fresh https clone has only noreply author/committer/tagger and signed commits; quadlets `validate` passed.
- ⚠️ a `go install`ed binary prints `svcman dev`: the version is only set by `-ldflags -X` in `task build`, so `svcman version` in the quadlets CI shows `dev`. Candidate fix for v0.1.1: fall back to `debug.ReadBuildInfo()` `Main.Version`.
- ⚠️ `git grep -i gmail` over all revisions matches only this plan's own check commands (the word, no address); a grep for the address form (at-sign + domain) over all revisions, messages and the tag is empty.

### Task 5: Public repo settings ⚠️ confirm with user first

- [x] branch protection on `main`: require the `test` check, block force-push and deletion; no PRs required (user's choice), admins not enforced so the owner can push directly
- [x] enable private vulnerability reporting (`gh api -X PUT repos/dintel/svcman/private-vulnerability-reporting`)
- [x] topics: `podman`, `quadlet`, `systemd`, `gitops`, `go`; disable wiki and projects
- [x] enable Dependabot alerts and security updates

### Task 6: Verify acceptance criteria
- [x] repo is public and GitHub shows Apache-2.0 (`visibility: PUBLIC`, `licenseInfo.key: apache-2.0`)
- [x] fresh clone of the public repo: Task 2's checks pass on all commits, `git cat-file -p v0.1.0` tagger is noreply, `git grep -I -i '@gmail' $(git rev-list --all)` empty (the address form: the bare word matches this plan's own check commands)
  - unauthenticated `--mirror` clone: refs are only `refs/heads/main` and `refs/tags/v0.1.0`; author/committer email only noreply, name only the user's; all 39 commits `G`, dates kept, merge has 2 parents; tagger noreply; `@gmail` in trees, messages and tag body: 0
- [x] `go install …@v0.1.0`, `install.sh` and the `.deb` download work without authentication
  - plain curl: `install.sh` (latest), `SHA256SUMS`, `.deb`, linux amd64 tarball (v0.1.0); `sha256sum -c --ignore-missing` all OK; `go install` works, prints `svcman dev` (known issue, see Task 4)
- [x] quadlets `validate` passes; `task check` passes (latest `validate` on quadlets `main` head: success; `task check`: tests ok, lint 0 issues)

### Task 7: [Final] Update documentation
- [x] CLAUDE.md: license, SECURITY.md, commits use the repo-local noreply email, the old history lives in the private `svcman-private` repo (no personal address in the text)
- [x] move this plan to `docs/plans/completed/`, commit, push (via PR if "require PRs" is on) (moved by the orchestrator at the end)
- [x] repeat the leak scan on a fresh clone after this last commit (run after this commit; see progress log)

## Post-Completion
*Informational, no checkboxes*

- GPG: the keys on GitHub stay as they are. For "Verified" on commits with the noreply address, add it as a UID to the signing key (`gpg --quick-add-uid 8F9AAF757F5D9EB8 "Dmitry Zbarski <213088+dintel@users.noreply.github.com>"`) and replace the key on GitHub with the updated export. Until then new commits show "Unverified" on GitHub, though they are signed.
- Other clones of the old repo (other machines, CI caches) must have their `origin` re-pointed to `svcman-private` or be deleted, so they never push old history into the public repo.
- Install on the home server from the public release and run through the setup steps.
- Optionally delete `dintel/svcman-private` later; keep `../svcman-private.bundle` as the backup of the original history.
