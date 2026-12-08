# Security

Outpost is a one-person tool: it rents a Hetzner server when Autumn's Minecraft server is wanted and deletes it
when it is not. It holds the keys that can spend money and edit DNS, so a problem here is worth reporting
privately.

## Reporting

**Do not open a public issue for a vulnerability.** This repository is public. Report privately through
GitHub's [private vulnerability reporting](../../security/advisories/new), which goes only to the maintainer.

Say what you did, what happened, what you expected, and the smallest input that reproduces it. If the report
involves a token or a world, do not paste it: describe its shape and say that you have one.

There is no bounty. A clear report is thanks enough.

## The model, in one paragraph

There are no accounts. The daemon listens on `127.0.0.1:8896` and `tailscale serve` is the only way in, so
"can reach the port" is the authorisation story; `OUTPOST_TOKEN` is an optional bearer token for machine
callers on a shared tailnet. State-changing requests from a browser are refused when `Sec-Fetch-Site` or
`Origin` says they came from another site. The only port open to the internet is the Minecraft port (25565) on
the rented VPS, and that VPS exists only while someone is playing.

The worst assets are the Hetzner token (it can rent servers) and the Cloudflare token (it can edit one DNS
zone). They live in `.env` on the box (mode 0600), never in the repo, a log, an error body or an API response.

## What is a vulnerability here

- Any request that spends money, starts or stops a server, or edits DNS without passing the checks above.
- A token, key or auth key appearing in a log, response, error, fixture or commit.
- Deleting a world that was not backed up (`ERROR` state exists to prevent this).
- Reaching the daemon from outside loopback, or the VPS on any port but 25565.
- Anything a malicious modpack, world archive or pack manifest can do to the box that the daemon did not intend.

## What is not

- "No authentication": the tailnet is the boundary, by design.
- Anything that needs the attacker to already be on the tailnet and running code on Autumn's devices.
- Minecraft server bugs and mod vulnerabilities; report those upstream.

## Supported versions

Outpost is deployed from `main` as a digest-pinned image. Only the current `main` is supported.
