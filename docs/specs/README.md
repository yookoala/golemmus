# TLA+ Specifications

Formal specifications of important golemmus invariants. One module per
subject; keep them model-checkable with TLC.

Each spec is a pair of files with the same basename: `<Name>.tla` +
`<Name>.cfg`. Run `make test-specs` from the repository root (or
`bash scripts/test-specs.sh`) to model-check every complete pair;
incomplete pairs fail so nothing is silently skipped.

## Index

| Spec | Subject | Related docs |
| --- | --- | --- |
| `QueueStateMachine.tla` | Instruction queue state machine (states, transitions, scheduler rules) | `docs/decisions/012-queue-state-machine.md`, `docs/plans/2026-12-16.001-queue-design-and-plan.md` (in the parent repository) |

## Running TLC locally

`make test-specs` downloads the toolchain (tla2tools.jar and
CommunityModules) into the gitignored `temp/tla2tools/` on first run.
To run TLC manually:

```sh
java -cp "temp/tla2tools/tla2tools.jar:temp/tla2tools/CommunityModules.jar:temp/tla2tools/CommunityModules-deps.jar" \
    tlc2.TLC -config QueueStateMachine.cfg QueueStateMachine.tla
```

Expected result for the current spec: TLC exhaustively explores the state
space and reports **"No error has been found"** for `Invariant`
(`TypeOK /\ OneDoing /\ CapHolds`).

## Spec maintenance rules

- The module name in a `.tla` file must match its filename, and the
  `.cfg` must share the same basename as the spec pair.
- `EXTENDS Naturals` (not `Nat`) and ASCII comparison operators (`<=`,
  `>=`, `<`) are what the bundled SANY accepts; avoid `\ge`-style named
  operators.
- If the invariant theorem ever fails, fix the Go implementation to match
  the spec — do not relax the spec.
- Keep configs small: two items and `MaxAutoAttempts = 2` is enough to
  explore every transition and the auto-advance cap.

## Candidate future specs

- Turn-end hook scheduling: interaction of reply-reset, branch-out and
  auto-advance with concurrent user input (the user-input-supremacy rule).
- Rewind + queue interaction: demotion rules against the timeline.