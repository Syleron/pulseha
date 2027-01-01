# The newer change to a group, an address or an assignment wins, whichever config it is in

**Status: accepted, built, verified on real daemons with a Docker rig (2027-01-01). First for assignments
only (END-3918, verified on two lab nodes as well), then for groups and their addresses (END-2747).**

A node takes over another's config whole, and the higher version wins (`configStamp`). Two nodes that
change the config at the same moment give their changes the same version, so one of them wins
everywhere and the change in the other is gone, after its caller was told that it was made.

An operator works on one node, but `lb_api` does not. Repairing a pair, it assigns each group on both nodes
at once, and the two assignments are both needed. The node that lost the tie had no interface for the group,
and its addresses stayed down when it became Active (END-3918, TEST-PLAN #146). And it applies a change of
a floating IP on every node that it is pushed to, where each works out its own commands from the groups it
sees (END-2747, TEST-PLAN #150).

## The rule

**The config says when each group, each floating IP and each assignment was last changed**: the config
version the change was published in, and the node it was made on.

```json
"recent_changes": {"since": 41, "changes": [
  {"group": "web", "present": true, "version": 50, "origin": "<id>"},
  {"address": "10.0.0.7/24", "group": "web", "present": true, "version": 51, "origin": "<id>"},
  {"node": "<id>", "interface": "eth0", "group": "web", "present": true, "version": 52, "origin": "<id>"}]}
```

- **A node that takes over a config compares it with its own, change by change.** The higher
  version is the newer change, and at the same version the higher origin, as for configs.
- **What it holds and the sender had not heard of is made again on top**, and published as the next
  version. It is the same as for who is a member (ADR-0009).
- **Taking something away is a change like any other**, and is listed too. Otherwise nobody could tell
  what was taken away from what the sender has not heard of.
- **`since` answers for what is not listed**: it is as the config has it, at least as of that version.
  A config from a build without the list is one whose list starts at its own version.

## Details that are easy to undo

- **An address is listed once, with the group it is in**, and not once for each group. It is never in two
  groups, and two nodes that add it to different ones at the same moment have to end up with the same one.
- **Groups are made again before what is in them**, whatever the versions say. A group and what it needs
  can have been made on different nodes.
- **Deleting a group lists its addresses and its assignments as well.** Created again at the same moment as
  another node changes it, the group would otherwise come back with its old addresses, from that node's config.
- **Every config that is published brings the list up to date** (`recordOtherChanges`). Removing a node takes
  assignments away without naming them, and so can an edit of the file. Without that, a node that was away
  could put the assignment back once the node exists again.
- **That also starts the list.** A config sent without one passes for an older build's, and its version
  would then outrank every change made at the same time.
- **Only a change that made a difference is published again.** Two nodes can hold lists that differ and
  the same groups. The newest entry always wins, so that settles itself with the next change.
- **What was added or assigned to a group that is gone is dropped**, not kept for when it returns. The same
  for a node.
- **An address can so leave the config while it is up**: added on one node while another deletes the group.
  Nothing released it first, and no enforce pass looks at it any more. The node that holds it takes it down
  5s later, in both modes (`releaseRemoved`), or 30s later if it was told to bring the address up and never
  had a config with it, which could still be on its way.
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
- **Merge both configs.** Absence would then never mean removed.
- **Let one node make every change to the config.** Then there are no two at the same moment. But a node that
  cannot reach that one could not be configured, and every build would have to forward its commands.

## Consequences

- **A daemon that restarts before its change is out still has it**, because the list is saved with the config.
- **Of two changes at the same moment that contradict each other, one is undone**, although both callers were
  told it was made: opposite changes, one address added to two groups, an address added to a group that is
  deleted. All nodes agree on which. A group that is deleted stays deleted, whichever config wins.
- **Only groups, their addresses and their assignments are covered.** Two nodes that change other settings at
  the same moment, such as the mode or a node's capacity, can still lose one of the two changes.
- **A group assigned to two interfaces of a node at the same moment stays on both**, as it does when the
  two commands come one after the other.
- **Mixed versions.** When two changes collide, the build of the node that loses the tie decides. A later
  config from an older build wins as a whole, as before. A change is only safe once every node is upgraded.
