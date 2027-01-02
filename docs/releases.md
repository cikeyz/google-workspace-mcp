# Google Workspace MCP release process

The repository uses semantic version tags. The current release line is
`v3.2.0`.

## Release history

| Version | Development date | Milestone | Source | Artifacts |
|---|---|---|---|---|
| [v3.2.0](releases/v3.2.0.md) | 2027-01-02 | Daemon binary file transfer plane, single-process native Go tunnel with opt-in 1-RTT `fileBridge`, strict object-shaped MCP output schemas, and reliability hardening | `v3.2.0` | Windows, Linux, and macOS archives with SHA-256 files |
| [v3.1.1](releases/v3.1.1.md) | 2026-12-21 | Blind benchmark remediation, idempotency discoverability, stateless staged-list hardening, and Drive pagination safety | `v3.1.1` | Windows, Linux, and macOS archives with SHA-256 files |
| [v3.1.0](releases/v3.1.0.md) | 2026-12-21 | Agent-first safety, durable staged writes, Drive integrity, and telemetry | `v3.1.0` | Windows, Linux, and macOS archives with SHA-256 files |
| [v3.0.0](releases/v3.0.0.md) | 2026-12-19 | Native Go runtime, dual local transports, hosted MCP routing, and local REST fallback | `v3.0.0` (`f17e80f`) | Windows, Linux, and macOS archives with SHA-256 files (published 2026-12-19) |
| [v3.0.1](releases/v3.0.1.md) | 2026-12-20 | Prepared Go security patch and hosted routing hardening, superseded by v3.1.0 before a standalone tag | `v3.0.1` | Release note retained for migration history; no standalone tag |

## Version sources

- `internal/version/version.go` is the runtime default.
- `internal/mcpserver` reports the version through the CLI and MCP server info.
- `internal/hosted` sends the same version in hosted MCP client metadata.
- `internal/registry/manifest.json` records the release version alongside the
  compatibility inventory.
- `README.md` and `CHANGELOG.md` show the current public release.

Keep these values aligned in one release pull request. The release workflow
injects the tag version into the binary with `-ldflags`.

## Publish a release

1. Update the version sources, README, CHANGELOG, and the version-specific file under `docs/releases/`.
2. Run the repository checks from the pull request template.
3. Merge the release pull request into `master`.
4. Create an annotated tag in the form `vMAJOR.MINOR.PATCH` on the merge
   commit and push the tag.

```powershell
git tag -a v3.2.0 -m "Release v3.2.0"
git push origin v3.2.0
```

The tag workflow builds these targets:

- Windows amd64
- Linux amd64
- Linux arm64
- macOS amd64
- macOS arm64

Each archive is published with a matching SHA-256 checksum file. The workflow creates the
GitHub Release from the tag using the checked-in version-specific release note file.

## Release verification

After the workflow completes, verify the release page, each checksum, and the
version command from one downloaded asset.

```powershell
$archive = ".\google-workspace-v3.2.0-windows-amd64.zip"
$expected = (Get-Content ".\google-workspace-v3.2.0-windows-amd64.sha256").Split()[0]
$actual = (Get-FileHash $archive -Algorithm SHA256).Hash.ToLowerInvariant()
if ($actual -ne $expected) { throw "Checksum mismatch" }
Expand-Archive $archive -DestinationPath .\google-workspace-v3.2.0-windows-amd64
.\google-workspace-v3.2.0-windows-amd64\google-workspace.exe version
```

The expected version is the tag without its leading `v`, such as `3.2.0`.
