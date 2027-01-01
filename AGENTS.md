# AGENTS.md

## What this is

holocron is one static Go binary that gives AI agents web search and page fetch
over a small HTTP JSON contract. It searches through an API (Parallel or Brave)
or its own SearXNG, as chosen on its dashboard. It runs on a trusted LAN or
tailnet, on a small Linux VM of its own, and is never exposed publicly.

## Sources of truth

| Document | Owns |
| --- | --- |
| [SPEC.md](SPEC.md) | Behaviour, the `/v1/` contract (§ 3), providers, the address guard (§ 6), extraction, deployment, build and releases (§ 11). Read the section your change is about first. |
| [README.md](README.md) | How to use, deploy and monitor it. |

A change in behaviour, a flag, a limit or a dependency changes SPEC.md in
the same commit, and the README where a user would notice.

## Commands

| Command | What it does |
| --- | --- |
| `make check` | The gate: gofmt, go vet, go mod verify, go test (offline) |
| `make build` / `make run ARGS='…'` | Build for this machine; build and serve |
| `make dist` | The static Linux binaries and `SHA256SUMS` in `dist/` |
| `make release V=X.Y.Z` | Tag, build, publish and verify a release |
| `holocron check [BASE_URL]` | The acceptance suite against a running server; with a metered provider it costs credit |

## Rules

- **The contract is the product.** A breaking change is `/v2/`; adding a
  field is not breaking.
- **The fetcher never reaches a non-public address**, whatever the URL, the DNS
  answer or a redirect says. A change to `internal/guard` or `internal/fetch`
  comes with a test of what it must refuse.
- **Failures are results**: every failure a client can meet has a code in § 3.
- **One provider answers; there is no fallback** (§ 5.5). Who is asked and
  billed is the operator's choice, never the code's.
- Provider keys are never printed, logged, put on a command line or in an error.
- Tests are offline: fakes on `httptest`, an injected resolver, dialer and
  clock.
- A new dependency needs the user's agreement and its row in SPEC.md § 11.
- **Code comments explain themselves.** Never cite a SPEC.md section in the
  code, its strings or the installed files: say the rule, not its number.
- **SPEC.md, README.md and this file describe the current version only**: no
  history, dated measurements or earlier behaviour. Git has those.
- Nothing here is specific to one deployment: examples use `example.com`,
  `home.arpa` and documentation addresses, never a real host, key or network.
- Commits follow Conventional Commits, with no `Co-Authored-By` or other
  trailers.

## Landing and releases

- `origin` is a Forgejo repository; its address is in `git config forgejo.url`,
  never in a tracked file. It takes no pull requests and there is no CI.
- Work happens on local branches (`feat/…`, `fix/…`, `docs/…`), which are not
  pushed. To land one: rebase it onto `origin/main`, pass `make check`,
  fast-forward `main` to it (`git merge --ff-only`), push `main`, delete the
  branch. No merge commits, no force pushes. Verified commits and fast-forward
  landings to `main` are pushed to `origin` normally without asking.
- A release happens only when the user says "release". If `make release` stops
  halfway, run it again on the same commit. A pushed tag never moves and a
  published file is never replaced: a mistake is fixed in the next version.

## Tracker

Use the `tracker` skill and follow
`~/.agents/skills/tracker/references/protocol.md` (server address lives in
`git config forgejo.url`, never committed). This project's choices:

- **Hosting:** forgejo (`git config forgejo.repo` at `git config forgejo.url`);
  pull requests, Actions, and the wiki are off.
- **GitHub:** none (the Go module path keeps the name).
- **Proposals:** issue.
- **Owner:** the user.
- **Extra labels:** none.
- **`area/*`:** `api`, `providers`, `fetch`, `guard`, `install`, `dashboard`,
  `build`.
- **Version command for bug reports:** `holocron version`.
- **Runners:** none (`make check` and `make release` run locally).
- **Landing:** local branch fast-forwarded into `main` and pushed to
  `origin` once checks pass. A commit may say `Closes #N`; the closed issue
  still needs `status/done`.

## Specialists

Unified roles live in `~/.agents/skills/` (Jedi tiers in `~/.agents/tiers.json`,
subagent shims in `~/.gemini/config/agents/` and `~/.pi/agent/agents/`). Base
branch: `main`.

| Role | Tier | When, in holocron | Put in the brief |
| --- | --- | --- | --- |
| `airlock` | `padawan` | Before a commit, and before landing a branch | `make check` (no leak check exists); Conventional Commit, no trailers; `SPEC.md` updated with behaviour. |
| `atlas` | `knight` | Unsure of a Go/dependency API, or mapping a package | `go env GOROOT`, `go env GOMODCACHE` (go-trafilatura, html-to-markdown), `SPEC.md` §11. |
| `sentinel` | `master` | Changes to `internal/guard`, `internal/fetch`, `internal/install`, keys, or contract; before landing risky branches | `git diff main...HEAD`; `SPEC.md` §3, §6, §5.6, §8.4, §9.1, §9.4; `AGENTS.md` § Rules. |
| `sherlock` | `master` | Stubborn failure or data race | Failing test (`go test -race -run …`), request, what was ruled out. |
| `shuri` | `knight` (high) | Scoped dashboard change | `internal/api/ui/`, `SPEC.md` §8.3, §8.4; `make run` and check `/` as proof. |
| `chronos` | `knight` | Only when speed or memory matters | `go test -bench` (no existing benchmarks/thresholds). |
| `yoda` | `grandmaster` | `/v2/` contract, guard redesign, or two failed attempts | `SPEC.md` §2, §3, §6. |

`cerebro` (`agy` ↔ `pi`) runs only when the user asks.

Order around a commit: `make check`, then `sentinel` where applicable, then
commit. To land: rebase onto `main`, run `airlock`, fast-forward `main`, and
push to `origin`.

Rules:
- Run specialist checks in an isolated subagent (`agy` `invoke_subagent` or `pi`
  `subagent` tool) at the role's tier; every brief names files, commands, base
  branch, and expected output.
- Every specialist except `shuri` is read-only; review `shuri`'s diff and verify
  reports before acting. Launch independent checks in parallel.
- Call `yoda` (default: `agy` Gemini Carbon) only on the hardest choices or
  after two failed attempts; pass its verdict on to the user.
