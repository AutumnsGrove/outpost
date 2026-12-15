# Testing

Outpost rents real servers that bill by the hour, so no test may reach Hetzner, Cloudflare, R2, Tailscale or a
real Minecraft server. Everything outside the process is behind an interface and replaced by a fake.

## Running

```bash
make web                 # the binary embeds web/build; a cold clone needs it before go build or go test
go vet ./...
go test -race ./...      # what CI runs
```

## Principles

1. **Test first.** Write the test, watch it fail for the right reason, then write the least code that passes it.
2. **Every bug gets a regression test, and it has to be seen failing without the fix.** Revert the fix, confirm
   red, restore it.
3. **The state machine is tested through `Tick`.** Transitions have one door, so tests go through it and assert
   on the resulting state and on what the fakes were asked to do.
4. **Time and the outside world are injected.** No sleeping, no wall clock, no network beyond `httptest`.
5. **A test that never changes state, box or phase cannot see state that leaks across them.** The recent
   orchestrator bugs were all of that kind, so give tests more than one box and more than one phase.

## The three routes

Every boundary gets all three, as named rows or subtests so a missing one is visible in review.

| Route | Meaning | Example here |
|---|---|---|
| Happy | Expected input, expected success | A start request on an `OFFLINE` box provisions a VPS |
| Bad | Input that is wrong or hostile | A request from another site, a stale form token, a malformed pack manifest |
| Sad | The world misbehaves while the input is fine | The world save fails, RCON stops answering, Hetzner returns a 5xx |

A sad route is sticky: assert the behaviour on the second and third call too, because an outage that clears on
retry hides retry bugs.

## Layers

| Layer | Where | Covers |
|---|---|---|
| Orchestrator | `internal/orchestrator`, with `fakeServers`, `fakeDNS`, `fakeAssets`, `fakeRemote` | Every transition, idle timing, the `ERROR` hold, scheduled start |
| HTTP | `internal/api`, `httptest` over the real handler with a temp SQLite | Auth, the cross-site guard, the `/api/status` contract, `/healthz`, packs |
| Packs and publishing | `internal/pack`, `internal/publish`, `internal/world`, `internal/trash` | Manifest parsing, resolving, publish guards, world archives |
| Store | `internal/store`, a temp database file | Migrations and queries |
| CLI | `cmd/outpost` | Command wiring, the self-health probe |
| Shell | `deploy/watcher` scripts | `bash -n` on install and update; the watcher is exercised on the box |
| Frontend | `web`, built twice by CI | The build is deterministic. Component tests are not set up yet |
| Icons and manifest | `web/icons_test.go`, reading `web/static` and `design/icon` | Every manifest icon exists at its size, `any` and `maskable` apart, the opaque touch icon is linked, the two masters differ only in framing |

## Not tested here

- Live Hetzner, Cloudflare, R2 and Tailscale. They are the operator's check on the real box, never CI.
- Fuzzing. Parsers (pack manifests, cloud-init, config) are the first candidates when it is added.

## Definition of done

The three routes pass for the boundary you touched, `go test -race ./...` is green, and a bug fix has a test that
failed before it.
