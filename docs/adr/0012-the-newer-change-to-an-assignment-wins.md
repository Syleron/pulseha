# The newer change to an assignment wins, whichever config it is in

**Status: accepted, built, verified on real daemons with a Docker rig and on two lab nodes
(2027-01-01).**

A node takes over another's config whole, and the higher version wins (`configStamp`). Two nodes that
change the config at the same moment give their changes the same version, so one of them wins
everywhere and the change in the other is gone, after its caller was told that it was made.

For most commands that is rare, because an operator works on one node. Repairing a pair is not:
`lb_api` assigns each group on both nodes at once, and the two assignments are both needed. The node
that lost the tie had no interface for the group, and its addresses stayed down when it became Active
(END-3918, TEST-PLAN #146).

## The rule

**The config says when each assignment was last changed**: the config version the change was published
in, and the node it was made on.

```json
"assignment_changes": {"since": 41, "changes": [
  {"node": "<id>", "interface": "eth0", "group": "web", "assigned": true, "version": 52, "origin": "<id>"}]}
```

- **A node that takes over a config compares it with its own, assignment by assignment.** The higher
  version is the newer change, and at the same version the higher origin, as for configs.
- **What it holds and the sender had not heard of is made again on top**, and published as the next
  version. It is the same as for who is a member (ADR-0009).
- **An unassignment is a change like an assignment**, and is listed too. Otherwise nobody could tell an
  assignment that was taken away from one the sender has not heard of.
- **`since` answers for what is not listed**: it is as the config has it, at least as of that version.
  A config from a build without the list is one whose list starts at its own version.

## Details that are easy to undo

- **Every config that is published brings the list up to date** (`recordOtherAssignments`). Deleting a
  group and removing a node take assignments away without naming them, and so does an edit of the file.
  Without that, a node that was away could put the assignment back once the group or the node exists again.
- **That also starts the list.** A config sent without one passes for an older build's, and its version
  would then outrank every change made at the same time.
- **Only a change that made a difference is published again.** Two nodes can hold lists that differ and
  the same assignments. The newest entry always wins, so that settles itself with the next change.
- **An assignment whose group or node is gone is dropped**, not kept for when it returns.
- **The list is not part of the config's fingerprint**, like `removed_nodes`, and for the same reason.
- **It holds 1000 changes.** `since` then moves up to the newest one that was dropped. A node
  that made one of those and never got it out loses it.

## Considered options

- **Remember the changes made here, in memory, until every peer has them.** Built first, and given up in
  review. A node cannot tell what its peers have: one that *pulls* a config never answers for it, and a
  config that has the change says nothing about the next one. So an old unassign undid a newer assign,
  two opposite changes went on undoing each other for ever, and with three nodes an assignment could
  still be lost.
- **A count for each assignment**, as in ADR-0009. It needs no clock. But an older build drops the counts,
  and a node upgraded later starts again from nothing, so its next change would lose to an old one. The
  config version survives the upgrade.
- **Merge the assignments of both configs.** Absence would then never mean unassigned.

## Consequences

- **A daemon that restarts before its change is out still has it**, because the list is saved with the config.
- **Of two opposite changes at the same moment, one is undone**, although both callers were told it was
  made. All nodes agree on which.
- **Only assignments are covered.** Two nodes that create or delete groups, or change a group's addresses,
  at the same moment can still lose one of the two changes (END-2747).
- **A group assigned to two interfaces of a node at the same moment stays on both**, as it does when the
  two commands come one after the other.
- **Mixed versions.** When two changes collide, the build of the node that loses the tie decides. A later
  config from an older build wins as a whole, as before. A change is only safe once every node is upgraded.
