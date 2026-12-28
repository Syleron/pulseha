# A node that was away gives way

**Status: accepted, built, verified on real daemons with a Docker rig (2026-12-28).**

A node whose daemon stands still (a suspended VM, a stopped process, a machine that hangs) answers
nobody. After `fo_limit` the others take its addresses over, but the node itself still has them up.
The same goes for a node that is cut off from the majority. When it came back, nothing told it.
In active-active it went on serving what it had, and reported it, until the Coordinator had seen a
steady view for three checks and took the second copy away: 4 to 5 seconds with an address on two
nodes, up to 9 if a rebalance came first (TEST-PLAN #131).

The others cannot do this for it any sooner. They cannot tell a node that has just come back from
one that has rightly been given the address. The node itself can: it knows that it was away.

## The rule

**A node that was away asks the others what they hold as soon as it is back, and gives up what
another member serves.** In active-active only.

- **Away is one of two things.** *Paused*: the daemon did not run for half of `fo_limit`. It notes
  every 250ms that it is running, and a gap shows it. Both the monotonic and the wall clock are read,
  because the first can stop with a suspended machine and the second can be set. *Cut off*: it heard
  no majority for `fo_limit`.
- **It asks all members at once, on new connections**, with `WitnessReport`, which every member
  answers. A pooled connection can take seconds to notice that the network is back.
- **It needs answers from a majority.** With fewer it keeps what it has and asks again a second later:
  nothing then says that anybody took over, and an address must not end up nowhere.
- **Of two that hold the same address, the one that was further away gives it up**: paused, then cut
  off, then neither. At the same distance the lower id keeps it, whom the Coordinator would have left it
  with. Each says in its answer how it was away, so both sides come to the same result.
- **With a Witness, a node that was only cut off leaves the matter to it.** The Witness saw who held
  the address, and its Ruling can go against either (ADR-0008). A paused node still gives way.
- **The member that keeps an address announces it once more** after the other has let go. The segment
  may have learned the address from the node that came back.
- **Until it has settled, a node does not say what it holds** in its state broadcasts, and does nothing
  as Coordinator. What it knows is as old as the pause. That lasts at most `fo_limit` if nobody
  answers. It also waits as Coordinator while those announcements go on, some 4 seconds: an
  address moved then is announced from two nodes at once, and clients lost it for as long.

In active-passive two Actives are still for the Coordinator. One gap there is closed with this: the
node that takes over keeps asking the old Active to release, and the first request a woken node reads
is that one. It released, saw no Active, and elected itself. The request now says which node it is
releasing for, as a planned hand-over does, and the node taking over guards its promotion the same way.

## Considered options

- **The Coordinator removes the second copy at once.** It would then also remove an address that a
  node has just been given, whenever its own view is a moment behind. The wait for a steady view is
  there for that.
- **The node releases everything the moment it wakes up.** Short freezes that nobody noticed would take
  addresses down, and so would a whole cluster suspended and resumed together.
- **The health check pass notices the gap.** A pass can itself take longer than half of `fo_limit`
  with peers down, which would look like a pause.
- **A watchdog that ends a frozen daemon, or fences the machine.** The only way to have no overlap at
  all while a node is frozen. It needs hardware or a hypervisor that PulseHA cannot assume.

## Consequences

- **While a node is frozen or cut off its addresses are still up on it.** This ADR is about what
  happens once it runs again. A machine that is frozen as a whole answers no ARP; one where
  only the daemon hangs does.
- **After a cut, up to a second is left**, because the node asks once a second while it is cut off.
- **A false alarm costs one question to each member.** A clock that is set forward or a very busy
  machine looks like a pause. If no address is held twice, nothing is released.
- **Mixed versions.** The build of the node that was away decides. An older one goes on as before. An
  older member answers without saying whether it was away, which reads as not away, so the newer
  one gives way, and the older one never does by itself. A member too old to know `WitnessReport` does
  not count towards the majority.
