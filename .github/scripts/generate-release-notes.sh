#!/usr/bin/env bash
# generate-release-notes.sh — Use the Claude API to produce user-facing release
# notes from the git log between the two most recent tags (or between a tag and
# HEAD). The output is written to a file suitable for goreleaser --release-notes.
#
# When run locally (not in CI), notes are saved to docs/releasenotes/<version>.md
# so they can be reviewed, edited, and committed before the release. If notes
# already exist for the version, the script exits without overwriting — delete
# the file and re-run to regenerate.
#
# Required env:
#   ANTHROPIC_API_KEY   — Claude API key
#   GITHUB_TOKEN        — GitHub token for fetching PR descriptions
#   GITHUB_REPOSITORY   — owner/repo (set automatically in Actions)
#
# Optional env:
#   RELEASE_TAG         — tag being released (default: latest tag)
#   PREVIOUS_TAG        — previous tag to diff against (default: second-latest)
#   OUTPUT_FILE         — path to write notes (default: release-notes.md)
#   CLAUDE_MODEL        — model to use (default: claude-opus-5-6)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

OUTPUT_FILE="${OUTPUT_FILE:-release-notes.md}"
CLAUDE_MODEL="${CLAUDE_MODEL:-claude-opus-5-6}"

# ---------------------------------------------------------------------------
# Resolve tags
# ---------------------------------------------------------------------------
if [ -z "${RELEASE_TAG:-}" ]; then
  RELEASE_TAG="$(git describe --tags --abbrev=0 2>/dev/null || true)"
  if [ -z "$RELEASE_TAG" ]; then
    echo "ERROR: No tags found. Cannot generate release notes." >&2
    exit 1
  fi
fi

# If the tag doesn't exist yet (pre-generating before release), use HEAD.
if git rev-parse "$RELEASE_TAG" >/dev/null 2>&1; then
  RELEASE_REF="$RELEASE_TAG"
  # Warn if the tag points to a commit not reachable from main or a release branch.
  TAG_COMMIT="$(git rev-list -n1 "$RELEASE_TAG")"
  ON_VALID_BRANCH=false
  MAIN_REF="$(git rev-parse refs/remotes/origin/main 2>/dev/null || git rev-parse refs/heads/main 2>/dev/null || true)"
  if [ -n "$MAIN_REF" ] && git merge-base --is-ancestor "$TAG_COMMIT" "$MAIN_REF"; then
    ON_VALID_BRANCH=true
  fi
  if [ "$ON_VALID_BRANCH" = false ]; then
    # Check release branches.
    for ref in $(git for-each-ref --format='%(refname)' 'refs/remotes/origin/release/' 'refs/heads/release/' 2>/dev/null); do
      if git merge-base --is-ancestor "$TAG_COMMIT" "$ref" 2>/dev/null; then
        ON_VALID_BRANCH=true
        break
      fi
    done
  fi
  if [ "$ON_VALID_BRANCH" = false ]; then
    echo "WARNING: Tag ${RELEASE_TAG} is not on main or any release branch. The release workflow will reject this." >&2
    echo "  Delete the tag, ensure your commit is on the correct branch, and re-tag." >&2
  fi
else
  RELEASE_REF="HEAD"
  echo "Tag ${RELEASE_TAG} not found locally — using HEAD"
fi

if [ -z "${PREVIOUS_TAG:-}" ]; then
  if git rev-parse "$RELEASE_TAG" >/dev/null 2>&1; then
    # Tag exists — find the next-oldest tag by version sort.
    PREVIOUS_TAG="$(git tag --sort=-v:refname | grep -A1 "^${RELEASE_TAG}\$" | tail -1 || true)"
    # If grep matched the last tag (no line after it), PREVIOUS_TAG equals
    # RELEASE_TAG — treat that as "no previous tag".
    if [ "$PREVIOUS_TAG" = "$RELEASE_TAG" ]; then
      PREVIOUS_TAG=""
    fi
  else
    # Tag doesn't exist yet (pre-generating notes) — use the latest tag.
    PREVIOUS_TAG="$(git tag --sort=-v:refname | head -1 || true)"
  fi
fi

if [ -n "$PREVIOUS_TAG" ]; then
  RANGE="${PREVIOUS_TAG}..${RELEASE_REF}"
  echo "Generating release notes for ${PREVIOUS_TAG}..${RELEASE_TAG}"
else
  RANGE="${RELEASE_REF}"
  echo "Generating release notes for all commits up to ${RELEASE_TAG} (no previous tag)"
fi

# ---------------------------------------------------------------------------
# Check for pre-committed release notes
# ---------------------------------------------------------------------------
RELEASE_NOTES_DIR="${PROJECT_ROOT}/docs/releasenotes"
RELEASE_NOTES_FILE="${RELEASE_NOTES_DIR}/${RELEASE_TAG}.md"

