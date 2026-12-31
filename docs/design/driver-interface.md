# Driver interface of the transaction engine

Status: Draft for discussion · Tracks issue #60 · Part of #64

## Summary

The transaction engine (`internal/switchlet/txn`) should reach the switch only through a driver with `Snapshot`, `Diff`, `Apply`, `Verify`, `Persist`, `Restore` and `Observe`. Three of the seven exist as `txn.Group`. This document proposes how the other four join, in steps that can be merged one by one. Nothing of the proposal is built. The `SwitchProfile` kind is not covered.

The main point: **leave `txn.Group` as it is and put the four new methods into a second interface.** The rollback watchdog needs only the first, and it must not depend on code that writes a generation.

## What exists today

As of `main` at `77dfe70c` (December 30, 2026).

| Method | Today |
| --- | --- |
| `Snapshot`, `Persist`, `Restore`, `Deadline` | `txn.Group`. There are four groups: network and breakout (`internal/switchlet/sonic`), management and system (`internal/switchlet/host`) |
| `Apply`, `Verify` | Two functions in `txn.Plan`. `switchConfigPlan` and `breakoutPlan` in `internal/switchlet/server` build them for a whole generation, not for each group |
| `Diff` | No single one. `ChangedPortBreakouts` compares the breakouts, `entriesNotInPlace` reads entries back, and each `ensure` compares again under its locks before it writes |
| `Observe` | No single one. `observeBaseline` reads the state before an apply, and VLAN members, facts, claims and MLAG each have a reader of their own |

The engine imports only the standard library, also through its dependencies, and `TestEngineDependsOnNoSwitchPackage` keeps it so. Its tests run on an in-memory driver, `memGroup`, and the suite for drivers (`txntest`) tests itself on another. They are the `fake` driver of this issue as far as the present interface goes. One shared package cannot replace `memGroup`: the engine's tests are in package `txn`, and a package that imports `txn` cannot be imported there.

## Proposal

```go
// Driver writes and reads one table group. The switchlet needs it; the
// rollback watchdog needs only Group.
type Driver interface {
	Group
	// Observe reads the state of items. It writes nothing.
	Observe(ctx context.Context, items []Item) (Observation, error)
	// Diff lists what Apply would change, and what it would refuse and why.
	// It writes nothing.
	Diff(ctx context.Context, items []Item) (Diff, error)
	// Apply writes items, in order. It must not save.
	Apply(ctx context.Context, items []Item) ([]Result, error)
	// Verify checks items against the switch. before is what Observe
	// returned ahead of Apply, to excuse what was broken already.
	Verify(ctx context.Context, items []Item, before Observation) ([]Result, error)
}
```

- `Item` is a source, a kind, an owner and the specification as bytes. The engine passes it on without reading it. The types are the engine's own: `internal/switchlet/types` and `switchletpb` would bring the API packages into it.
- `Result` carries what the status needs for each entry today: attempted, code, reason and message. An error must keep wrapping `txn.ErrNotReady`, because that decides whether a generation is latched.
- **A `Diff` is a report, not a permission.** The switch can change between `Diff` and `Apply`. `Apply` checks again under its locks and writes on the condition of what it checked, as today.

Four things do not fit a call for each group, and stay above the drivers:

- *The health of the core daemons.* It is compared before and after the whole generation.
- *Dropped claims.* They are deleted before the first entry is written, so that their fields are free.
- *A generation with a breakout.* It may change nothing else, which takes a `Diff` of every group.
- *The staging of BGP peers.* The peers belong to the network group, but before they are enabled the rest of the generation is verified, management and system entries included.

## Steps

Each step is a pull request of its own. Steps 1 to 4 do not change what the switchlet does.

| Step | Change | Risk |
| --- | --- | --- |
| 1. `Verify` and the baseline | Move `observeBaseline` and `verifyGeneration` behind an interface in `internal/switchlet/server`, with one implementation | Low: read-only. An excuse that gets lost rolls back good generations; one too many confirms a broken one |
| 2. `Apply` | Move the dispatch, the peer staging and the deletion of dropped claims behind the same interface | High: this is the write path. The order of the entries, the ownership refusals and `ErrNotReady` must stay exactly the same. Move code only; no change of a check in the same pull request |
| 3. Into the engine | Define `Driver` and `Item` in `txn`, let `Plan` carry items for each group instead of functions, and extend `memGroup` and `txntest` | Medium: the engine starts to call the drivers in group order. Today one function writes all groups |
| 4. `Diff`, for reports only | Implement it for each group and log it. A test compares it with what `Apply` then writes | Low: read-only, but it takes time out of the deadline if it runs inside the transaction. Run it before the snapshot |
| 5. `Diff` in the journal | Record the intent, as the target architecture describes | High, see below |
| 6. `Observe` for the status | Move the readers of `status.vlans`, facts and claims behind `Observe`, one at a time | Low: read-only |

**Step 5 needs the watchdog upgrade (#168) first.** The journal is read strictly: an unknown field is an error. A switchlet that writes a new field makes an older watchdog fail on the journal, so nothing outside the switchlet would roll back that transaction. The order is: a watchdog that reads the new format on every switch, then a switchlet that writes it.

Steps 1 and 2 touch files that open work also changes. They start when that is merged.

## How the safety properties are kept

1. *No foreign configuration is lost.* The compare-and-swap scripts and the ownership checks stay in the drivers and still run at the write. No step lets a driver rely on an earlier `Diff`.
2. *No unconfirmed change is saved.* Only `Persist` saves, and only the engine calls it. `txntest` checks it for each driver, `TestCrashAtEveryPoint` for the engine.
3. *A rollback always finishes, or stops with a clear report.* `Group`, the snapshot formats and, until step 5, the journal do not change. So an older watchdog still restores what a newer switchlet wrote.

## Open questions

1. One interface or two? This document proposes two, for the reason in the summary.
2. May an empty `Diff` skip the transaction? It would save a commit-confirm window, but the generation would then be reported as applied without the write to the API that proves the path. The proposal is no.
3. Is the `Diff` shown in `SwitchConfig.status`, or only logged? Showing it is an API change and needs an issue of its own.
4. Does "The e2e suite passes on `sonic-community`" in #60 need step 3, or is it met by the lab? The switchlet already reports `sonic-community` as its driver, but no type of that name exists.
