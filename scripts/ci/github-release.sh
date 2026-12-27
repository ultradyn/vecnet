#!/usr/bin/env bash
# Puts the tested package on a GitHub Release after npm has accepted it.
# The release stays a draft until its package is there. The upload is the only
# slow part. When it does not end in time the draft stays and says what is
# missing: npm has the package, and a person finishes the draft
# (scripts/ci/README.md, "npm publication recovery").
set -euo pipefail
case "${NPM_STATE:-}" in
  pending|verified) ;;
  *) echo 'Expected explicit pending or verified npm publication state' >&2; exit 1 ;;
esac
pending_notes="npm accepted the upload for $TAG, but it is not yet verified visible in the public registry. This draft does not establish npm availability. Do not republish this version. The controller must verify the public tarball against the tested artifact before finalizing this draft or installing."
# The step has 14 s for everything. What is left after this serves to say that
# the package is missing.
seconds=${GITHUB_RELEASE_SECONDS:-11}
created=
if draft=$(gh release view "$TAG" --json isDraft --jq .isDraft 2>/dev/null); then
  if [ "$NPM_STATE" = pending ] && [ "$draft" != true ]; then
    echo 'npm visibility is pending but the GitHub Release is already public; controller review required' >&2
    exit 1
  fi
  gh release upload "$TAG" dist/SHA256SUMS --clobber
  if [ "$NPM_STATE" = pending ]; then
    gh release edit "$TAG" --draft --notes "$pending_notes"
  fi
else
  created=true draft=true
  flags=()
  if [ "$NPM_TAG" = next ]; then flags+=(--prerelease); fi
  if [ "$NPM_STATE" = pending ]; then flags+=(--notes "$pending_notes"); fi
  gh release create "$TAG" dist/SHA256SUMS --draft \
    --verify-tag --title "$TAG" --generate-notes "${flags[@]}"
fi

left=$((seconds - SECONDS)) code=124
if [ "$left" -gt 0 ]; then
  code=0
  timeout "$left" gh release upload "$TAG" "dist/$TARBALL" --clobber || code=$?
fi
case "$code" in
  0) ;;
  124)
    if [ "$draft" != true ]; then
      echo "The GitHub Release $TAG is public but its package $TARBALL is missing: the upload took too long" >&2
      exit 1
    fi
    missing="The upload of the package took too long, so $TARBALL is missing here. npm accepted $TAG: do not republish this version or rerun its workflow. The controller must upload the tested artifact of this run before finalizing this draft."
    if [ "$NPM_STATE" = pending ]; then missing="$pending_notes"$'\n\n'"$missing"; fi
    gh release edit "$TAG" --draft --notes "$missing"
    echo "::warning title=GitHub Release $TAG is incomplete::The upload of $TARBALL took too long. The release stays a draft; see the summary."
    if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
      printf '## GitHub Release %s is incomplete\n\n%s\n\n```bash\ngh release upload %s dist/%s --clobber\n```\n' "$TAG" "$missing" "$TAG" "$TARBALL" >> "$GITHUB_STEP_SUMMARY"
    fi
    exit 0 ;;
  *) exit "$code" ;;
esac
# Existing drafts require controller verification of public tarball bytes.
# Matching npm metadata alone must not finalize them automatically.
if [ -n "$created" ] && [ "$NPM_STATE" = verified ]; then
  gh release edit "$TAG" --draft=false
fi
