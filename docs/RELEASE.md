# mptp release process

This document explains how mptp tags releases, how CI publishes them, what the
artifacts look like, and how to roll back when something goes wrong.
The release goal: change the channel selection / probe logic → create a tag →
the pipeline automatically produces multi-architecture binaries and attaches
them to a GitLab Release.

---

## 1. Version number rules

| Scenario | Version source | Example result |
| --- | --- | --- |
| Official release | git tag | `v0.3.0` → the binary reports `0.3.0` |
| Local `make build` | `git describe --tags --always --dirty` | `0.3.0` / `1e24bc2` / `1e24bc2-dirty` |
| Not a git repository / no tags | the constant in `internal/version/version.go` | `0.2.0` |
| Local dry run (snapshot) | tag version + `-snapshot` | `0.3.0-snapshot` |

Rule details:

- **Tag naming**: `vMAJOR.MINOR.PATCH`, e.g. `v0.3.0`; tags with a pre-release
  suffix (`v0.3.0-rc1`) are automatically marked as a GitLab Pre-release by
  GoReleaser.
- **Injection point**: the version constant lives in the `internal/version`
  package and is overridden at link time with `-X`:
  ```
  -X 'github.com/akmikolas/mptp/internal/version.Version=<version>'
  ```
  Note that this is `module path/package path.variable name`, **not**
  `main.version` (mptp is `package main` under `cmd/mptp`, but the version
  constant is not in the main package).
- **`internal/version.Version` must be a `var`, not a `const`**: a `const` is
  inlined by the compiler and cannot be changed at link time. The `0.2.0` in
  the source is only the fallback value used when nothing is injected.
- **GoReleaser and make agree on the version**: both strip the `v` prefix from
  the tag, so the tag `v0.3.0` is `0.3.0` on both sides.
- **Changing the version does not mean editing `internal/version/version.go`**:
  the release version comes from the tag; that constant is only the fallback
  when no tag exists.

---

## 2. Tagging (official release)

```bash
# 1. Make sure you are on the latest code and the working tree is clean
#    (goreleaser refuses a dirty working tree)
git checkout main
git pull --ff-only
git status

# 2. Create the tag (annotated, so the changelog can trace it)
git tag -a v0.3.0 -m "release v0.3.0"

# 3. Push the tag (pushing the tag is what triggers the pipeline)
git push origin v0.3.0
```

After the tag is pushed, GitLab automatically runs the `goreleaser-release` job:

```
CI/CD > Pipelines > v0.3.0
```

The job does four things in order:

1. `go vet ./...`
2. `go test ./...`
3. `goreleaser check` (validates that `.goreleaser.yaml` is legal)
4. `goreleaser release --clean` (build + package + upload + create the GitLab Release)

> The release commit / tag push is handled by the Lead; nobody needs to do
> anything by hand on the CI side.

### Variables to configure in CI

Add one under `Settings > CI/CD > Variables`:

| Variable | Type | Description |
| --- | --- | --- |
| `GITLAB_TOKEN` | Masked | Project/Group Access Token, with at least the `api` scope |

Without this variable, a pipeline with a tag fails immediately (the script
explicitly reports "GITLAB_TOKEN is missing").

---

## 3. CI trigger rules

`.gitlab-ci.yml` contains two jobs:

| job | stage | trigger | description |
| --- | --- | --- | --- |
| `build-and-test` | `test` | manual | Keeps the original behavior: `go vet` + `go test` + `make build` |
| `goreleaser-release` | `release` | automatically on a `vX.Y.Z` tag; can also be triggered manually | official release |

Manual trigger: `CI/CD > Pipelines > Run pipeline`, then select a branch or tag:

- Select a **tag** (e.g. `v0.3.0`) → runs the official release path and really
  creates/updates the GitLab Release.
- Select a **branch** → runs the `--snapshot` dry-run path: artifacts only land
  in `dist/`, and nothing is uploaded and no Release is created. Use it to
  verify that "this commit can build every architecture".

> The job is deliberately not named `release`: a job called `release` in GitLab
> automatically enables the `release:` keyword, so at the end of the pipeline
> GitLab creates another Release with the same name, colliding with the one
> GoReleaser creates.

---

## 4. Artifact list

Each release produces 5 architectures + 1 checksum file:

| Platform | Package name |
| --- | --- |
| linux/amd64 | `mptp_<version>_linux_amd64.tar.gz` |
| linux/arm64 | `mptp_<version>_linux_arm64.tar.gz` |
| darwin/amd64 | `mptp_<version>_darwin_amd64.tar.gz` |
| darwin/arm64 | `mptp_<version>_darwin_arm64.tar.gz` |
| windows/amd64 | `mptp_<version>_windows_amd64.zip` |
| checksums | `checksums.txt` (sha256) |

Archive contents (after extraction):

