#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=../publish/common.sh
source "${ROOT_DIR}/scripts/publish/common.sh"

TMP_BASE="${ROOT_DIR}/.tmpbuild"
mkdir -p "${TMP_BASE}"
TMP_DIR="$(mktemp -d "${TMP_BASE}/publish-privacy.XXXXXX")"
UNTRACKED_FILE="$(mktemp "${ROOT_DIR}/publish-untracked.XXXXXX")"

cleanup() {
  rm -f "${UNTRACKED_FILE}"
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

fail() {
  echo "[publish-privacy] $*" >&2
  exit 1
}

TARGET_DIR="${TMP_DIR}/public-tree"
publish_copy_worktree "${TARGET_DIR}"

if [[ -e "${TARGET_DIR}/$(basename "${UNTRACKED_FILE}")" ]]; then
  fail "untracked file was copied into the public tree"
fi

publish_history_audit || fail "repository history audit failed"
publish_secret_name_audit "${TARGET_DIR}" || fail "clean public tree failed filename audit"
publish_sensitive_content_audit "${TARGET_DIR}" || fail "clean public tree failed content audit"

touch "${TARGET_DIR}/private.pem"
if publish_secret_name_audit "${TARGET_DIR}" >/dev/null 2>&1; then
  fail "secret filename was accepted"
fi
rm -f "${TARGET_DIR}/private.pem"

printf 'AKIA%s\n' '1234567890ABCDEF' >"${TARGET_DIR}/credential.txt"
if publish_sensitive_content_audit "${TARGET_DIR}" >/dev/null 2>&1; then
  fail "credential-shaped content was accepted"
fi
rm -f "${TARGET_DIR}/credential.txt"

# Check the actual history gate in isolated repositories. The GitHub service
# identity is public by design; a developer's personal address is not.
identity_fixture() {
  local name="$1" author="$2" committer="$3"
  local fixture="${TMP_DIR}/identity-${name}"
  mkdir -p "${fixture}"
  git -C "${fixture}" init -q
  GIT_AUTHOR_NAME="Fixture Author" GIT_AUTHOR_EMAIL="${author}" \
  GIT_COMMITTER_NAME="Fixture Committer" GIT_COMMITTER_EMAIL="${committer}" \
    git -C "${fixture}" -c commit.gpgsign=false commit -q --allow-empty -m "identity fixture"
  PUBLISH_ROOT_DIR="${fixture}" SRE_PUBLISH_ALLOW_PUBLIC_EMAILS=0 publish_history_audit
}

identity_fixture "public" "123+fixture@users.noreply.github.com" "noreply@github.com" ||
  fail "GitHub service no-reply committer was rejected"
if identity_fixture "private-author" "author@example.invalid" "noreply@github.com" >/dev/null 2>&1; then
  fail "personal author was accepted with a GitHub service no-reply committer"
fi
if identity_fixture "private-committer" "123+fixture@users.noreply.github.com" "staff@github.com" >/dev/null 2>&1; then
  fail "non-no-reply GitHub-domain committer was accepted"
fi

echo "[publish-privacy] ok"
