---
name: release
description: Cut an agtd release - bring the README, docs and website up to date with what changed since the last tag, bump the version, tag, and check what the release workflow published. Use when the user wants to release, cut or tag a version, bump the version, or asks what a release still needs.
allowed-tools:
  - Bash
  - Read
  - Edit
  - Write
  - AskUserQuestion
---

# Release agtd

A release is a `vX.Y.Z` tag on `main`. Pushing it runs `.github/workflows/release.yml`,
which builds, signs and publishes the binaries; `install.sh` then serves that release
to everyone as `releases/latest`. So everything below happens before the tag, and the
tag is the one step that cannot be taken back.

Work through the steps in order. Stop and say so when one fails.

## 1. What is being released

```bash
git fetch origin --tags
last=$(git describe --tags --abbrev=0 origin/main)
git log --oneline --first-parent "$last"..origin/main
gh run list --branch main --workflow test --limit 1
```

- Nothing since `$last`: there is nothing to release.
- The `test` run on `main`'s head must be green. Red or missing: fix that first.

## 2. Pick the version

Before 1.0: a new command, flag, config key or protocol capability is a minor bump
(0.2.1 to 0.3.0); fixes alone are a patch (0.2.1 to 0.2.2). Anything that breaks an
existing command, config file or a paired older client or server: ask the user.
Say which you picked and why, in one line, before going on.

## 3. Docs and website

The code is the source of truth, and `agt <command> --help` built from `main` is how
to read it (`make agt`, then `bin/agt ...`). List what users can now see or do
differently:

```bash
git diff "$last"..origin/main --stat -- internal/cli internal/config internal/protocol install.sh
```

For each item (a command, flag, alias, config key, event kind, exit status, install
option), make these agree with the code, and remove what describes something gone:

| Where | Holds |
|---|---|
| `README.md` | install, every command with examples, configuration, releases |
| `website/src/content/docs/docs/reference/cli.md` | the command reference |
| `website/src/content/docs/docs/reference/config.md` | `config.toml` |
| `website/src/content/docs/docs/using/`, `remote/`, `concepts/` | task guides |
| `website/src/pages/index.astro` | the homepage's claims and examples |
| `CLAUDE.md`, `ARCHITECTURE.md`, `ROADMAP.md` | what is built, and what is next |

A renamed command keeps its old name only where the text explains the alias.
Then build the site, which is the only check it has:

```bash
cd website && npm ci && npm run build
```

Docs changes go in their own pull request, merged before the bump. Vercel publishes
the site from `main` whenever `website/` or `install.sh` changed.

## 4. Bump the version

Three places, the same string in each:

- `Makefile`: `VERSION ?=`
- `internal/cli/main.go`: `var Version`
- `internal/daemon/daemon.go`: `var Version`

Branch `version-X.Y.Z`, commit `Bump the version to X.Y.Z`, open the pull request,
wait for `test` on Linux and macOS, and merge it with a merge commit.

## 5. Tag

Ask the user before this step, naming the version and the commit. A pushed tag
publishes at once, and `install.sh` installs it for everyone.

```bash
git fetch origin
git tag -a "vX.Y.Z" origin/main -m "agtd X.Y.Z"
git push origin "vX.Y.Z"
```

- The tag goes on the bump's merge commit, and only once `test` is green on it.
- Never move or delete a pushed tag, and never mark a release as a prerelease
  (`install.sh` takes `releases/latest`, which skips them). A bad release is fixed
  by the next patch version.

## 6. Watch and check

```bash
gh run watch "$(gh run list --workflow release --limit 1 --json databaseId --jq '.[0].databaseId')" --exit-status
gh release view "vX.Y.Z" --json assets --jq '.assets[].name'
```

- A job that failed for a reason outside the code (a runner, notarization timing
  out): `gh run rerun <id> --failed`. One that needs a code change: next patch.
- The release must hold `agtd-linux-amd64.tar.gz`, `agtd-linux-arm64.tar.gz`,
  `agtd-darwin-universal.tar.gz` and `SHA256SUMS`.
- Install it as a user would, away from the machine's own agtd, and read the version:

```bash
tmp=$(mktemp -d)
curl -fsSL https://agtd.sh/install.sh | AGTD_PREFIX="$tmp" AGTD_NO_UPGRADE=1 AGTD_NO_SERVICE=1 bash
"$tmp/bin/agt" --version   # agt X.Y.Z
```

- The notes are generated from the merged pull requests. Put two or three lines
  above them saying what is new for a user: `gh release edit vX.Y.Z --notes-file`.

## 7. Report

Say what was released (version, commit, release URL), what the docs pass changed,
and anything skipped. Offer, without doing it: upgrading this machine
(`curl -fsSL https://agtd.sh/install.sh | bash`, which hands running sessions over
live) and each host (`agt server install ssh://ADDRESS` again).
