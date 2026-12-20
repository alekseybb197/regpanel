# Workflow: promote an image between registries

**Goal:** move an image from a source registry to a target registry (or retag it
in the same registry), preserving the digest and verifying that the target holds
exactly the image the user approved.

**Prerequisites:** MCP tools `list_registries`, `list_tags`, `get_manifest`,
`inspect_image`, `copy_image`; the target has `readOnly: false` in
`list_registries` and `mcp.readOnly: false`; the target registry allows pushing
into the target repository.

## Steps

1. **Identify registries.** Call `list_registries`. Confirm the source and
   target registries with the user (or take them from the task); check the
   target has `readOnly: false`. If a registry is missing from the list, tell
   the user it is not in the `mcp.registries` allowlist.

2. **Find the tag in the source.** If the repository/tag is not given exactly,
   use `list_repositories` and `list_tags` (remember `truncated: true`). Confirm
   what to move: a specific tag or the current `latest`.

3. **Get the digest and source type.**
   - `get_manifest` in the source: `registry` (source), `repository`,
     `reference` (tag). Note `digest` and `mediaType`.
   - If `mediaType` is an index (multi-arch): `get_manifest` with `raw: true`
     and list platforms from `manifests[].platform`. Decide with the user
     whether to move the whole index or one platform.
   - If it is an index and one platform is needed: `inspect_image` with
     `platform` to verify the platform exists.

4. **Check the target repository and tag.** `list_tags` in the target for the
   target repository: if the target tag exists, run `get_manifest`/
   `inspect_image` in the target, note its current digest and warn the user
   that copying **overwrites** the tag.

5. **Build a plan and get consent.** Show the user:
   - source: `sourceRegistry/sourceRepository:reference` and its digest;
   - target: `targetRegistry/targetRepository:targetTag`;
   - scope: the whole index or platform `{platform}`;
   - if the target tag is taken — its current digest (will be overwritten).

   Do not proceed without explicit user consent.

6. **Copy (two-step confirmation).**
   - First `copy_image` call: `sourceRegistry`, `sourceRepository`,
     `reference`, `targetRegistry`, optional `targetRepository`, `targetTag`,
     `platform`. Without `confirm_digest`. It returns
     `confirmationRequired: true` with `digest` and `summary`.
   - Verify the `digest` in the response matches step 3, show `summary` to the
     user and wait for confirmation.
   - Repeat the same call with `confirm_digest: "{digest}"`.
   - If `confirmMismatch`/`expected != given` is returned — the source tag has
     changed: go back to steps 2–5 with the new digest.

7. **Verify the target.** `get_manifest` (or `inspect_image`) in the target by
   the target `repository:tag`:
   - without `platform` (whole index copied) — the digest must match the source
     digest from step 3;
   - with `platform` — the digest must match the platform manifest digest from
     the source index `raw`;
   - optionally `inspect_image` with `platform` — verify the config
     (entrypoint/cmd/env) matches.

8. **Report.** Tell what was copied, the old/new target digest, how many blobs
   were transferred and skipped (`blobsPushed`, `blobsSkipped`, `bytesPushed`),
   and that copying preserves the digest bit-for-bit.

## Notes

- Copying within the same registry (`sourceRegistry == targetRegistry`) works
  as a retag: blobs are not transferred, only the tag is created/overwritten.
- If the source is external (Docker Hub, ghcr.io) and not in `list_registries`,
  use `pull_external`: `source` (a reference, e.g. `nginx:1.25`), `registry`
  (target), `repository`, `tag`; the first call without `confirm_source`
  returns the digest, repeat with `confirm_source: "{digest}"`. Private sources
  and credentials are not supported via MCP.
- `readOnly` on the target → tool error; `405` does not apply to copying.
- If the user asks to move several tags — do them one at a time, with a
  separate confirmation and check for each.
