# A node that was away gives way

**Status: accepted, built, verified on real daemons with a Docker rig and on four lab nodes (2026-12-28).**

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
- **It needs answers from a majority.** With fewer it keeps what it has and asks again:
  nothing then says that anybody took over, and an address must not end up nowhere.
- **It goes on asking, twice a second, until every member has answered and 2 seconds have passed**, and
  no longer than `fo_limit`. The member that does not answer may be the one that took over. And one that
  last asked while this node was away can begin its takeover just after it has said that it holds
  nothing. Members on a build that cannot answer are not waited for. Losing the majority again starts
  the wait again.
- **It gives up only what it had up before it asked.** Asking takes as long as the slowest member, and
  the Coordinator can move an address here meanwhile. The one that had it said so before it let go.
- **Of two that hold the same address, the one that was further away gives it up**: paused, then cut
  off, then neither. At the same distance the lower id keeps it, whom the Coordinator would have left it
  with. Each says in its answer how it was away, so both sides come to the same result.
- **With a Witness, only the Witness decides** (ADR-0008). The node that was away asks it, and releases
  what it is ruled out of, and has the keeper announce it. The other node asks it too, and two that decide by different rules can both
  let go. A node that was paused is not the keeper while another contender was not: the Witness looks
  once a tick, so its history can still name the paused one after the takeover.
- **A node that is stopping or leaving claims nothing.** It lets its addresses go one by one and still
  answers meanwhile, so another would give way to it.
- **The member that keeps an address announces it once more** after the other has let go. The segment
  may have learned the address from the node that came back.
- **Until it has settled, a node does not say what it holds** in its state broadcasts, and does nothing
  as Coordinator. What it knows is as old as the pause. That lasts at most `fo_limit` if nobody
  answers. It also waits as Coordinator while those announcements go on, some 4 seconds: an
  address moved then is announced from two nodes at once, and clients lost it for as long. For the
  same reason a node that stood in as Coordinator does not rebalance after a placement if the one
  before it is back.
- **The announcement is asked for as "what you have up"** (`only_held`), so it cannot bring an address
  up again that has moved on since.

In active-passive two Actives are still for the Coordinator. One gap there is closed with this: the
node that takes over keeps asking the old Active to release, and the first request a woken node reads
is that one. It released, saw no Active, and elected itself. The request now says which node it is
releasing for, as a planned hand-over does, and the node taking over guards its promotion the same way.

## Considered options

- **A paused node gives way by its own rule even with a Witness.** This was the first version. The
  Witness had not yet seen the takeover and ruled for the paused node, the other released, and so did
  the paused one: the address was up nowhere.
- **One answer from each member, and done.** Also the first version. A takeover that began a
  moment later went unseen, and clients lost the address for up to 7.8 seconds.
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
- **After a cut, up to a second is left**, because a connection that was being tried when the network
  came back can take that long.
- **Up to about a second is left if another member is frozen or dead at the same time**, because its
  answer is waited for.
- **Up to half a second is left if the takeover begins just as the node is back**: it finds it the next
  time it asks.
- **With a Witness that does not answer**, or that rules for the node that was away while the other does
  not ask it, the Coordinator settles it after `fo_limit`, as before.
- **An address that a Ruling took is held back only while the Witness sees the keeper.** It was held
  back for good if the keeper died, whether or not anybody had been away.
- **A keeper that dies, or fails to bring the address up, just after this node gave way** leaves it
  nowhere until the Coordinator places it again, as after any failure.
- **An address that cannot be released does not keep the others up**, and is tried until `fo_limit`.
- **A false alarm costs one question to each member.** A clock that is set forward or a very busy
  machine looks like a pause. If no address is held twice, nothing is released.
- **Mixed versions.** The build of the node that was away decides. An older one goes on as before. An
  older member answers without saying whether it was away, which reads as not away, so the newer
  one gives way, and the older one never does by itself. A member too old to know `WitnessReport`, as
  4.3.4 is, cannot say what it holds: what it took over is settled by the Coordinator, as before. An
  older Witness can rule for a node that was paused; that holds, and the other lets go.
