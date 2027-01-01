---
name: "Unit"
about: "One verified commit or small deliverable unit of work"
labels:
  - "status/ready"
---

## Delivers

<!-- Concrete outcome and scope for this unit. Name explicit non-goals if easily confused. -->

## Context & files

- **Milestone:** <!-- e.g. M4 — <title>, or standalone -->
- **Docs / Spec:** <!-- repo paths or proposal/wiki link -->
- **Key files:** <!-- paths and symbols expected to change -->

## Design & constraints

<!-- Settled choices, invariants, or interfaces this unit must respect. -->

## Dependencies

<!-- List blocking issues (mirror with `forgejo-cli dep add`), or write `None`. -->
- None

## Verification / Gates

<!-- Exact commands to run and observable behavior to verify before closing. -->
- [ ] `<gate command>`

## Done when

- [ ] Implementation matches scope and respects constraints above
- [ ] Verification gates pass
- [ ] Docs/tests updated where behavior changed
