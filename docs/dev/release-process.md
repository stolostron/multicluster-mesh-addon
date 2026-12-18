# Release Process

How to create a new release of the multicluster-mesh-addon.

> **Note:** This process is for dev preview releases only. The release process will change for GA (General Availability) releases.

## Prerequisites

- Write access to the GitHub repository
- Access to Quay.io registry with push permissions
- Repository secrets configured:
  - `QUAY_USERNAME` - Quay.io username
  - `QUAY_PASSWORD` - Quay.io password or robot token
- `gh` CLI installed and authenticated

## Minor Release (e.g., 0.2.0 → 0.3.0)

### 1. Prepare the Release

Ensure all changes for the release are merged to `main` and the version in `Makefile` is correct for the release you want to create.

Verify the current version on `main`:

```bash
git checkout main
git pull origin main
grep "^VERSION" Makefile
```

The version should be what you want to release (e.g., `VERSION ?= 0.2.0`).

### 2. Create Release Branch

Create a release branch from `main`:

**Via Command Line:**
```bash
git checkout main
git pull origin main
git checkout -b release-0.2
git push origin release-0.2
```

**Via GitHub UI:**
1. Go to the repository on GitHub
2. Click the branch dropdown (shows "main")
3. Type the new branch name: `release-0.2`
4. Click "Create branch: release-0.2 from main"

Branch naming convention: `release-X.Y` (e.g., `release-0.1`, `release-0.2`)

### 3. Update Image Tag on Release Branch

On `main`, the default image tag is `X.Y-latest` (a floating dev tag). The release branch must pin it to the exact release version so the Helm chart deploys the correct image.

Update the `TAG` variable in `Makefile` to derive the tag from `VERSION` with a `v` prefix, instead of the `$(MINOR_VERSION)-latest` default:

```makefile
TAG ?= v$(VERSION)
```

> **Note:** With `VERSION ?= 0.2.0`, this resolves to `v0.2.0`.

Regenerate and submit a PR against the release branch:

```bash
git checkout release-0.2
git checkout -b update-tag-0.2.0
# edit TAG in Makefile
make gen
git add .
git commit -s -m "Update image tag to v0.2.0 for release"
git push origin update-tag-0.2.0
# create PR targeting release-0.2 and merge the PR
```

### 4. Add OpenShift CI jobs

Add OpenShift CI jobs for newly created branch.
See [example PR](https://github.com/openshift/release/pull/84278)

### 5. Trigger Release Workflow

1. Go to **Actions** tab in GitHub
2. Select **Release** workflow
3. Click **Run workflow**
4. Configure the workflow:
   - **Branch to release from**: Select the release branch (e.g., `release-0.2`)
5. Click **Run workflow**

The workflow will:
1. Extract and validate version from `chart/Chart.yaml`
2. Create and push git tag: `v0.2.0` (fails if tag already exists)
3. Build and push container image: `quay.io/sail-dev/multicluster-mesh-addon:v0.2.0`
4. Package and publish Helm chart to `gh-pages` branch
5. Create GitHub release with auto-generated notes

The workflow takes approximately 5-10 minutes to complete.

### 6. Verify Release

After the workflow completes successfully:

#### Verify Helm Chart

```bash
helm repo add multicluster-mesh-addon https://stolostron.github.io/multicluster-mesh-addon
helm repo update
helm search repo multicluster-mesh-addon --versions
```

You should see the new version listed.

#### Verify GitHub Release

1. Go to **Releases** page
2. Verify the new release appears with correct version tag
3. Check that release notes are generated
4. Verify installation instructions are present

#### Verify Installation

Install the released chart following the [Helm installation documentation](../../chart/README.md) and verify the addon starts correctly:

```bash
kubectl get pods -n multicluster-mesh-system
```

The controller pod should be `Running` and `Ready`.

### 7. Bump Version on Main

After the release, update the version on `main` to start the next development cycle:

```bash
git checkout main
git pull origin main
git checkout -b bump-version-0.3.0
```

Update the version in `Makefile` to the next planned version (e.g., `0.3.0`):

```makefile
VERSION ?= 0.3.0
```

Regenerate, commit, and open a PR:

```bash
make gen
git add .
git commit -s -m "Bump version to 0.3.0 for next development cycle"
git push origin bump-version-0.3.0
gh pr create --base main --title "Bump version to 0.3.0 for next development cycle" \
  --body "Post-release version bump to prepare for the next development cycle."
```

Merge the PR once CI passes.

## Patch Release (e.g., 0.2.0 → 0.2.1)

Patch releases are made from an existing release branch. The release branch, CI jobs, and image tag pinning already exist from the minor release.

### 1. Bump VERSION on the Release Branch

Cherry-pick or backport fixes onto the release branch, then bump `VERSION` in `Makefile` to the patch version:

```bash
git checkout release-0.2
git pull origin release-0.2
git checkout -b bump-version-0.2.1
```

Update `VERSION` in `Makefile`:

```makefile
VERSION ?= 0.2.1
```

Regenerate, commit, and open a PR against the release branch:

```bash
make gen
git add .
git commit -s -m "Bump version to 0.2.1 for patch release"
git push origin bump-version-0.2.1
# create PR targeting release-0.2 and merge the PR
```

### 2. Trigger Release Workflow

Follow [step 5](#5-trigger-release-workflow) from the minor release process, selecting the release branch.

### 3. Verify Release

Follow [step 6](#6-verify-release) from the minor release process.

## Branch Strategy

- **`main`**: Active development, latest unreleased code
- **`release-X.Y`**: Release branches for each minor version (e.g., `release-0.1`, `release-0.2`)
- Release branches are created from `main` when preparing a release
- Patch releases (e.g., 0.2.1, 0.2.2) are made from the same release branch
- Release branches can receive backported fixes after the initial release
