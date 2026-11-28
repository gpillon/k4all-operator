// Package readiness says what each node's drain and reboot would do: which
// pods would block the drain, which workloads would be down for the reboot
// or longer, and what is only worth knowing. It is the only part of the
// operator that reads pods, budgets, volumes and VMs for that purpose, and it
// writes nothing.
//
// Go computes the facts (budget arithmetic, node-bound volumes, placement
// through the scheduler's filters, VM migratability, Ceph health) and the
// built-in findings. Rules written in CEL, embedded in the binary
// (rules/*.yaml), turn facts into more findings, and may supersede a
// built-in one for the same pod. The format of a rule file is described in
// rules.go.
//
// The entry point is pure: Evaluate takes a Snapshot of objects, a RuleSet
// and Options, and returns a Result, whose Report is the ClusterUpgrade's
// status.readiness. Collect fills a Snapshot from the API; it only reads.
// Dry-run evictions are an input (Snapshot.DryRuns): the drain sends them.
//
// Nodes are checked in upgrade order, and after each node the pods its drain
// moves are placed where the scheduler's filters send them, or stay Pending
// until the node is back: later nodes see what earlier drains pushed onto
// them. The first node's view is exact; the whole upgrade's is an estimate.
package readiness
