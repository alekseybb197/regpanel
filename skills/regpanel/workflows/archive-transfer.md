# Workflow: local image archives

**Goal:** export an image from a regpanel registry to a local `.tar` (compatible
with `docker load` and OCI Image Layout) and/or import an image into a registry
from a local `docker save` / OCI layout archive — via the `mcp.filesDir` file
sandbox.

**Prerequisites:**
- `mcp.filesDir` is set (an absolute sandbox path), otherwise
  `import_image`/`export_image` are hidden from `tools/list` and unavailable;
- `mcp.readOnly: false`; for `import_image` — the target is not `readOnly`;
- MCP tools `list_registries`, `get_manifest`, `inspect_image`, `export_image`,
  `import_image` (`list_tags` if needed).

**Sandbox:** file paths are **relative inside `mcp.filesDir` only** (e.g.
`api-1.4.2.tar` or `backups/api.tar.gz`; nested directories must exist). `..`,
absolute paths and symlinks outside are rejected. The administrator limits the
directory and its size; the unpack limit on import is `4 × server.maxUploadSize`.

## A. Export an image to an archive (`export_image`)

1. Clarify the registry, repository, `reference` (tag or digest) and the file
   name (`file`). If `reference` is a multi-arch index, decide which platform to
   export: without `platform` the default platform (the running regpanel host)
   is used; for another one pass `platform: "os/arch[/variant]"`. Platform list
   of an index — `get_manifest` with `raw: true`.
2. Check the file is not yet taken: if a previous call returned a "file already
   exists" error — ask the user whether to replace the file (`overwrite: true`)
   or pick another name. Do not pass `overwrite: true` without consent.
3. Call `export_image`: `file`, `repository`, `reference`, [`registry`,
   `platform`, `overwrite`]. Result: `file`, `digest`, `mediaType`, `platform`,
   `layers`, `bytes`, `registry`, `reference`. On error the incomplete archive
   is removed by the server automatically.
4. Tell the user the file path (relative to `mcp.filesDir`), digest, layer
   count and size. The archive can be loaded with `docker load -i {file}`.

## B. Import an image from an archive (`import_image`)

1. Clarify:
   - `file` — relative path to the archive inside `mcp.filesDir` (`.tar` or
     `.tar.gz`);
   - target: `registry` (from `list_registries`, not `readOnly`), `repository`,
     `tag`;
   - if the archive contains several images (a multi-tag `docker save`) —
     `source` (a tag or image name from the archive); otherwise the tool picks
     the archive image/the only one;
   - if the archive is multi-platform — the needed `platform` (otherwise the
     default is picked).
2. Check the target registry/tag: `list_tags`/`get_manifest` in the target — if
   the tag exists, record its current digest and warn the user about overwriting.
3. **Two-step confirmation `confirm_target`:**
   - first `import_image` call without `confirm_target` — nothing changes,
     returns `confirmationRequired: true` with `target: "{repository}:{tag}"` and
     `summary` (the summary includes the current digest of the overwritten tag,
     if any);
   - show `summary` to the user and get consent;
   - repeat the call with `confirm_target` equal to `target` from the response.
   If `confirmationRequired` with `expected`/`given` is returned — repeat with
   `expected`.
4. Verify the result: check `digest` in the response; if needed `get_manifest`
   in the target by `repository:tag` — the digest must match the `digest` from
   the import result. Tell the user `format`, `digest`, `reference`,
   `blobsPushed`/`blobsSkipped`.

## C. Registry → archive → another registry

A combination of A and B: `export_image` from the source to a file, then
`import_image` of the same file into the target (with another `repository`/`tag`).
The import digest must match the export digest — if it differs (e.g. because of
platform selection for an index), explain to the user: exporting an index
exports one platform, and that platform digest is what lands in the target. If
the platform does not matter and a bit-for-bit move of the whole index is
needed — prefer `copy_image` between regpanel registries (see
`promote-image.md`).

## Notes

- Do not use `import_image`/`export_image` for external registries not described
  in the configuration — use `pull_external` (anonymous sources) and
  `copy_image` (regpanel registries) for that.
- Archives from `docker save` (classic or OCI format) and `oci-archive` from
  skopeo are accepted on import; symlink/hardlink layer deduplication in
  `docker save` is supported.
- Do not load or export archives without an explicit user task: files take disk
  space in `mcp.filesDir`, and exporting a large image may be slow.
