# Release process

The repository uses semantic version tags. The supported release line is
currently `v3.0.0`.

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

1. Update the version sources, README, CHANGELOG, and release notes.
2. Run the repository checks from the pull request template.
3. Merge the release pull request into `master`.
4. Create an annotated tag in the form `vMAJOR.MINOR.PATCH` on the merge
   commit and push the tag.

```powershell
git tag -a v3.0.0 -m "Release v3.0.0"
git push origin v3.0.0
```

The tag workflow builds these targets:

- Windows amd64
- Linux amd64
- Linux arm64
- macOS amd64
- macOS arm64

Each archive is published with a matching SHA-256 checksum file. The workflow creates the
GitHub Release from the tag and generates release notes from merged changes.

## Release verification

After the workflow completes, verify the release page, each checksum, and the
version command from one downloaded asset.

```powershell
$archive = ".\google-workspace-v3.0.0-windows-amd64.zip"
$expected = (Get-Content ".\google-workspace-v3.0.0-windows-amd64.sha256").Split()[0]
$actual = (Get-FileHash $archive -Algorithm SHA256).Hash.ToLowerInvariant()
if ($actual -ne $expected) { throw "Checksum mismatch" }
Expand-Archive $archive -DestinationPath .\google-workspace-v3.0.0-windows-amd64
.\google-workspace-v3.0.0-windows-amd64\google-workspace.exe version
```

The expected version is the tag without its leading `v`, such as `3.0.0`.
