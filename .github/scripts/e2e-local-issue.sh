#!/usr/bin/env bash
# Keeps one open issue per distribution and architecture while its local e2e tests fail on a run nobody watches
# (daily, release tag, manual). A failure opens the issue, or comments on the one already open; the
# next passing run comments and closes it.
#
# Usage: e2e-local-issue.sh <distribution> <arch> <success|failure> <test log>
# Needs gh with a token that may write issues, and the GITHUB_* variables Actions sets.
set -euo pipefail

distribution=$1
arch=$2
status=$3
log=$4

run_url="${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}"
title="Local e2e failing: ${distribution} on ${arch}"

open_issue() {
  gh issue list --repo "$GITHUB_REPOSITORY" --state open \
    --label e2e-local --label "$distribution" --label "$arch" \
    --json number --jq '.[0].number // empty'
}

trigger() {
  case "$GITHUB_EVENT_NAME" in
    schedule) echo "daily run on ${GITHUB_REF_NAME}" ;;
    push) echo "release tag **${GITHUB_REF_NAME}**" ;;
    *) echo "${GITHUB_EVENT_NAME} run on ${GITHUB_REF_NAME}" ;;
  esac
}

# The failing test steps and the first errors, from the go test -v output.
failure_report() {
  echo "Failed in [run ${GITHUB_RUN_ID}](${run_url}), $(trigger), commit ${GITHUB_SHA:0:8}."
  echo
  if [[ ! -s "$log" ]]; then
    echo "It failed before the tests ran: see the run."
    return
  fi
  local versions
  versions=$(grep -m1 -o 'Kubernetes versions: .*' "$log" || true)
  echo "KubeAid ${E2E_KUBEAID_VERSION:-unknown}. ${versions:-Kubernetes versions unknown}."
  echo
  echo "Failing steps:"
  echo '```text'
  grep -E '^\s*--- FAIL' "$log" | head -20 || true
  echo '```'
  echo
  echo "First errors:"
  echo '```text'
  grep -E 'Error:|ERROR' "$log" | cut -c1-300 | head -15 || true
  echo '```'
}

issue=$(open_issue)

case "$status" in
  success)
    [[ -n "$issue" ]] || exit 0
    gh issue comment "$issue" --repo "$GITHUB_REPOSITORY" \
      --body "Passing again in [run ${GITHUB_RUN_ID}](${run_url}), $(trigger)."
    gh issue close "$issue" --repo "$GITHUB_REPOSITORY"
    ;;
  failure)
    body=$(mktemp)
    failure_report >"$body"
    if [[ -n "$issue" ]]; then
      gh issue comment "$issue" --repo "$GITHUB_REPOSITORY" --body-file "$body"
      exit 0
    fi
    # Labels may be missing on the first failure; another job may create them at the same time.
    gh label create e2e-local --repo "$GITHUB_REPOSITORY" --color B60205 \
      --description "Local e2e tests failing outside pull requests" 2>/dev/null || true
    gh label create "$distribution" --repo "$GITHUB_REPOSITORY" --color 1D76DB 2>/dev/null || true
    gh label create "$arch" --repo "$GITHUB_REPOSITORY" --color 5319E7 2>/dev/null || true
    gh issue create --repo "$GITHUB_REPOSITORY" --title "$title" \
      --label e2e-local --label "$distribution" --label "$arch" --body-file "$body"
    ;;
  *)
    echo "status must be success or failure, not ${status}" >&2
    exit 2
    ;;
esac
