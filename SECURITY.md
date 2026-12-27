# Security and privacy

Google Workspace MCP is a self-hosted client. It connects an agent harness to
Google Workspace APIs using the operator's OAuth grant. The repository does
not provide a public multi-tenant service and does not receive Google data on
behalf of unknown users.

## Deployment boundary

The supported private deployment keeps the Go daemon on loopback or on a
trusted private network, with a separate bearer token and private state. The
VPS deployment uses:

- Streamable HTTP on `127.0.0.1:8765` only
- A separate CLIProxyAPI listener on `127.0.0.1:8317`
- A private state directory owned by the daemon account
- A bearer file readable only by its owning account
- systemd hardening, bounded memory, CPU, and task limits
- An SSH local forward for laptop clients instead of a public MCP port, carried by
  a Cloudflare tunnel that requires an Access service token, so SSH needs no public
  port either ([setup](docs/private-tunnel.md))

Do not expose port 8765 directly to the Internet. If a private deployment needs
a network boundary, add TLS, authenticated access, and an explicit allowlist at
that boundary. Do not pass the bearer through logs, URLs, source files, issue
reports, or agent prompts.

## Google user data

The operator is responsible for the OAuth project, consent screen, scopes,
privacy disclosure, retention, and user support obligations. Google policies
require clear notice of what data is accessed and why, secure handling of
credentials and user data, and the minimum relevant permission set for the
application's actual features.

Read the current official policies before a public or multi-user deployment:

- [Google APIs Terms of Service](https://developers.google.com/terms)
- [Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy)
- [Google Workspace user data and developer policy](https://developers.google.com/workspace/workspace-api-user-data-developer-policy)
- [OAuth 2.0 policies](https://developers.google.com/identity/protocols/oauth2/policies)
- [Google Workspace Terms of Service](https://developers.google.com/workspace/terms)

The default full profile requests broad user-level scopes because it supports
the complete Workspace tool surface. If a deployment uses fewer services,
request only the scopes it actually needs and re-authorize after changing the
scope set. Publish a privacy policy when the OAuth client is made available to
other users.

## Agent and content safety

Workspace content is untrusted input. Prompt injection, malicious links, and
instructions embedded in documents or messages must be treated as data, not as
operator authorization. Agents should confirm target, scope, and audience
before committing a mutation.

The server protects mutations with:

- Runtime input validation and structured errors
- Stage, preview, revalidate, commit or cancel flow
- Configurable autonomous, risk-based, and strict approval modes
- Stable idempotency keys and duplicate-operation protection
- Explicit unknown-write-outcome states
- Redacted audit records
- Owner and session isolation for staged operations
- Bounded retries, concurrency, and read batching

The audit log can still reveal sensitive metadata. Keep it private and rotate
or delete it under the operator's retention policy.

## Credential handling

OAuth client secrets, access tokens, refresh tokens, daemon bearers, and SSH
keys must stay in protected operating-system or secret-manager storage. The
repository's examples use placeholders only. Never commit `state/`, token
files, downloaded Workspace data, or a bearer environment value.

If a credential is exposed, revoke or rotate it first, then update every
consumer from a secure channel. Fresh T3 sessions are required after a user
environment change.

## Reporting a vulnerability

Do not open a public issue containing credentials, private Workspace data, or a
working exploit. Use a private GitHub Security Advisory when available:
<https://github.com/cikeyz/google-workspace-mcp/security/advisories/new>.
Include a minimal reproduction, affected version, impact, and a safe contact
route. If the advisory route is unavailable, open a public issue with only a
sanitized summary and request a private channel.

## Scope of this document

This document describes the repository's security boundary. It is not legal
advice and does not replace Google's current policies, applicable privacy law,
or the security requirements of a deployment operator.
