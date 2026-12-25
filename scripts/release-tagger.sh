#!/usr/bin/env bash
# ==============================================================================
# Axonwall Release & Version Tagger
# ==============================================================================
# Usage:
#   ./scripts/release-tagger.sh patch      # e.g. 0.1.8 -> 0.1.9 (no confirm)
#   ./scripts/release-tagger.sh minor      # e.g. 0.1.8 -> 0.2.0 (prompts for confirmation)
#   ./scripts/release-tagger.sh major      # e.g. 0.1.8 -> 1.0.0 (prompts for confirmation)
#   ./scripts/release-tagger.sh 0.1.9      # Explicit version
#   ./scripts/release-tagger.sh --push     # Also push axonwall.com, commits and tags to origin
#   ./scripts/release-tagger.sh -y         # Skip confirmation prompt for minor/major
#   ./scripts/release-tagger.sh --notes-file FILE   # Read website release notes from Markdown/text
#   ./scripts/release-tagger.sh --highlight "Text"  # Add website highlight bullet (repeatable)
#   ./scripts/release-tagger.sh --edit-notes        # Open $EDITOR for website release notes
#   ./scripts/release-tagger.sh --skip-site         # Skip automatic axonwall.com submodule sync
# ==============================================================================

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

if [ -n "$(git status --porcelain -- ':!axonwall.com')" ]; then
  echo "Error: Working tree has uncommitted changes outside axonwall.com. Commit or stash them before running release-tagger.sh." >&2
  exit 1
fi

VERSION_FILE="${REPO_ROOT}/VERSION"

if [ ! -f "${VERSION_FILE}" ]; then
  CURRENT_VERSION=$(node -p "require('./package.json').version")
  echo "${CURRENT_VERSION}" > "${VERSION_FILE}"
else
  CURRENT_VERSION=$(cat "${VERSION_FILE}" | tr -d "[:space:]")
fi

TARGET_ARG="patch"
PUSH_FLAG=false
YES_FLAG=false
NOTES_FILE=""
HIGHLIGHTS=()
EDIT_NOTES=false
SKIP_SITE=false

while [ $# -gt 0 ]; do
  case "$1" in
    --push|-p)
      PUSH_FLAG=true
      shift
      ;;
    --yes|-y)
      YES_FLAG=true
      shift
      ;;
    --notes-file|-n)
      if [ $# -lt 2 ]; then
        echo "Error: $1 requires a file path." >&2
        exit 1
      fi
      NOTES_FILE="$2"
      shift 2
      ;;
    --highlight)
      if [ $# -lt 2 ]; then
        echo "Error: --highlight requires text." >&2
        exit 1
      fi
      HIGHLIGHTS+=("$2")
      shift 2
      ;;
    --edit-notes)
      EDIT_NOTES=true
      shift
      ;;
    --skip-site)
      SKIP_SITE=true
      shift
      ;;
    *)
      TARGET_ARG="$1"
      shift
      ;;
  esac
done

IFS="." read -r MAJOR MINOR PATCH <<< "${CURRENT_VERSION}"
PATCH="${PATCH%%-*}"

