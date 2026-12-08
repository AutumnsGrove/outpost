# Standards

What is true of the code today and what a change has to keep true. The reasons for the bigger choices are in
[`PLAN.md`](../PLAN.md); this file is the short list a change is checked against. Where a rule is not yet
enforced by a tool, it says so.

## Code

- Go, version pinned in `go.mod`. Pure Go: `CGO_ENABLED=0`, SQLite through `modernc.org/sqlite`.
- Standard library first (`net/http` pattern mux, `log/slog`, `database/sql`, `embed`). Direct dependencies are
  listed in `go.mod`; adding one needs a reason in the pull request. A `STACK.md` starts when there are more than
  about ten.
- `cmd/outpost` is the CLI and wiring; logic lives in `internal/`. The orchestrator owns every state transition,
  and every transition happens inside `Tick`.
- Wrap errors with `%w`. Log or return an error, not both.
- Context first on anything that touches the network, with a deadline.
- Module path is `github.com/autumnsgrove/outpost`. Imports are three groups: standard library, third party, this
  module.
- Enforced today: `gofmt`, `go vet`, `go test -race` (all in CI). Not enforced yet: a linter beyond vet, fuzzing.

## Safety rules

These come from `PLAN.md` and `AGENT.md`.

- Never delete a world that could not be backed up: a failed save leaves the VPS running and the state in `ERROR`.
- Secrets come from the environment. They never reach config files, logs, errors or responses.

## HTTP

- `GET /healthz` returns exactly `{"status":"ok","version":"..."}`, needs no token and touches nothing.
- `GET /api/status` is a contract Meridian's tile reads. Its fields are fixed; new data goes in `/api/overview`.
- An unknown `/api/` path is a JSON 404, never the page.

## Git

- Commit as `Autumn Brown <autumn@grove.place>`, Conventional Commits, lowercase type and scope, subject under 50
  characters.
- One branch per piece of work, cut from `main`, one pull request. Autumn merges in the GitHub UI.
- Never commit secrets, `.env`, or build output (`web/build`, the binaries at the repo root).

## Definition of done

1. `go build ./...`, `go vet ./...` and `go test -race ./...` pass (build the frontend first: `make web`).
2. The change has a test that failed without it. See [`TESTING.md`](TESTING.md).
3. `PLAN.md` records any decision that changed the shape of the system, in the same commit.
4. The docs a reader would trust (`README.md`, this directory) still say what the code does.
