## Problem

What is wrong or missing, in one or two sentences.

## Solution

What this PR changes, in one or two sentences. Keep one focused change per PR.

Changelog: one user-facing sentence here, or `none`

## Traceability

Task issue: #<issue number>, or `none` with a short reason

- Requirement or plan ID: `<id>` or `none`
- API/tool surface changed: yes / no
- Security or permission impact: none, or describe it

## Test plan

- [ ] `go test -count=1 ./...` - observed result:
- [ ] `go test -race -count=1 ./...` - observed result:
- [ ] `go vet ./...` - observed result:
- [ ] `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...` - observed result:
- [ ] `go build -o bin/google-workspace ./cmd/google-workspace` - observed result:
- [ ] `gofmt -l .` is empty
- [ ] Live Google calls were not made, or the isolated fixture and result are described
- [ ] Skipped or unverified checks are stated here

## Safety and compatibility

- [ ] No credentials, tokens, OAuth state, generated binaries, or local state are included
- [ ] Mutating behavior follows the staged-write protocol: stage, preview, single-use commit or cancel
- [ ] New or changed scopes, permissions, daemon binds, or security checks are described
- [ ] Backward-incompatible tool or schema changes include migration notes

## Checklist

- [ ] The branch contains one focused change and uses a descriptive name such as `feat/<topic>`, `fix/<topic>`, `docs/<topic>`, or `chore/<topic>`
- [ ] The PR title uses a conventional prefix such as `feat:`, `fix:`, `docs:`, or `chore:`
- [ ] Every review comment is answered or fixed
- [ ] The README or relevant documentation is updated when behavior or setup changes
- [ ] The final diff contains only intended files
