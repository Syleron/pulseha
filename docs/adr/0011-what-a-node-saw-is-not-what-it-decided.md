# What a node saw is not what it decided

**Status: accepted, built, verified on real daemons with a Docker rig (2026-12-28).**

Nodes tell each other everyone's role in one message, the state broadcast. It was sent for two
different reasons, and the receiver could not tell which. After a promotion it says what has been
decided. After a health check it repeats what the sender last knew, because something about *another*
member changed. Both came at a new Cluster Epoch, and a node took on whatever role it was given.

A health check broadcast that is sent just before a handoff arrives just after it. It still has the old
Active as Active. That node, demoted a moment ago, became Active again, the Coordinator saw two of
them, and it took the group back from the node it had been handed to (TEST-PLAN #133).

## The rule

**A broadcast says whether its roles were seen or decided**: `"observed"` in the payload is `true` or
`false`. Without it, the sender is an older build.

- **A node that has just taken a role does not change it for what a peer saw.** "Just" is as long as a
  demotion may take (`DemotionTimeoutFor`: 10s, and 0.1s for each address).
- **A decision at a new epoch is taken**, as before. A handoff that is refused gives the group back
  that way.
- **At the same epoch, a decision beats what was seen.** Two nodes that broadcast at the same moment
  pick the same next epoch. When only what was seen is at a newer one, a decision still gives a node
  its role back, and does nothing else.
- **After that time, or on a daemon that has only started, what a peer saw at a new epoch is taken too.**
  A node that missed a decision can still learn of it. A heartbeat repeats an epoch, and changes a
  node's own role only if that epoch is new to it, as before.

Only the end of a promotion, its rollback, a mode switch, the consolidation of several Actives, and
placement in active-active are decisions. A health check, a join, a removal, maintenance, an election
that is called off, a daemon that stops, and every other config push send what they have seen: the change
they announce is about one member, and that member knows it already. `TestOnlyTheseDecideRoles` holds
the list.

**The Coordinator asks before it consolidates.** Its record can be as old as anyone's. It asks every node
it has as Active, and leaves out those that answer Passive or in maintenance. One that does not answer
may be serving, and still counts.

## Details that are easy to undo

- **The time is noted before the role changes**, not after. A broadcast can arrive in between.
- **The age is asked under the member's lock, not before.** A demotion can come in until then. So the
  time has a lock of its own, which is always taken last.
- **A refused view still raises the epoch.** This node's next broadcast would otherwise be a repeat to
  everybody else. That is why it remembers the newest epoch that was decided apart from the one it
  holds: without that a rollback at the same epoch was lost, and nobody was Active for 30s.
- **What is broadcast after a consolidation leaves out a node that denied it.** It is a decision. The
  record would have made that node Active again, and its answer could demote it if it has been promoted
  since.
- **A role from before a mode switch does not count as just taken.** The config of the switch goes out
  twice, once by the broadcaster, which does not know that the roles in it were decided, and the second
  one to arrive is not read.
- **In active-active, only a node that was just given an address refuses, and only to become Passive.** The
  Coordinator's view settles who is Active there, and several are. But the first address a Passive node
  is given makes it Active, and a peer that saw it Passive just before took that address down again for
  4s (TEST-PLAN #141).
- **Silence is not a denial.** A node that is stuck can have all its addresses up.

## Considered options

- **Do not send roles after a health check.** They are the only way a node that missed a decision hears
  of it, and #132 depends on that too.
- **Send only the member that changed.** A receiver on an older build takes a member that is not
  listed for one that has not changed, so this would work, but a node that missed a decision would
  then not be told again.
- **A Cluster Epoch for each member's role.** This is the exact answer: the older claim loses, and no
  time is involved. It needs every node to send and store them, and does nothing until all are upgraded.
- **Refuse a role that a node does not hold for itself.** A node would then never learn that it had been
  demoted while it was cut off.

## Consequences

- **Two nodes that are elected at the same moment both keep the role** until the Coordinator consolidates,
  which a daemon does not do in its first ten health checks. Before, the first health check broadcast
  settled it. It takes two elections that both pass, which the vote prevents.
- **Of two recorded Actives that both say they are not, none is picked.** They are recorded as what they
  say (TEST-PLAN #132), and an election follows.
- **A handoff that fails while the addresses are brought up does not give the group back.** It did not
  before either.
- **A node that takes a role by mistake keeps it for that time and until the next new epoch** when only
  what was seen speaks against it: a view that is refused is a repeat after that. A decision still
  changes it at once.
- **Mixed versions.** What an older node sends is taken as before, whichever of the two it is, but the
  role that comes from it does not count as just taken, so the next broadcast can put it right. An older
  node takes everything it is sent for a decision. A handoff is only safe from this once every node is upgraded.
- **It does not shorten the time addresses are on two nodes after a network cut heals.** That is the time
  the Coordinator takes to see the others again (TEST-PLAN #133).
