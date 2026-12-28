# Removing a node is one config change, and it names the node

**Status: accepted, built, verified on real daemons with a Docker rig (2026-12-28).**

`node remove` used to be a command to every peer in turn: delete this node, and share out what
it held. The config those peers were left with had no version of its own, the node that was
removed was never told, and each peer placed its addresses by itself (TEST-PLAN #129, #130). The
addresses came up on two nodes, a peer that had removed the node pulled the old config back from
one that had not, and the voters stopped agreeing on who they were.

## The rule

A removal is a change to the config like any other. It has one version, it is sent to every node
at once, and **the config says who was removed**:

```json
"removed_nodes": ["<id>", …]
```

- **A node missing from a config is not removed by it.** The sender may not have heard of a join
  yet, so receivers go on keeping a node that is only absent. One that is listed is dropped.
- **The removed node is sent the same config, and leaves.** It releases its addresses, forgets the
  cluster and stops its listener, as `cluster leave` does. It acts only on a config newer than
  its own, so an old removal cannot send away a node that has joined again.
- **What a removed node sends is refused.** It would otherwise put itself back.
- **A join takes the id off the list.**
- **Nobody places addresses for a removal.** The coordinator, or the election, finds them unserved
  and does what it does after a drain or a failure.

## The order

1. More than half of the nodes that will be left must answer. A cut-off minority could otherwise
   remove the rest. Nothing has changed yet if they do not.
2. A node that is running is put into maintenance, so it lets go of its addresses. If it cannot
   be, the removal is refused, unless `--force`. A node that is down, and a machine that was reset
   and is not in this cluster any more, are not asked.
3. The change is made and saved here, and sent.
4. A new epoch is broadcast. A vote is for one epoch and one set of voters.

A node that leaves by itself starts at 3: it drops its addresses as soon as a peer has answered.

## Details that are easy to undo

- **The list is not part of the config's fingerprint.** A build without the field drops it from
  what it sends, and would look diverged for ever.
- **What a node holds is merged with what it is sent**, for the same reason.
- **Adding and removing a node put a copy of the config in place** instead of editing the one in
  use. Its nodes are read without a lock in many places, and Go ends the process when a map is
  read and written at once. A pointer to the config is therefore a snapshot: ask for the current
  one again. `systemctl reload` read the file over the config from startup, which brought a
  removed node back.
- **The list holds 64 ids.** A node that was away for all of the later removals keeps the member
  until it is removed again.

## Considered options

- **Send the removal faster, to all peers at once, and change nothing else.** Tried, and worse: the
  command then succeeded while the removed node went on serving, and votes failed for as long as
  it was watched.
- **Take absence as removal.** Two nodes that join through different members at the same time
  would each be removed by the other's config.
- **A vote on every removal.** The quorum check is that already: the nodes that answer are the ones
  that will adopt the config, and an operator asked for it.

## Consequences

- **A node that is down when it is removed is not told while the cluster is on `tls_mode=required`.**
  Its certificate is not accepted any more, by either side. It keeps its old config, and the command
  says to run `pulsectl cluster leave` on it, or to reset it, before it is used again. On the rig,
  in clusters of two, three and four, one that came back took no addresses in the 40s it was watched.
- **Mixed versions.** The build of the node that is given the command decides. A new one also sends
  older peers the old command, and an older node that is removed ends up in maintenance with no
  addresses, but still lists the cluster. An older peer that could not be reached keeps the node,
  and can bring it back until it is removed again.
