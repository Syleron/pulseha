# A cluster starts on `required`, and a node's identity never renews

Amends ADR-0005. Cluster mTLS stops being something an operator switches on, and becomes how a
cluster is born. The switch from `permissive` that ADR-0005 built remains, for clusters that
predate this, and it now rotates the cluster token as part of the switch. A node's identity is its
key pair, and nothing about a date or a name ever replaces it.

**Status: accepted, built (END-3614), verified on a pair (10.20.70.23/.24, 2026-12-08). lb_api's side, which switches
existing clusters at update completion, is lb_api ADR-0158 and END-3615, and needs a PulseHA build
with this in it first.**

## Why ADR-0005 was not enough

ADR-0005's mechanism works and was verified live, but three things kept the product from relying
on it:

1. **A new cluster started on `permissive`**, so every new pair ran its control plane in
   plaintext until somebody switched it, and nothing did.
2. **Switching to `required` kept the cluster token.** That token had crossed the wire in clear
   in every join, health check and config sync for as long as the cluster was permissive. After
   the switch it is the one secret protecting everything else (ADR-0005's own words), and it was
   the one value anyone on the path may already hold.
3. **Under `required`, a node that renewed its certificate was cut off for good.** This is the
   serious one, and it is covered below.

## The decisions

### A new cluster starts on `required`

`CreateCluster` writes `tls_mode: required`, puts the node's certificate in its own config entry
straight away rather than waiting for `PublishLocalCertificate` on the next start, and returns a
join token that pins the node's fingerprint. A cluster of one meets the switch's preconditions as
soon as it exists, so there is no migration to stage. ADR-0005 verified a join into a cluster that
was on `required` from the start, so growing it needs nothing new.

A node with no usable key pair is refused rather than started in plaintext. A cluster that quietly
began permissive is the state this change exists to end. The test harness runs with
`PULSEHA_TEST=true` and no certificates, and is the one place a cluster still starts permissive.

### Switching to `required` rotates the token, after the switch

`applyTLSMode` rotates the cluster token as step 6, after the change has been pushed to the peers
(step 4) and this node has reconfigured (step 5). The order is the security property. Step 4's
push is plaintext and carries the whole config, so a token minted before it would cross the wire
in clear and be compromised on arrival. Minted afterwards, it leaves this node only through the
broadcaster, which dials on the cluster's terms, and those are now TLS. A peer that missed the
switch is still serving plaintext, refuses the TLS dial, and does not receive the new token at
all.

This is inside `applyTLSMode`, so it covers `pulsectl config set tls_mode required` and lb_api
alike. Going back to `permissive` does not rotate: there is nothing newly exposed to replace, and
a new token would go into a cluster about to stop encrypting.

**What building it added: a rotation must not look like a foreign cluster.** For the moment the
broadcast takes to land, the nodes hold different tokens. The health check reads a different token
as a different cluster, and that verdict latches until a later deep check confirms otherwise.
Deep checks run every fifth cycle, so with a slow `hcs_interval` the latch outlasts `fo_limit`, and
the rotation would fail a node over. So the replaced token is **retired** rather than forgotten,
for `membership.RetiredClusterTokenGrace` (two minutes):

- the `HealthCheck` handler answers a peer presenting the retired token as a member, and echoes
  the peer's own token back rather than the new one. Echoing the new one would read to the peer as
  a mismatch just the same, and would hand the new token to a holder of the old;
- the health checker reads a peer that refuses it while echoing the retired token as unverified,
  not rejected. That holds the peer Unknown for a cycle and retries, which is what a transient
  already costs;
- a node that adopts a new token from a `ConfigSync` retires the one it held, because the peers
  the broadcast has not reached yet are still on it.

The retired token does nothing else. It cannot join and it cannot vote. Under `required` the only
peers that reach `HealthCheck` at all are ones the trust set names.

### A node's identity is its key pair, and it never renews

`EnsureCertificates` regenerates only when a file is missing or unreadable, or the node
certificate does not belong to the node key. It no longer regenerates:

- for expiry, or inside the 30-day renewal window before the node certificate's one-year
  `NotAfter`;
- for a hostname that no longer matches the certificate's subject; or
- for a node certificate not signed by the CA on disk.

The same goes for the per-node CA, which is only the issuer of the node certificate and is trusted
by nobody.

**Why renewal had to stop rather than be made to work.** `VerifyPeer` compares the exact bytes of
the certificate (`InsecureSkipVerify` paired with `RequireAnyClientCert`, ADR-0005). It never reads
a date or a name, so renewal adds no security at all. Under `required` it does harm: a renewed
certificate is in nobody's trust set, so the peers refuse every call from the node, including the
config push that would publish the new certificate, and `EnforceIdentityGuard` holds the node in
maintenance with a hand re-join as the only way out. Every `required` node would have hit this at
its first restart roughly eleven months after its certificate was made, which is usually an update.

Making renewal work would mean publishing a new certificate while the old one is still trusted,
and retiring the old one only after every peer has the new one: a rotation protocol with its own
failure modes, to protect against something the trust model does not check. ADR-0005 recorded
that rotation is "not solved by this document". This ADR's answer is that it is not needed: a key
that has not been compromised does not need replacing on a schedule, and one that has is a
re-join, which is an operator decision.

## Consequences

- **A certificate past its `NotAfter` stays in service.** Anything that inspects one, a scanner
  or a human, will call it expired. That is expected. The validity period is not part of the trust
  decision, and a scanner reporting it is reporting the wrong thing.
- **An existing cluster is not switched by this change.** It stays on whatever `tls_mode` it has.
  lb_api switches it at update completion (lb_api ADR-0158).
- **The token rotation is visible to operators.** A token copied before the switch no longer
  joins, so `pulsectl cluster token` has to be run again afterwards. The rotation is logged at Info
  with both fingerprints. A rotation that fails is reported in the `UpdateConfig` message, because
  the switch itself succeeded and the old token is still in use.
- **`pulsectl cluster token --regenerate` also retires the token it replaces**, so it gets the
  same protection against reading a rotation as a foreign cluster.
- **What was verified on a pair** (10.20.70.23/.24, 2026-12-08), per ADR-0005's lesson that a
  handshake cannot be demonstrated on one appliance:
  1. a cluster made by `CreateCluster` logs `Serving cluster gRPC … tls=true` without `pulsectl`,
     and a second node joins it;
  2. after `tls_mode permissive → required`, the token is different, the old token no longer
     joins, no failover happens, and a capture of the switch never shows the new token in
     plaintext;
  3. a node whose certificate is within 30 days of expiry, or whose hostname has changed, keeps
     its certificate across a restart and stays in its `required` cluster;
  4. a node whose key file is deleted generates a new key pair, as it does today.

  All four held. For 2, a raw capture on the peer saw the old token in plaintext four times
  during the switch, which shows it could read cleartext, and never saw the new token. Both nodes
  stayed Active and Passive throughout, and the old pinned token was refused with
  `Invalid cluster token`. For 3, the node ran a certificate re-issued from its own key with a
  ten-day `NotAfter` and a subject naming another host. It kept that certificate across a start
  before joining, the join, and a restart inside the `required` cluster. The pre-change build,
  given the same certificate, replaced it on start (`inside the renewal window`). For 4, the
  regenerated node was refused by its peer (`not in the cluster trust set`) and the Active did not
  fail over, which is the hand re-join this ADR describes.
