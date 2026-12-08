# Publishing images

The **Publish images** workflow publishes the recipes in
`scripts/published-recipes.txt` to `ghcr.io/quasidock/quasidock`. A short pull such
as `quasidock pull node` resolves to `ghcr.io/quasidock/quasidock/node:latest`.
`QUASIDOCK_REGISTRY` overrides this namespace. Images in `recipes/no-publish`
are excluded. Pushes to `dev` in `quasidock/quasidock` run the workflow. The
binary Release workflow remains separate.

## One-time setup

1. Install Cosign 3.1.4 independently of Quasidock's registry. The CI installer
   uses the same version, which supports the existing P-256 signature format.
2. Generate a dedicated key **outside this repository** with
   `COSIGN=/path/to/cosign.exe bash scripts/signing-key.sh /path/outside/repo`.
   Keep the encrypted private key and passphrase backed up securely.
3. Copy only `cosign.pub` into `internal/trust/quasidock.pub`, preserving PEM
   format and a final newline. Commit the public key.
4. Configure repository Actions secrets `COSIGN_PRIVATE_KEY` (the complete
   encrypted `cosign.key` file) and `COSIGN_PASSWORD` (its passphrase). In Git Bash:

   ```bash
   gh secret set COSIGN_PRIVATE_KEY --repo quasidock/quasidock < /path/outside/repo/cosign.key
   gh secret set COSIGN_PASSWORD --repo quasidock/quasidock
   ```

   The second command prompts for the password. Do not commit either secret.
5. Ensure organization policy allows this repository's `GITHUB_TOKEN` to create
   and write container packages. CI uses the actor and repository token through
   Quasidock's credential environment variables; no registry PAT is required.
   Existing packages must grant `quasidock/quasidock` Actions access if they were
   created elsewhere.

GHCR links packages first published with a workflow repository token to that
repository. New packages are **private**, including when the repository is public;
permission inheritance does not change package visibility. See GitHub's
[GHCR authentication and repository linkage](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry)
and [package visibility](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility).

## Publish recipe changes

BusyBox needs a hash-checked source seed before starting the full graph; see the
source seed procedure below. When the new namespace has no seed yet, CI can
recover the same binary from BusyBox's digest-pinned `source_mirrors`.
CI reads only that source into each build store and the temporary suites'
download caches, without requesting frippery.org or pulling the mirror's
executable layers.

After installing the incremental workflow, dispatch one full publish from `dev`
to establish the publishing baseline. Use the same command after changing the
builder or Go toolchain when you want to rebuild the entire allowlist.

```bash
gh workflow run publish.yml --repo quasidock/quasidock --ref dev -f scope=full
```

On each push, the planner compares `dev` with the source commit in
`catalog:latest`. After a rebase, it fetches that commit from GitHub if needed and
compares the two snapshots. If GitHub no longer serves the commit, dispatch a
full publish to establish a new baseline. The planner selects new recipes,
changed recipes, recipes with changed local source files or build contexts, and
their transitive dependents. Changes to code that assembles MSYS2 root filesystems
or runs MSYS2 build stages also select the recipes that use those features. Use
the run summary to see which recipes it selected and why. Removing an allowlist
entry updates the catalog while retaining the image's existing registry tags.

Each selected job waits for any selected dependencies, then refreshes those
pins from their verified build reports in a temporary copy of the recipe tree.
For other dependencies, it uses the committed version and digest. The planner
verifies those pinned images and their signatures anonymously before building.
Independent images build concurrently in separate Windows jobs.

Workers push `ghcr.io/quasidock/quasidock/APP:ci-RUN_ID`, source artifacts under
`sha256-DIGEST.sources`, and signatures under `sha256-DIGEST.sig`. They smoke-test
the candidates in fresh stores using the repository token, so newly created
packages can be inspected before they are public. The final job publishes a
complete candidate catalog under `catalog:ci-RUN_ID`. It carries forward
unchanged entries by digest and verifies their public tags along with the
candidate catalog, signatures, and source artifacts.

The same run promotes exact candidate manifest bytes to the selected images'
version and `latest` tags and publishes `catalog:latest` last. It verifies the
release tags, checks pins against the exact prepared recipes, and searches the
published catalog.