case "${TARGET_ARG}" in
  patch)
    NEW_PATCH=$((PATCH + 1))
    NEW_VERSION="${MAJOR}.${MINOR}.${NEW_PATCH}"
    ;;
  minor)
    NEW_MINOR=$((MINOR + 1))
    NEW_VERSION="${MAJOR}.${NEW_MINOR}.0"
    ;;
  major)
    NEW_MAJOR=$((MAJOR + 1))
    NEW_VERSION="${NEW_MAJOR}.0.0"
    ;;
  v*)
    NEW_VERSION="${TARGET_ARG#v}"
    ;;
  *)
    if [[ "${TARGET_ARG}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
      NEW_VERSION="${TARGET_ARG}"
    else
      echo "Error: Unknown argument \"${TARGET_ARG}\"." >&2
      echo "Usage: $0 [patch|minor|major|<version>] [--push] [--yes]" >&2
      exit 1
    fi
    ;;
esac

if [[ ! "${NEW_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "Error: Invalid version \"${NEW_VERSION}\" (expected X.Y.Z semver)." >&2
  exit 1
fi

IFS="." read -r NEW_MAJ NEW_MIN NEW_PAT <<< "${NEW_VERSION}"
NEW_PAT="${NEW_PAT%%-*}"

RELEASE_TYPE="patch"
if [ "${TARGET_ARG}" == "major" ] || [ "${NEW_MAJ:-0}" -gt "${MAJOR:-0}" ]; then
  RELEASE_TYPE="major"
elif [ "${TARGET_ARG}" == "minor" ] || [ "${NEW_MIN:-0}" -gt "${MINOR:-0}" ]; then
  RELEASE_TYPE="minor"
fi

TAG_NAME="v${NEW_VERSION}"

echo "============================================================"
echo " Axonwall Release Tagger"
echo " Current Version: ${CURRENT_VERSION}"
echo " New Version:     ${NEW_VERSION} (${TAG_NAME}) [${RELEASE_TYPE}]"
echo "============================================================"

if git rev-parse "${TAG_NAME}" >/dev/null 2>&1; then
  echo "Error: Tag ${TAG_NAME} already exists in git!"
  exit 1
fi

if [ "${RELEASE_TYPE}" == "major" ] || [ "${RELEASE_TYPE}" == "minor" ]; then
  if [ "${YES_FLAG}" != true ]; then
    echo ""
    echo "⚠️  Attention: You are about to initiate a ${RELEASE_TYPE^^} release (${CURRENT_VERSION} -> ${NEW_VERSION})."
    read -r -p "Are you sure you want to proceed with this ${RELEASE_TYPE} release? [y/N]: " CONFIRMATION

    if [[ ! "${CONFIRMATION}" =~ ^[yY]([eE][sS])?$ ]]; then
      echo "Release aborted by user."
      exit 1
    fi
    echo ""
  fi
fi

echo ">> Running pre-release tests..."
CGO_ENABLED=0 go test . ./engine
CGO_ENABLED=0 go test -tags threat_harvester . ./engine
_tmp_bin="$(mktemp /tmp/axonwall-bin.XXXXXX)"
CGO_ENABLED=0 go build -trimpath -o "${_tmp_bin}" . && rm -f "${_tmp_bin}"
(cd terraform-provider-axonwall && CGO_ENABLED=0 go test ./...)
bash -n packaging/edge-uki/build-edge-uki.sh
repospec verify

echo ">> Updating VERSION file..."
echo "${NEW_VERSION}" > "${VERSION_FILE}"

echo ">> Updating Makefile, Go, SDK, and Myelin manifest versions..."
if [ -f Makefile ]; then
  sed -i -E "s/^VERSION := [0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?/VERSION := ${NEW_VERSION}/" Makefile
fi

if [ -f main.go ]; then
  sed -i -E "s/\"version\", \"[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?\"/\"version\", \"${NEW_VERSION}\"/" main.go
  sed -i -E "s/Version:([[:space:]]+)\"[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?\"/Version:\1\"${NEW_VERSION}\"/" main.go
fi

if [ -f sdk/ts/package.json ]; then
  node -e '
    const fs = require("fs");
    const [p, ver] = process.argv.slice(1);
    const json = JSON.parse(fs.readFileSync(p, "utf8"));
    json.version = ver;
    fs.writeFileSync(p, JSON.stringify(json, null, 2) + "\n");
  ' -- "sdk/ts/package.json" "${NEW_VERSION}"
fi

if [ -f packaging/myelin/axonwall-appliance.manifest.yaml ]; then
  sed -i -E "s/^(  version: )[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?/\1${NEW_VERSION}/" packaging/myelin/axonwall-appliance.manifest.yaml
fi

if [ -f packaging/myelin/axonwall-edge-uki.manifest.yaml ]; then
  sed -i -E "s/^(  version: )[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?/\1${NEW_VERSION}/" packaging/myelin/axonwall-edge-uki.manifest.yaml
  sed -i -E "s|/releases/download/v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?/axonwall-edge-sku-vm-virtio\.efi|/releases/download/v${NEW_VERSION}/axonwall-edge-sku-vm-virtio.efi|" packaging/myelin/axonwall-edge-uki.manifest.yaml
fi

SITE_SYNCED=false
if [ "${SKIP_SITE}" != true ]; then
  if [ -e "${REPO_ROOT}/axonwall.com/.git" ]; then
    echo ">> Syncing axonwall.com submodule for ${TAG_NAME}..."
    SYNC_ARGS=(--version "${NEW_VERSION}" --type "${RELEASE_TYPE}" --repo-dir "${REPO_ROOT}" --site-dir "${REPO_ROOT}/axonwall.com")
    if [ -n "${NOTES_FILE}" ]; then
      SYNC_ARGS+=(--notes-file "${NOTES_FILE}")
    fi
    if [ "${#HIGHLIGHTS[@]}" -gt 0 ]; then
      for hl in "${HIGHLIGHTS[@]}"; do
        SYNC_ARGS+=(--highlight "${hl}")
      done
    fi
    if [ "${EDIT_NOTES}" = true ]; then
      SYNC_ARGS+=(--edit)
    fi
    node "${REPO_ROOT}/scripts/sync-website-release.mjs" "${SYNC_ARGS[@]}"

    if [ -x "${REPO_ROOT}/axonwall.com/node_modules/.bin/tsc" ]; then
      echo ">> Verifying axonwall.com TypeScript check..."
      (cd "${REPO_ROOT}/axonwall.com" && ./node_modules/.bin/tsc --noEmit)
    fi

    # Exclude the nested SHA-256 docs submodule from status/add -A to avoid
    # cross-hash errors ("cannot add a submodule of a different hash algorithm");
    # pre-staged docs gitlink updates are still committed via --cached check.
    if [ -n "$(git -C "${REPO_ROOT}/axonwall.com" status --porcelain -- ':!docs')" ] || \
       ! git -C "${REPO_ROOT}/axonwall.com" diff --cached --quiet; then
      echo ">> Committing axonwall.com release update..."
      git -C "${REPO_ROOT}/axonwall.com" add -A -- ':!docs'
      git -C "${REPO_ROOT}/axonwall.com" commit -m "chore(release): prepare axonwall.com docs and release notes for ${TAG_NAME}"
    fi
    SITE_SYNCED=true
  else
    echo "⚠️  Warning: axonwall.com submodule not initialized; skipping website sync."
  fi
fi

echo ">> Staging and creating git commit..."
STAGE_FILES=()
for cand in \
  VERSION \
  Makefile \
  main.go \
  sdk/ts/package.json \
  packaging/myelin/axonwall-appliance.manifest.yaml \
  packaging/myelin/axonwall-edge-uki.manifest.yaml; do
  if [ -e "${cand}" ]; then
    STAGE_FILES+=("${cand}")
  fi
done
if [ "${SITE_SYNCED}" = true ]; then
  STAGE_FILES+=("axonwall.com")
fi
git add -- "${STAGE_FILES[@]}"

git commit -m "chore(release): bump version to ${NEW_VERSION}"

echo ">> Creating git tag ${TAG_NAME}..."
git tag -a "${TAG_NAME}" -m "Release ${TAG_NAME}"

echo "============================================================"
echo " Successfully created release ${TAG_NAME}!"
echo " Commit: $(git rev-parse --short HEAD)"
echo " Tag:    ${TAG_NAME}"
echo "============================================================"

if [ "${PUSH_FLAG}" = true ]; then
  if [ "${SITE_SYNCED}" = true ]; then
    echo ">> Pushing axonwall.com submodule to origin main..."
    git -C "${REPO_ROOT}/axonwall.com" push origin HEAD:main
  fi
  echo ">> Pushing HEAD and tag to origin..."
  git push origin HEAD
  git push origin "${TAG_NAME}"
  echo ">> Pushed! GitHub Actions workflow \"Axonwall CI & UKI Release\" will now trigger on tag ${TAG_NAME}."
else
  echo ""
  echo "To trigger GitHub Actions build for this release, push branch and tag:"
  echo "  git push origin main"
  echo "  git push origin ${TAG_NAME}"
  echo ""
  echo "Or re-run this script with --push flag next time:"
  echo "  ./scripts/release-tagger.sh [patch|minor|major] --push"
fi