if [ -f "$RELEASE_NOTES_FILE" ]; then
  echo "Using pre-committed release notes: docs/releasenotes/${RELEASE_TAG}.md"
  cp "$RELEASE_NOTES_FILE" "$OUTPUT_FILE"
  exit 0
fi

# ---------------------------------------------------------------------------
# Collect commit log
# ---------------------------------------------------------------------------
COMMIT_LOG="$(git log "${RANGE}" --pretty=format:'%h %s' --no-merges 2>/dev/null || true)"
if [ -z "$COMMIT_LOG" ]; then
  COMMIT_LOG="$(git log "${RANGE}" --pretty=format:'%h %s' 2>/dev/null || true)"
fi

if [ -z "$COMMIT_LOG" ]; then
  echo "No commits found in range ${RANGE}. Writing empty notes." >&2
  echo "# ${RELEASE_TAG}" > "$OUTPUT_FILE"
  exit 0
fi

# ---------------------------------------------------------------------------
# Collect merged PR numbers and their descriptions via GitHub API
# ---------------------------------------------------------------------------
PR_CONTEXT=""
if [ -n "${GITHUB_TOKEN:-}" ] && [ -n "${GITHUB_REPOSITORY:-}" ]; then
  # Extract PR numbers from merge commit messages or (#NNN) references
  PR_NUMBERS="$(git log "${RANGE}" --pretty=format:'%s' | grep -oE '#[0-9]+' | tr -d '#' | sort -un || true)"

  for pr in $PR_NUMBERS; do
    PR_JSON="$(curl -sf \
      -H "Authorization: token ${GITHUB_TOKEN}" \
      -H "Accept: application/vnd.github+json" \
      "https://api.github.com/repos/${GITHUB_REPOSITORY}/pulls/${pr}" 2>/dev/null || true)"
    if [ -n "$PR_JSON" ]; then
      PR_TITLE="$(echo "$PR_JSON" | jq -r '.title // empty')"
      PR_BODY="$(echo "$PR_JSON" | jq -r '(.body // "") | split("\n") | .[0:50] | join("\n")')"
      PR_LABELS="$(echo "$PR_JSON" | jq -r '[.labels[].name] | join(", ")' 2>/dev/null || true)"
      if [ -n "$PR_TITLE" ]; then
        PR_CONTEXT="${PR_CONTEXT}
--- PR #${pr}: ${PR_TITLE} ---
Labels: ${PR_LABELS}
${PR_BODY}
"
      fi
    fi
  done
fi

# ---------------------------------------------------------------------------
# Build the prompt
# ---------------------------------------------------------------------------
# The Go version pbflags requires at a given ref.
go_version() {
  git show "$1:go.mod" 2>/dev/null | awk '$1 == "go" { print $2; exit }' || true
}
GO_BEFORE=""
if [ -n "$PREVIOUS_TAG" ]; then
  GO_BEFORE="$(go_version "$PREVIOUS_TAG")"
fi
GO_AFTER="$(go_version "$RELEASE_REF")"

PROMPT="You are writing release notes for pbflags version ${RELEASE_TAG}.

pbflags is a feature-flag management system built on Protocol Buffers. It includes:
- A gRPC server for flag evaluation
- A protoc code-generation plugin (protoc-gen-pbflags)
- A sync tool for pushing flag definitions to the server
- Client libraries (Go, Java)

Below are the commits and PR descriptions between ${PREVIOUS_TAG:-'the beginning'} and ${RELEASE_TAG}.

## Commits
${COMMIT_LOG}

## Required Go version (from go.mod)
Before: ${GO_BEFORE:-unknown}
After: ${GO_AFTER:-unknown}

## Pull Request Details
${PR_CONTEXT:-'(No PR details available)'}

## Instructions

