# Milestone: <Title>

> Self-contained brief for a fresh session. Point a new session at this
> milestone (`forgejo-cli milestone show "<title>"` +
> `forgejo-cli issue list --milestone "<title>"`) and it should have everything
> needed to execute without extra backstory.

## Goal

<!-- 2-4 sentences: what ships when this milestone closes and why it matters. -->

## Non-goals / Out of scope

<!-- Explicit boundaries so work does not creep into adjacent areas. -->
- ...

## Sources of truth & context

<!-- Paths in the repo (spec, architecture, contract, design docs) and proposal/wiki links. -->
- **Spec / Design:** `<path>`
- **Proposal / Decision:** `<wiki page or #N>`

## Settled decisions & constraints

<!-- Architectural choices, invariants, compatibility rules, or trade-offs already locked in.
     Reopening one requires going back to the owner/proposal, not improvising inside a unit. -->
- ...

## Branch & landing strategy

- **Branch:** `<milestone-branch>` (one branch per milestone, cut from `main`)
- **Commits:** one verified commit per unit on the milestone branch (`Closes #N`)
- **Landing:** fast-forward `main` (`git merge --ff-only <milestone-branch>`) when all units and milestone gates pass; no PRs; push after fast-forwarding

## Units (sub-tasks & execution order)

<!-- Ordered list of unit issues in this milestone with blocking dependencies.
     Create the milestone first, create each unit issue under `--milestone "<title>"`,
     wire dependencies via `forgejo-cli dep add`, then update this list with real `#N` numbers. -->
1. `#N` — `<unit title>` (blocks `#M`, `#K`)
2. `#M` — `<unit title>` (depends on `#N`)
3. `#K` — `<unit title>` (depends on `#N`)

## Verification gates (milestone done when)

<!-- Exact commands and checks required before closing the milestone. -->
- [ ] `<fast/full gate command>`
- [ ] `<integration / E2E / benchmark / manual check>`
- [ ] All unit issues above are closed with `status/done`
- [ ] Docs / specs updated to match shipped behavior
