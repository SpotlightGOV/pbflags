# Agent / contributor notes (pbflags)

<!-- BEGIN BEADS INTEGRATION v:1 profile:minimal hash:ca08a54f -->
## Beads Issue Tracker

This project uses **bd (beads)** for issue tracking. Run `bd prime` to see full workflow context and commands.

### Quick Reference

```bash
bd ready              # Find available work
bd show <id>          # View issue details
bd update <id> --claim  # Claim work
bd close <id>         # Complete work
```

### Rules

- Use `bd` for ALL task tracking — do NOT use TodoWrite, TaskCreate, or markdown TODO lists
- Run `bd prime` for detailed command reference and session close protocol
- Use `bd remember` for persistent knowledge — do NOT use MEMORY.md files

## Session Completion

**When ending a work session**, you MUST complete ALL steps below. Work is NOT complete until `git push` succeeds.

**MANDATORY WORKFLOW:**

1. **File issues for remaining work** - Create issues for anything that needs follow-up
2. **Run quality gates** (if code changed) - Tests, linters, builds
3. **Update issue status** - Close finished work, update in-progress items
4. **PUSH TO REMOTE** - This is MANDATORY:
   ```bash
   git pull --rebase
   bd dolt push
   git push
   git status  # MUST show "up to date with origin"
   ```
5. **Clean up** - Clear stashes, prune remote branches
6. **Verify** - All changes committed AND pushed
7. **Hand off** - Provide context for next session

**CRITICAL RULES:**
- Work is NOT complete until `git push` succeeds
- NEVER stop before pushing - that leaves work stranded locally
- NEVER say "ready to push when you are" - YOU must push
- If push fails, resolve and retry until it succeeds
<!-- END BEADS INTEGRATION -->

### Beads setup and sync

Issue data is not in this repository: `.beads/` is ignored. It lives in a
standalone embedded beads database (prefix `pb`) that syncs through a private
Google Cloud Storage folder, `gs://turnbull-internal-dolt/pbflags`.
It needs a Google login with access to that bucket
(`gcloud auth application-default login`).

- The version of `bd` to use is in `.beads-version`. On a Linux machine without
  it, such as a Claude cloud session, run `scripts/install-beads.sh` first.
- In a fresh clone, connect to the existing data instead of starting an empty
  database:

  ```bash
  bd init --prefix pb --stealth \
    --remote gs://turnbull-internal-dolt/pbflags
  ```

  Do not run a bare `bd init`.
- A Claude cloud session has no Google login of its own: a proxy adds it, in
  environments set up with the key. There, put
  `STORAGE_EMULATOR_HOST=https://storage.googleapis.com` in front of every `bd`
  command, `bd init` included. Do not `export` it: Terraform reads it too.
- A copy made before January 2, 2027 may still sync through GitHub or the old
  `spotlightgov-internal-dolt-backup` bucket. If `bd dolt remote list`
  does not show the bucket, run `bd dolt remote remove origin` and
  `bd dolt remote add origin gs://turnbull-internal-dolt/pbflags`.
- Run `bd sync` at the start of a session and after claiming or closing
  issues. If it exits 2 (a conflict it will not settle), stop and ask instead
  of forcing it.
- Do not run `bd migrate` or upgrade `bd` on your own. Migrations are one-way
  and every machine has to move together.

## Documentation

`docs/` contains as-built documentation and release notes. `research/` contains design research and explorations.

Key references for contributors:

- [docs/contributing.md](docs/contributing.md) — Dev setup, testing, releasing, migration rules
- [docs/deployment.md](docs/deployment.md) — Service topology and configuration
- [docs/philosophy.md](docs/philosophy.md) — Design principles, layers, evaluation precedence
- [docs/agent-setup.md](docs/agent-setup.md) — Consumer integration guide for AI agents; use this when wiring pbflags into another repo rather than changing pbflags itself

## Quick reference

Runtime services: `pbflags-admin`, `pbflags-evaluator`, `pbflags-sync`. Build tools: `protoc-gen-pbflags`. The unified CLI (`pb`) provides all developer commands: `pb sync`, `pb validate`, `pb format`, `pb lint`, `pb flag`, `pb launch`, `pb audit`, `pb auth`. See [docs/deployment.md](docs/deployment.md) for details.

Go dev tools need no separate install step. lefthook, staticcheck, goimports and benchstat are `tool` dependencies in `tools/go.mod`, a separate module, so their Go version and dependencies don't reach people who import pbflags. Run them from the repo root with `go tool -modfile=tools/go.mod <name>`, and add new tools there. The Playwright CLI and `protoc-gen-connect-go` stay in the root `go.mod`, because the code imports the same modules and the versions have to match; run them with `go tool playwright` and `go tool protoc-gen-connect-go` (`buf generate` does the latter).

## Environment setup

After cloning, install the pre-commit hooks:

```bash
make setup
```

Run it again in clones set up before the tools moved to `tools/go.mod`: their installed hook can't find lefthook there and may skip the checks.

This registers [lefthook](https://github.com/evilmartians/lefthook) git hooks that auto-format and lint on every commit. The hooks run:

1. **Formatters** (auto-fix, re-staged): `goimports`, `buf format`, Spotless/google-java-format
2. **Linters** (check-only): `go vet`, `staticcheck`, `buf lint`, `go mod tidy` drift check (root and `tools/`)

You can also run these manually:

```bash
make fmt    # auto-format all Go, proto, and Java source
make lint   # run all linters
```

Skip hooks for a one-off commit with `git commit --no-verify`.

## Tests

Tests use testcontainers to start PostgreSQL automatically (requires Docker). Run the full suite with:

```bash
go test -count=1 ./...
```

Each test creates its own uniquely-named feature and flags via `testdb.CreateTestFeature`, enabling full parallel execution across packages and within each package.

E2E browser tests (Playwright, gated behind `e2e` build tag):

```bash
go tool playwright install --with-deps   # one-time browser install
make test-e2e                             # run headless
HEADED=1 make test-e2e                    # visible browser with slowdown
```

On failure, Playwright traces are saved to `internal/e2e/testdata/traces/` — open with `npx playwright show-trace <file>.zip`.

## Admin web UI routes

Go 1.22+ `http.ServeMux` panics if a `{name...}` wildcard is not the last segment. The admin UI uses flag IDs containing `/`, so wildcards are placed last:

- `POST /api/flags/state/{flagID...}` — kill/unkill a flag
- `POST /api/launches/kill/{launchID}` — kill a launch (reversible emergency disable)
- `POST /api/launches/unkill/{launchID}` — unkill a launch
- `POST /api/launches/ramp/{launchID}` — update launch ramp percentage
- `POST /api/launches/status/{launchID}` — update launch lifecycle status

## Database migrations

Migrations in `db/migrations/` must be backwards-compatible with the previous release. See [docs/contributing.md](docs/contributing.md) for rules.
