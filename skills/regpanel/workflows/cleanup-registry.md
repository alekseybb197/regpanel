# Workflow: safe registry cleanup

**Goal:** find outdated/unneeded tags and manifests and delete them via
`delete_tag`/`delete_manifest` without touching the images that matter, with
explicit user confirmation for each object.

**Prerequisites:** `mcp.readOnly: false`; the registry has `readOnly: false` in
`list_registries`; MCP tools `list_registries`, `list_repositories`,
`list_tags`, `get_manifest`, `inspect_image`, `delete_tag`, `delete_manifest`.
Deletion must be enabled in the registry (`storage.delete.enabled` /
`REGISTRY_STORAGE_DELETE_ENABLED=true`; for zot it is on by default), otherwise
`405`.

## Steps

1. **Define the criteria.** Ask the user: registry, repository(ies) (or the
   whole catalog), which tags are candidates for deletion (e.g. old versions,
   only `dev-*`, all but the last N, specific tags). If the criterion depends
   on age — remember that a tag itself carries no age; the reference is
   `config.created` from `inspect_image` (image build date). Do not guess
   silently.

2. **Collect candidates.**
   - `list_repositories` (if the repository is not specified) → `list_tags` for
     each needed repository (mind `truncated: true`).
   - For each candidate: `get_manifest` (tag → `digest`, `mediaType`); if
     needed, `inspect_image` → `config.created`.
   - Mark tags that point to the **same digest** (shared manifest): deleting
     one tag does not delete the manifest while other tags reference it.

3. **Build a plan and get consent.** Show the user the list
   "repository:tag → digest" with the reason for selection. Warn that:
   - deleting a tag removes only the reference; the manifest stays while other
     tags reference it;
   - deleting a manifest by digest (`delete_manifest`) is irreversible for all
     tags referencing it;
   - **disk space is not freed** until the registry garbage collection runs
     (`registry garbage-collect` / `zot gc`) — not available via MCP.

   Do not delete anything without user consent.

4. **Delete one by one, with confirmation.**
   For each tag:
   - First `delete_tag` call: `registry`, `repository`, `tag` (without
     `confirm_digest`). Response — `confirmationRequired: true`, `digest` and
     `summary`.
   - Compare `digest` with the plan; if the tag was retagged (digest changed) —
     stop and show the user the new state.
   - Show `summary` to the user and get confirmation for this exact object, then
     repeat with `confirm_digest: "{digest}"`.
   - Verify the tag is gone: `list_tags` for the repository.

   Use `delete_manifest` only if the user explicitly asks to delete a manifest
   by digest (e.g. untagged after tag deletion): `registry`, `repository`,
   `digest` → the first call without `confirm_digest` returns a confirmation →
   show the summary → repeat with `confirm_digest` equal to the same digest.

5. **Report.** List what was deleted (deleted, skipped/not found, errors) and
   remind that registry GC frees the disk.

## Notes

- **No bulk auto-confirmations:** never substitute `confirm_digest`
  programmatically without user consent, never delete "everything found"
  without showing the plan.
- `405` from the registry — deletion is disabled in its configuration; the hint
  comes in the error text. Tell the user and stop.
- After deleting a tag the repository may disappear from the catalog if no tags
  remain — that is normal.
- For a registry with `containerApi` (Selectel etc.) deletion goes through it
  automatically; provider garbage collection is not available via MCP.
- A repeated `delete_tag` for an already deleted tag returns an error — not a
  reason to retry the operation.