Write concise, user-facing release notes in Markdown. Follow these rules:
1. Group changes by THEME (e.g., \"Server\", \"Code Generation\", \"Client Libraries\", \"Infrastructure\"), not by conventional-commit category.
2. Highlight breaking changes at the top in a dedicated \"Breaking Changes\" section (only if there are any).
3. Highlight new capabilities and improvements users will notice.
4. Include a \"Migration Steps\" section if any changes require user action (only if needed).
5. Use bullet points. Each bullet should be a single clear sentence.
6. Do NOT list every commit — synthesize related changes into coherent bullets.
7. Do NOT include commit hashes or PR numbers in the output.
8. Keep the total length under 60 lines.
9. Start with a one-sentence summary of the release theme.
10. Use a level-2 heading (##) for each section.
11. Leave out changes that only affect people working on pbflags itself, such as CI, issue tracking, repository secrets, and contributor docs.
12. Output only the release notes. They are published as is, so do not add comments to the maintainer.
13. Dependency update PRs quote the dependency's own release notes. Those describe the dependency, not pbflags: never turn them into pbflags breaking changes, requirements, features, or migration steps."

# ---------------------------------------------------------------------------
# Resolve API key (env var > sops file)
# ---------------------------------------------------------------------------
SOPS_FILE="${PROJECT_ROOT}/secrets.sops.yml"
if [ -z "${ANTHROPIC_API_KEY:-}" ] && [ -f "$SOPS_FILE" ] && command -v sops >/dev/null 2>&1; then
  ANTHROPIC_API_KEY="$(sops -d --extract '["anthropic_api_key"]' "$SOPS_FILE" 2>/dev/null || true)"
  if [ -n "$ANTHROPIC_API_KEY" ]; then
    echo "Using API key from secrets.sops.yml"
  fi
fi

# ---------------------------------------------------------------------------
# Call Claude API
# ---------------------------------------------------------------------------

# Write the plain commit list instead of Claude's notes, say why, and exit 0 so
# a release is not blocked. In GitHub Actions the reason is also shown as an
# annotation on the run.
fall_back() {
  echo "WARNING: $1 Falling back to commit list." >&2
  if [ -n "${GITHUB_ACTIONS:-}" ] && [ -n "${ANTHROPIC_API_KEY:-}" ]; then
    echo "::warning title=Release notes not written by Claude::$1"
  fi
  {
    echo "# ${RELEASE_TAG}"
    echo ""
    echo "## Changes"
    echo ""
    echo "$COMMIT_LOG" | sed 's/^/- /'
  } > "$OUTPUT_FILE"
  exit 0
}

if [ -z "${ANTHROPIC_API_KEY:-}" ]; then
  fall_back "ANTHROPIC_API_KEY not set and no sops secret found."
fi

RESPONSE_FILE="$(mktemp)"
trap 'rm -f "$RESPONSE_FILE"' EXIT

# The body goes through stdin because Linux limits one argument to 128 KB, and
# the key through a config file so it does not show in the process list.
# max_tokens covers the model's thinking as well as the notes.
HTTP_STATUS="$(printf '%s' "$PROMPT" \
  | jq -Rs --arg model "$CLAUDE_MODEL" \
    '{model: $model, max_tokens: 16000, messages: [{role: "user", content: .}]}' \
  | curl -sS --max-time 180 --retry 2 \
    -K <(printf 'header = "x-api-key: %s"\n' "$ANTHROPIC_API_KEY") \
    -H "anthropic-version: 2023-06-01" \
    -H "content-type: application/json" \
    --data-binary @- \
    -o "$RESPONSE_FILE" -w '%{http_code}' \
    "https://api.anthropic.com/v1/messages")" \
  || fall_back "Could not reach the Claude API."

if [ "$HTTP_STATUS" != "200" ]; then
  ERROR="$(jq -r '.error.message // empty' "$RESPONSE_FILE" 2>/dev/null || true)"
  fall_back "Claude API returned HTTP ${HTTP_STATUS}: ${ERROR:-no error message}."
fi

# Anything but end_turn means the notes are cut short or were refused.
STOP_REASON="$(jq -r '.stop_reason // empty' "$RESPONSE_FILE" 2>/dev/null || true)"
if [ "$STOP_REASON" != "end_turn" ]; then
  fall_back "Claude stopped early (${STOP_REASON:-unreadable response})."
fi

# The response can start with thinking blocks, so pick the text by type.
NOTES="$(jq -r '[.content[] | select(.type == "text") | .text] | join("")' "$RESPONSE_FILE")"
if [ -z "$NOTES" ]; then
  fall_back "Claude returned no text."
fi
echo "Notes written by $(jq -r '"\(.model) (\(.usage.input_tokens) tokens in, \(.usage.output_tokens) out)"' "$RESPONSE_FILE")"

echo "$NOTES" > "$OUTPUT_FILE"
echo "Release notes written to ${OUTPUT_FILE}"

# Also save to docs/releasenotes/ for future reference when running locally.
# In CI (GitHub Actions sets CI=true), skip — the extra file makes git dirty and
# goreleaser refuses to run.
if [ -z "${CI:-}" ] && [ "$(cd "$(dirname "$OUTPUT_FILE")" && pwd)/$(basename "$OUTPUT_FILE")" != "$RELEASE_NOTES_FILE" ]; then
  mkdir -p "$RELEASE_NOTES_DIR"
  cp "$OUTPUT_FILE" "$RELEASE_NOTES_FILE"
  echo "Release notes also saved to docs/releasenotes/${RELEASE_TAG}.md"
fi
