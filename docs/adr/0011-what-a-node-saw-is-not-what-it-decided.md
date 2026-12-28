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

**A broadcast says whether its roles were seen or decided**: `"observed": true` in the payload means seen.

- **A node that has just taken a role does not change it for what a peer saw.** "Just" is as long as a
  demotion may take (`DemotionTimeoutFor`: 10s, and 0.1s for each address).
- **A decision is always taken**, as before. A handoff that fails gives the group back that way.
- **After that time, or on a daemon that has only started, what a peer saw is taken too.** A node that
  missed a decision still has to learn of it, and this is how.

Only the end of a promotion, its rollback, and the consolidation of several Actives are decisions. A
health check, a join, a removal, maintenance and a daemon that stops send what they have seen: the
change they announce is about one member, and that member knows it already.

**The Coordinator asks before it consolidates.** Its record can be as old as anyone's. It asks every node
it has as Active, and leaves out those that answer Passive or in maintenance. One that does not answer
may be serving, and still counts.

## Details that are easy to undo

- **The time is noted before the role changes**, not after. A broadcast can arrive in between.
- **It is kept apart from the member's lock.** The check runs while that lock is held.
- **Active-passive only.** In active-active the Coordinator's view settles who is Active, and several are.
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

- **A node that takes a role by mistake keeps it for up to that time** when only broadcasts of what was
  seen speak against it. A decision still changes it at once.
- **Mixed versions.** An older node sends no mark, so what it saw is taken for a decision, as before, and
  it takes everything it is sent for one. A handoff is only safe from this once every node is upgraded.
- **It does not shorten the time addresses are on two nodes after a network cut heals.** That is the time
  the Coordinator takes to see the others again (TEST-PLAN #133).
