# Removing a node is one config change, and it names the node

**Status: accepted, built, verified on real daemons with a Docker rig and on three lab nodes (2026-12-28).**

`node remove` used to be a command to every peer in turn: delete this node, and share out what
it held. The config those peers were left with had no version of its own, the node that was
removed was never told, and each peer placed its addresses by itself (TEST-PLAN #129, #130). The
addresses came up on two nodes, a peer that had removed the node pulled the old config back from
one that had not, and the voters stopped agreeing on who they were.

## The rule

A removal is a change to the config like any other. It has one version, it is sent to every node
at once, and **the config says who was removed**:

```json
"removed_nodes": [{"id": "<id>", "change": 1}, …]
```

`change` goes up by one with every removal of that id and with every join after it: odd is removed,
even is a member again. **Who is a member follows this count, not the config's version.** Two nodes
can each make a change at the same moment, and then one of the two versions wins, whatever is in it.

- **A node missing from a config is not removed by it.** The sender may not have heard of a join
  yet, so receivers go on keeping a node that is only absent. One that is listed is dropped.
- **The removed node is sent the same config, and leaves.** It releases its addresses, forgets the
  cluster and stops its listener, as `cluster leave` does. It acts on a count above its own, so an old
  removal cannot send away a node that has joined again.
- **A node that takes over a config puts right what the sender had not heard of**, a removal or a
  join after one, and publishes that as the next version. Two removals on two nodes at once both hold.
- **What a removed node sends is refused, and the refusal tells it.** Every call between nodes says
  who makes it, and which count that node has for itself. One that was down, cut off or frozen
  when it was removed gets a refusal with the newer count from the first node it calls, and leaves.
  It works with `tls_mode=required` too, because the refusal is an answer on a connection the
  removed node opened itself.
- **Nobody places addresses for a removal.** The coordinator, or the election, finds them unserved
  and does what it does after a drain or a failure.

## The order

1. More than half of the nodes that will be left must answer. A cut-off minority could otherwise
   remove the rest. Nothing has changed yet if they do not.
2. A node that is running is put into maintenance, so it lets go of its addresses. If it cannot
   be, the removal is refused, unless `--force`. So is one whose daemon takes connections and does
   not answer: it is stuck or stopped, and its addresses are still up. A node that is down, and a
   machine that was reset and is not in this cluster any more, are not asked.
3. The newest config any reachable node holds is fetched and taken over.
4. The change is made and saved here, and sent.
5. A new epoch is broadcast. A vote is for one epoch and one set of voters.

A node that leaves by itself starts at 3: it drops its addresses as soon as a peer has answered.

## Details that are easy to undo

- **Step 3 is there because the removal has a version.** Other commands have the same risk, except
  for group assignments (ADR-0012): made on a config that lacks what another node changed a moment ago,
  its version replaces that change.
  Before this rule a removal had no version and could not do that. The node that is put into
  maintenance for a removal does not publish that by itself (`leaving` in the request), for the same
  reason, and does so after all if the removal is then refused.
- **Leaving puts an empty config in place** instead of emptying the one in use. Others read it
  without the lock, and that ended the daemon once on the lab.
- **A config that names no node is never sent and never taken.** It is what a node holds after it
  left. Two nodes that leave at once each remove the other, and one of them sent it to a peer that
  was about to leave too. The peer then had no groups, so it left without releasing its addresses.
- **Peers can still call a node while it leaves.** It takes no address and lets no node in from the
  moment it starts to drop its addresses, and looks once more for one that came up meanwhile after
  its listener has stopped. The calls it is answering then get 5s: one of them can be waiting for
  the leave itself, for example a join through this node while it is told to join as well.
- **A node that asks a peer to remove it uses a connection of its own.** The kept ones are closed
  when a peer is removed, so two nodes that left at once each cut off the answer to the other.
- **The list is not part of the config's fingerprint.** A build without the field drops it from
  what it sends, and would look diverged for ever.
- **What a node holds is merged with what it is sent**, for the same reason.
- **Adding and removing a node put a copy of the config in place** instead of editing the one in
  use. Its nodes are read without a lock in many places, and Go ends the process when a map is
  read and written at once. A pointer to the config is therefore a snapshot: ask for the current
  one again. The copy shares no map with the old one, which has a lock of its own.
  `systemctl reload` read the file over the config from startup, which brought a removed node back.
- **The list holds 64 ids.** A node that was away for all of the later changes keeps the member
  until it is removed again.

## Considered options

- **Send the removal faster, to all peers at once, and change nothing else.** Tried, and worse: the
  command then succeeded while the removed node went on serving, and votes failed for as long as
  it was watched.
- **Take absence as removal.** Two nodes that join through different members at the same time
  would each be removed by the other's config.
- **Only the ids, and a config is right if it is newer.** This was the first version. Of two removals
  at once one was undone, and a node that had joined again was sent away by a config that was newer
  because of something else.
- **A vote on every removal.** The quorum check is that already: the nodes that answer are the ones
  that will adopt the config, and an operator asked for it.

## Consequences

- **A node that was cut off keeps its addresses until it reaches another node.** The others take them
  over when it is removed, as they do for any node that does not answer. It lets go within a
  few seconds of being reachable again.
- **Two nodes that are told to remove each other at the same moment both leave.** A third node can go
  on listing one of them as down, until it is removed there.
- **A change made on another node in the few milliseconds between steps 3 and 4 can still be lost.**
  Any two commands on two nodes at once have that risk, except for group assignments (ADR-0012).
- **`cluster leave` works on a node that no other node accepts any more.** It leaves without them, and
  logs that they may still list it.
- **Mixed versions.** The build of the node that is given the command decides. A new one also sends
  older peers the old command, and an older node that is removed ends up in maintenance with no
  addresses, but still lists the cluster. If it was down it is not told, and needs
  `pulsectl cluster leave`. An older peer that could not be reached keeps the node, and lists it
  again in what it sends; newer nodes put that right. **A removed node that joins again with its old
  id has to join through a node on the new build**: an older one does not count the join, and the
  others would send the node away. Without `--node-id`, a join gets a new id and none of this applies.