New GHCR packages must be public before the anonymous check can pass. Open
[the organization's package settings](https://github.com/orgs/quasidock/packages),
make new image packages and `catalog` public, and check their repository association.
If this blocks the final job, make the packages public and rerun the failed jobs
of the same workflow run to reuse its plan and build reports.

### Synchronize source pins after publication

Download the `publishing-result` artifact for `pins.patch`, `images.json`,
`summary.md`, the staged catalog digest, and the exact prepared recipes for the
images built in the run. The summary also records the carried-forward images.
The frozen plan, individual reports, and build logs are retained separately.

When `pins.patch` is nonempty, review it, apply it with `git apply --check pins.patch`
followed by `git apply pins.patch`, and commit it. This synchronizes checked-in
recipes with the already-published images for future builds and Reproduce runs.
An empty patch requires no commit. When a push only applies the reviewed patch,
the planner recognizes the prepared recipe hashes and skips the builds.

Signing occurs only after building, and the supplied key must match the bundled
public key. The final job requires a complete, consistent result set from the same
source revision and run. Tags may move; digest references do not. No timestamps or
per-run annotations are added to application manifests.

If promotion stops partway through updating the image tags, rerun the failed jobs
to reuse the exact staged digests. If a newer publication has replaced the
original catalog, run an incremental publish from the current `dev` head.

```bash
gh workflow run publish.yml --repo quasidock/quasidock --ref dev -f scope=auto
```

After synchronizing any changed pins, run **Reproduce**. Its grouped builds
compare independent build digests with published images, and its suites exercise
the applications. The Release workflow checks the bundled key and anonymous
published pins before packaging Quasidock.

On a `dev` push, Reproduce waits for the matching Publish images run before its
registry checks. Its pin checks and independent recipe builds apply that run's
pin patch to their CI checkouts. A missing or private release stops the `pins`
job and leaves the Windows build and application suites skipped. The local image
and container integration job runs independently.
Use Publish images to create missing release tags.

## Local maintenance and verification

### Recipe migration

The migrated SDK recipes package native commands in `sdk-bin` and declare the
compilers needed to build them. Publication replaces stale dependency pins in
build copies with verified results from the same run, then publishes those images.
Review and commit the resulting `pins.patch` to keep source recipes synchronized.

All 16 vendor pins in the publish allowlist have been migrated to Quasidock's
canonical tar format. Each original archive was recovered from its legacy source
artifact and verified against its existing SHA-256, then the same paths and file
contents were repacked with the current writer. This changes archive metadata,
not dependency contents. The nine hashes observed in the failed bootstrap match
these independently computed hashes.

The PHP SDK also pins the reviewed replacement of
`libssh2-1.11.1-10-vs17-x64.zip` (`6d957ebde340...`). Compared with the original
hash-verified archive, its 17 file names, headers and import libraries are
unchanged. Five files changed: the DLL, PDB and three SBOM files. The replacement
still identifies libssh2 1.11.1; its SBOM records the upstream rebuild with zlib
1.4 in place of 1.3.2-1. Source hash verification remains mandatory.

The GLib and libenchant2 dependency archives were subsequently rebuilt against
the same zlib update. Their replacement pins were checked against the original
hash-verified archives: file names, headers and import libraries remain
unchanged; binaries, debug symbols and SBOM files changed. All 16 PHP SDK
downloads were checked together to avoid stopping on the next stale archive.

Meson's SDK explicitly names its native `pkg-config.exe` through `PKG_CONFIG`.
Perl's image removes Strawberry Perl's incompatible `pkg-config` scripts so they
cannot shadow the native tool in downstream builds. TeX Live retains its
original input set with a digest-pinned legacy source artifact as a fallback;
see [refreshing its source pins](recipes.md#tex-live).

Build output goes directly to `out/logs/build.log`, then is printed after the
command finishes, including on failure. Piping native Windows build processes
through Git Bash's `tee` reproduced the Meson hangs seen in GTK4 and PostgreSQL;
regular-file logging completed the same 1,500-file installation.

Kanboard's replacement v1.2.57 archive was compared with the original
hash-verified archive. Only `app/constants.php` changed: Git's exported ref
decoration dropped `HEAD -> main`, while the release commit and application
files remained the same. The recipe pins the reviewed replacement SHA-256.

### BusyBox source seed

The pinned BusyBox binary is kept as a source artifact next to
`ghcr.io/quasidock/quasidock/busybox:seed-SHA256`, where `SHA256` is the full source hash in
`recipes/busybox.json`. This tag is separate from version, `latest`, and catalog
tags. Neither the recipe nor its hash needs to change when upstream returns 403.

To seed the local default store from an existing binary, checking its bytes
against the recipe first:

```powershell
go run ./cmd/quasidock-publish seed-busybox ./busybox.exe
```

With no file argument, the same command gets only that binary from GHCR's source
artifact. It verifies SHA-256 before caching it, repairs a damaged cached seed,
and never tries the upstream URL. `QUASIDOCK_HOME` selects another store. To share
its verified downloads with suites that create their own stores, set
`SEED_DOWNLOADS` to that store's `cache\downloads` directory.

To publish or replace the seed with registry write credentials configured:

```powershell
go run ./scripts/build.go --strip
go run ./cmd/quasidock-publish seed-busybox ./busybox.exe
out/bin/quasidock.exe build recipes/busybox.json
$busyboxRecipe = Get-Content recipes/busybox.json -Raw | ConvertFrom-Json
$seedImage = 'ghcr.io/quasidock/quasidock/busybox:seed-' + $busyboxRecipe.stages[0].sources[0].sha256
out/bin/quasidock.exe tag busybox $seedImage
out/bin/quasidock.exe push --sources $seedImage
```

The seed tag supplies build inputs, authenticated by the recipe's fixed SHA-256.
The normal Publish images workflow signs the built application candidates before
promotion. Repository CI uses its package token just for seeding; image
verification in Reproduce still pulls anonymously. Make the BusyBox package
public to support anonymous local seeds and forked pull requests, and connect it
to `quasidock/quasidock` with Actions write access for subsequent publication.

### Checks

After changing recipe dependencies, `tags.json`, or the allowlist, regenerate the
checked-in workflow with `go run ./cmd/quasidock-publish generate`.

### Multi-version streams and standard recipe renderer

Multi-version repositories live under `recipes/<id>/` with a `tags.json` manifest
listing each stream's recipe path, alias tags, and default stream. The publish
planner keys jobs and baselines by target key (`<id>` for flat recipes, `<id>:<stream>`
for multi-stream recipes) and stages each stream under `ci-RUN_ID-<stream>` so
streams sharing one `<id>` build concurrently without colliding.

When only `tags.json` changes (for example moving `latest` from one stream to
another without editing any recipe), the planner records a tag-only promotion
(`Retag`) that verifies the already-published digest and updates tags and
`catalog:latest` (`baseline.v2`) without rebuilding images.

Repositories with repetitive version/variant matrices can optionally provide
`recipes/<id>/matrix.json` plus Go `text/template` files (`*.json.tmpl`) and render
concrete recipes with the standard renderer:

```powershell
go run ./cmd/quasidock-publish render           # render all recipes/*/matrix.json
go run ./cmd/quasidock-publish render --check   # fail if checked-in recipes drift
go run ./cmd/quasidock-publish generate --check
go test -count=1 ./...
```

Rendered recipes are committed in Git so `quasidock build`, `scripts/check-pins.sh`,
and `tests/upstream.sh` work directly on static JSON without a build step. When CI
emits `pins.patch` for a templated repository, `quasidock-publish collect` (and
`scripts/rebuild.sh` / `scripts/repin.sh`) synchronizes the matching pins in
`matrix.json` too so `render --check` stays green after applying `pins.patch`.

Tests reject stale rendered recipes, a stale workflow graph, dependency cycles,
conflicting pins, and dependencies outside the allowlist.

The existing `scripts/publish.sh` still supports local publishing. Its
`--stage ci-RUN_ID APP-ID` operation stages an already-built allowlisted image without
moving release tags. `scripts/sign-images.sh --images IMAGE...` signs exact
candidate references. `quasidock-publish` is a repository tool, not a shipped
application command.

Use the workflow for the public namespace so `catalog:latest` keeps its
publishing baseline. Use `QUASIDOCK_REGISTRY` to select a separate namespace for
local publication.

`push --sources` stores hash-checked downloaded source files and vendor archives.
Local source files and directory snapshots remain in source control. When an
upstream URL fails or serves different bytes, or vendor commands fail, the builder
can recover the requested archive from the image version's source artifact. The
requested SHA-256 remains mandatory; registry contents never override it.
For URL inputs, recipes may additionally name `source_mirrors`: fully qualified,
digest-pinned images checked after the image's own source artifact. This allows
bootstrap to recover exact inputs from an older namespace without pulling its
executable layers or changing image trust settings.

An explicit cached image selection or fully qualified reference survives the new
default registry. Only the configured Quasidock key is bundled, scoped to
`ghcr.io/quasidock/quasidock`. Upstream keys are no longer bundled; add any keys needed for
other registries explicitly with `quasidock trust add`. Existing stores and
containers require no migration.
