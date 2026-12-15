# regpanel

**English** · [Русский](README.ru.md) · [中文](README.zh.md)

Web panel and CLI for Docker Registry (Distribution API v2 / OCI Distribution Spec).
A single static binary with no external dependencies: it works both as a terminal
utility and as a service — standalone or as a sidecar next to the registry.

- **Browse**: repository catalog, tags, manifests (images, multi-platform indexes,
  OCI artifacts), image config, layers, build history.
- **Export**: a full image (`.tar`, compatible with `docker load` and OCI Image
  Layout), a manifest, a single layer or the config. Multi-arch: platform selection.
- **Import**: a `docker save` / OCI layout archive (`.tar` or `.tar.gz`) into a given
  `repo:tag`, deduplicating blobs that already exist.
- **Pull from external registries**: import an image from a registry that is not in
  the configuration (Docker Hub, ghcr.io, quay.io, private ones) with one-time
  credentials that are never stored; SSRF shield for source addresses.
- **Delete**: a tag or a manifest by digest (web UI, CLI and HTTP API); a hint when
  `registry:2` answers `405` with `storage.delete.enabled` turned off. Disk space is
  reclaimed by the registry garbage collection:
  `docker exec registry registry garbage-collect /etc/docker/registry/config.yml`.
- **Copy between registries**: server-side image copy from one connected registry to
  another, preserving digests; a multi-arch index as a whole or a single platform.
- **Progress and cancellation**: long copy/pull operations stream NDJSON progress
  events to the web UI (live counters, cancel button).
- **Multiple registries** in one panel; Basic and Bearer (token) authentication to
  registries, read-only mode.
- **Configuration in YAML only** (a single file, several files or a `conf.d/`
  directory), changes are applied hot; an invalid configuration never breaks the
  running service.
- **Panel access**: localhost without authentication by default; HTTP Basic (plain
  password, file or PBKDF2 hash); HTTP or HTTPS with your own certificate or an
  automatically generated self-signed one.
- **UI**: light/dark theme, English/Russian/Chinese interface switcher (default set
  by `ui.language`, the choice is remembered in the browser), list panel + details
  panel, right-click operations, keyboard navigation.

![Panel](docs/img/ui-dark-en.png)

## Quick start

```bash
# a registry to experiment with (distribution); REGISTRY_STORAGE_DELETE_ENABLED=true
# enables tag/manifest deletion via the panel (otherwise the registry answers 405)
docker run -d -p 5001:5000 --name registry \
  -e REGISTRY_STORAGE_DELETE_ENABLED=true registry:2

# or the lightweight OCI registry zot (arm64 image; for amd64 use zot-linux-amd64)
docker run -d --name my-zot -p 5002:5000 ghcr.io/project-zot/zot-linux-arm64:latest

# build (Go ≥ 1.24) — or download the binary from the Releases page
make build                      # → bin/regpanel

# panel at http://127.0.0.1:8080 for a single registry, no config file
bin/regpanel --url http://localhost:5001 serve      # for distribution
bin/regpanel --url http://localhost:5002 serve      # for zot

# or with a configuration
bin/regpanel -c examples/regpanel.yaml serve
```

> **macOS:** binaries downloaded from the release archives are quarantined by
> Gatekeeper. If macOS refuses to run the binary, remove the attribute once:
> `xattr -d com.apple.quarantine <path to regpanel>`.

Deleting a tag/manifest removes the record from the registry immediately, but disk
space is reclaimed only by garbage collection. For `registry:2`, run this after
deletion:

```bash
docker exec registry registry garbage-collect /etc/docker/registry/config.yml
```

Container:

```bash
docker run --rm -p 127.0.0.1:8080:8080 \
  -v "$PWD/examples/regpanel.yaml:/etc/regpanel/config.yaml:ro" \
  ghcr.io/alekseybb197/regpanel:latest
```

> In a container `server.listen` must be `0.0.0.0:8080`, otherwise the port is not
> reachable from outside. If you expose the panel beyond localhost, enable
> `server.auth.basic` (and TLS).

## CLI

Global flags (`-c`, `-r`, `--url`, `--json`, `--insecure`) are accepted both before
and after the command name.

```text
regpanel [-c config]... [-r registry] [--url URL] <command>

serve                         web panel
registries [--ping]           registries from the configuration
repos                         catalog
tags <repo>                   tags
manifest <ref> [--platform]   manifest (JSON)
config <ref> [--platform]     image config (JSON)
export <ref> -o img.tar       export an image (docker load / OCI layout)
layer <repo@digest> -o file   export a layer
import <img.tar> <repo:tag>   import an image
pull <source> <repo:tag> --to <registry>  import from an external registry
delete <repo:tag|repo@digest> delete a tag or a manifest [-y]
copy <src-ref> <dst-repo:tag> --to <registry>  copy an image [--platform]
mcp                           MCP server for AI agents (stdio, JSON-RPC)
cleanup <repo> <ref>... [-y]  batch-delete tags/digests (Container API)
gc [--untagged] [-y]          trigger registry garbage collection (Container API)
check-config                  validate the configuration
hash-password                 PBKDF2 password hash for server.auth
healthcheck                   liveness check (Docker HEALTHCHECK)
```

Examples:

```bash
regpanel -r prod tags team/api
regpanel export team/api:1.4.2 --platform linux/arm64 -o api.tar && docker load -i api.tar
docker save myapp:dev | gzip > myapp.tar.gz && regpanel import myapp.tar.gz team/myapp:dev
regpanel pull nginx:1.25 team/nginx:1.25 --to prod
regpanel delete team/api:1.4.1           # delete a tag (asks for confirmation)
regpanel delete team/api@sha256:… -y     # delete a manifest by digest, no prompt
regpanel -r staging copy team/api:1.4.2 team/api:1.4.2 --to prod   # move an image between registries
regpanel --json repos | jq -r '.repositories[]'
printf '%s' 'S3cret!' | regpanel hash-password
```

## Documentation

| Document | Contents |
|---|---|
| [docs/architecture.md](docs/architecture.md) | design, diagrams, data flows |
| [docs/configuration.md](docs/configuration.md) | all YAML parameters, file merging, hot-reload |
| [docs/deployment.md](docs/deployment.md) | binary + systemd, Docker, sidecar in Compose and Kubernetes, TLS, auth |
| [docs/usage.md](docs/usage.md) | UI, hotkeys, HTTP API |
| [docs/mcp.md](docs/mcp.md) | MCP server for AI agents: setup, tools, security, [skill](skills/regpanel/SKILL.md) |
| [docs/security.md](docs/security.md) | threat model and countermeasures |
| [docs/testing.md](docs/testing.md) | unit tests, testbed, CI |

## Development

```bash
make test     # unit tests with -race
make lint     # gofmt, go vet, staticcheck
make e2e      # registry:2 + sidecar testbed in docker compose, plus e2e tests
make docker   # container image
```

Contributing — process, branches, code standards and PR requirements:
[CONTRIBUTING.md](CONTRIBUTING.md). Issue templates are in `.github/ISSUE_TEMPLATE/`.

Changes are recorded in [CHANGELOG.md](CHANGELOG.md).