```
mptp        # the binary (mptp.exe on windows)
README.md   # the repo currently has no LICENSE file, so the archive only contains README
```

Binary characteristics:

- `CGO_ENABLED=0` static build, no glibc version dependency — it runs on any Linux;
- `-trimpath`, so the build machine's directory layout is not leaked;
- `-s -w` strips the symbol table for a smaller size;
- `mod_timestamp` uses the commit time, so builds from the same source are reproducible.

### Verification

```bash
sha256sum -c checksums.txt          # verify integrity first after downloading
./mptp version                      # confirm the version number matches
```

After building on each platform, `goreleaser` automatically runs
`scripts/verify-version.sh`, actually executing the artifact (only on the local
target; cross-compiled artifacts are skipped) to confirm that the `mptp version`
output contains the injected version number. **A failed check fails the
pipeline**, so a binary with the wrong version number is never published.

---

## 5. Local dry run (run goreleaser locally)

No need to wait for CI — you can run the whole release pipeline locally
(artifacts only, no upload):

```bash
# 0. Install goreleaser (pinned to v2.5.1, with sha256 verification)
export GORELEASER_VERSION=v2.5.1
export GORELEASER_SHA256=dfdbde64f57a7667bdcf5906c5df8ceaf19fb3175c1b352534ed22ca78b7a4c7
./scripts/install-goreleaser.sh

# 1. Validate the config only
make release-check          # equivalent to goreleaser check

# 2. Full dry run: packages for all architectures + checksums, but no publish
make release-snapshot       # equivalent to goreleaser release --snapshot --clean
```

Artifacts land under `dist/`:

```
dist/mptp_0.0.0-snapshot_linux_amd64.tar.gz
dist/mptp_0.0.0-snapshot_linux_arm64.tar.gz
dist/mptp_0.0.0-snapshot_darwin_amd64.tar.gz
dist/mptp_0.0.0-snapshot_darwin_arm64.tar.gz
dist/mptp_0.0.0-snapshot_windows_amd64.zip
dist/checksums.txt
```

The dry-run version = the version from `git describe` + `-snapshot` (without a
tag it is `0.0.0-snapshot`), and it never pollutes the real version number.

Other common commands:

```bash
make build                  # build the current platform only; artifact in bin/mptp
make build && ./bin/mptp version
make release                # kept legacy target: manually builds linux tar.gz for two architectures
make clean                  # removes bin/ and dist/
```

---

## 6. Rollback

### 6.1 Only the binary is broken / channel selection got worse

Just swap back to the previous binary; no code change is needed:

```bash
# Download the old artifact from the GitLab Release page
curl -LO "<release download URL>/mptp_0.2.0_linux_amd64.tar.gz"
sha256sum -c checksums.txt
tar xzf mptp_0.2.0_linux_amd64.tar.gz
sudo install -m 0755 mptp /usr/local/bin/mptp
systemctl restart mptp-client   # or mptp-server
```

### 6.2 The code is wrong and this change must be reverted

```bash
# 1. Make a revert commit on main
git revert <the problematic commit>
git push origin main

# 2. Release a new tag with a new patch version
#    (e.g. if the last one was v0.3.0, release v0.3.1)
git tag -a v0.3.1 -m "revert the v0.3.0 channel selection change"
git push origin v0.3.1
```

**Do not** delete an already published tag and reuse the same version number
(once `v0.3.0` has been released you cannot publish `v0.3.0` again), or the
checksums users hold will not match.

### 6.3 Released the wrong Release

- The Release content is wrong (description, artifacts): just rerun the
  pipeline. `.goreleaser.yaml` sets `release.mode: replace`, so rerunning the
  same tag overwrites the old description with the new one.
- The whole tag is wrong: delete the remote tag and the corresponding Release,
  then re-release with a new version number per 6.2.

```bash
# Delete the remote tag (and the corresponding Release on GitLab)
git push origin :refs/tags/v0.3.0
```

---

## 7. Common problems

| Symptom | Cause / handling |
| --- | --- |
| `goreleaser` reports `git doesn't contain any tags` | The current commit has no tag. An official release must be tagged first; if you only want artifacts, use `--snapshot`. |
| `git describe` cannot get a version | Not inside a git repository (source tarball); it automatically falls back to the constant in `internal/version`. |
| The build warns that the working tree is dirty | `goreleaser` refuses to make an official release with uncommitted changes by default. Commit or stash first. |
| CI cannot find the tag / the changelog is empty | GitLab shallow-clones by default. The pipeline already sets `GIT_DEPTH: "0"`; do not delete it. |
| Upload fails / 401 | `GITLAB_TOKEN` is missing, expired, or lacks scope (needs `api`). |
| `make build` reports version `1e24bc2-dirty` | Normal: there is no local tag, so `git describe` degrades to the short commit hash, and `-dirty` means the working tree has uncommitted changes. |
