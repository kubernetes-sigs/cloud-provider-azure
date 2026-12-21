# ServiceGateway NIC Source Policies

SGW NIC source policies live in `servicegateway/difftracker/nsg_*.go`. The runtime
supplies existing node/compute clients; classic NSG and NIC helpers are unchanged.
VM and NIC reads use the compute wrappers directly so cancellation is preserved.
NIC policy functions use the existing DiffTracker and its lock; there is no
separate NSG reconciler/client-wrapper object. Compute and node-cache dependencies
are constructor arguments stored directly alongside DiffTracker's other clients.
LocationsUpdater calls the plain functions in `nsg_reconcile.go`: prepare
rules/association, publish addresses, then prune after acknowledgement. A
dirty-location set coalesces changes; each pass returns unfinished work through
one finalization path. There is
no NSG worker, workqueue, lifecycle or independent retry scheduler. Direct
NSG/NIC/VM I/O remains outside the lock and uses the LocationsUpdater attempt
context/backoff. Shared VMSS cache refill retains its existing background context.
New protected bindings wait for acknowledged rules/association; confirmed and
uncertain SGW publications retain their protection until withdrawal is confirmed.
Owned orphan NSGs are swept during initialization. There is no periodic NSG
inventory or orphan polling; interrupted cleanup is repeated by the next startup.
Accepted policies and LB-port obligations belong to the shared Service operation
record. The worker and completion callback use the dispatched `InFlightConfig`
to distinguish IP-only updates from LB updates. A metadata-only failure retries
the IP without adding retained ports or rewriting the LB. Previously retained
ports still require LB reconciliation, even after a revert. Detailed Node/NIC models, current
rules, and protection confirmations are pass-local. Publication owner identity
and its drain obligation belong to the existing location record, not another
Node or alias index. A replacement owner cannot inherit publication or LB-update
permission merely because its IP strings match. The common owner-retirement
transition invalidates affected Service permissions, including changes discovered
through live reads. The feature's Node entry delegates endpoint relocation to the
unchanged baseline `ReconcileNodeIPChange` implementation.
Full NIC preparation records the canonical resolved NIC ARM ID and ResourceGUID
in retained publication ownership. A changed ID or known GUID retires matching
ACK and uncertain owners before subsequent NIC/NSG operations can fail. Node-only
events preserve known physical identity; LB-only observations cannot establish
it. Same-NIC errors, ETag changes and casing-only identity changes do not retire
ownership. Missing GUIDs cannot authorize new full preparation.
Every prepared NIC is re-resolved after the batch's writes, checking incarnation,
settled association and fresh Node identity before accepting its proof. Pruning
uses the same check. These are bounded per-NIC reads, not a cross-resource atomic
fence or a check per backend.
The owned NSG's `k8s-azure-nic-confirmed-guid` tag persists the confirmed generation.
Its conditional metadata PUT follows confirmed protection/association and waits
for conflicting current-location owners' withdrawal ACKs. A deferred stamp yields
no publishable plan, not LB-only authority. Requested tag values are checked in
the write response. First/new confirmation can add a PUT; unchanged generations
do not repeat it.
Startup reuses Node objects from its existing LIST, published memberships and the
owned NSG inventory. Pass-local primary-NIC observations prefer a current confirmed
owner over stale footprints, retire positive replacements before initial sync and
drain unresolved conflicting histories. Ordinary lookup failures preserve
unambiguous history. Legacy unstamped groups establish current ownership only
through settled attachment and exact rule round-trip evidence; an unconfirmed
first policy is not historical publication authority. A matching old NIC
attachment and settled round-tripping legacy rules can identify a retired ARM
target when a different current target is positively known; this grants only
drain authority, not a current GUID or publication permission. Required orphan ownership
metadata survives until retirement, including for rejected serving Services;
superseded physical owners do not supply current published-address policy claims.
Successful NIC cleanup retires its current location keys, not another NIC's
retry key that happens to match a historical location.
An LB update cannot introduce a restricted shared tuple merely because that
Service lacks the annotation. If live-port reads or rule planning fail before a
write, a validated current-policy observation can certify requested LB targets
that are already protected as requested or are effectively unrestricted.
Only acknowledged/possibly published bindings participate in that check;
unpublished desired backends cannot block repair of an already-protected target.
The existing prepared-NIC record marks this evidence `lbOnly`; it cannot publish
new memberships, prune rules or retire work. The original error still retries,
and the existing all-NIC gate is the only publisher of `NSGPrepared`.
Both full and LB-only coverage must match any retained publication owner; a new
NIC's confirmation cannot release an old owner's unacknowledged withdrawal.
The original location calculator and public diagnostic getters remain unchanged.
The actual publisher selects `getSyncNICPolicyLocationsLocked` when NIC-policy
clients are configured; that separate calculation handles eligible deltas,
affected-location corrections after unknown outcomes, and startup recovery.
Baseline diagnostic output is not NIC publication permission. The journal
retains unresolved scopes and possible additions beyond the ACK baseline;
default/outbound references are included in corrections. No per-address removal
journal or second desired-state model is maintained.
The NIC-policy path uses canonical inbound `<UID>-lb` and outbound
`<label>-natgw` identities, preserving dynamic RP-default references through
`isReservedServiceLocked`. Kubernetes warning objects use the decoded raw UID,
not the canonical SGW name. BYO selection, conditional link/unlink and managed
resource ownership checks remain in the existing outbound path; NIC preparation
does not adopt or delete the owner NAT Gateway or its Public IPs.
Pod drain checks include the same uncertain-publication journal as Service drains,
and pending Pod deletions keep terminally rejected corrections retrying. Recovered
unrestricted bindings require a settled live-LB port read even before their first
publication on a policy-managed NIC. Protected new bindings still wait for the
existing applied-LB handshake.
Node Ready-only changes do not request NSG work.
Unexpected custom rules on an owned NSG are rejected, not merged or overwritten.
Service policy retirement uses the existing `DeleteService` path and startup
recovery, not a separate Service informer handler.
No additional feature flag controls source filtering. An absent
`azure-allowed-ip-ranges` adds no SGW restriction; empty or malformed values
produce `InvalidAllowedIPRanges`. Initial work is queued before the existing workers start.

SGW admits single-stack public Services with numeric TCP/UDP target ports.
Azure LB rules allow a Service `port` of 1-65534 and a `targetPort` of 1-65535.
An omitted `targetPort` defaults to `port`. At startup and runtime, SGW rejects
an invalid mapping with `InvalidFrontendPort` or `InvalidBackendPort` before
applying source changes or publishing deferred ingress.
Kubernetes handles Service selectors, NodePort allocation and endpoint readiness.
Both external traffic policies use Ready pod IPs. SGW accepts the TCP idle
timeout, but not ClientIP affinity, internal LBs or restrictive legacy source
ranges. Unused `service.beta.kubernetes.io/azure-*` and `port_*` keys produce
one `UnsupportedAnnotations` warning listing the keys to remove. For example,
`port_80_no_lb_rule=false` is a no-op only if 80 is a Service port.

Before accepting ports or sources, SGW checks the Service's Public IP selector
and requested IP tags against the observed binding on its operation. A different
IP, resource group or prefix, or a forbidden IP tag change rejects the whole
edit; endpoint changes still use the accepted configuration. When a resource
edit can reapply explicit IP tags, SGW checks the current tags even if the tag
annotation is unchanged. A registered Service with a confirmed managed IP needs
only an IP read for this check. Unchanged resyncs and source-only changes reuse
known tags. The worker refreshes them even when the annotation is omitted;
an unconfirmed IP read or write invalidates the tags, not the allocation.
After an uncertain create, SGW checks the LB and the managed default before
accepting a changed selector or new prefix. Even without an LB, a verified
allocation rules out a different IP until the allocation is gone. Selecting
that same IP by name or address in its resource group is valid. A detached
address is never published as ingress. Each inbound create dispatch advances
`frontendAttempt` on the operation. A read that overlaps a newer attempt cannot
authorize a policy change, even if a port edit reset the retry count.
Private Link creation and global or per-port LB health probes also reject the
whole edit at startup and runtime. Use pod readiness probes for backend readiness.
An explicit name or address requires an existing IP. Only the generated,
CCM-marked default is managed; a referenced IP is never tagged or deleted.
Even an empty `azure-pip-tags` annotation requests metadata on a referenced IP.
Removing the key lets SGW retry creation without another Service edit.
IPv6 Services use the plain name or prefix only without an IPv6-specific value.
The Service resource-group annotation applies to an explicit IP selection,
not to the LB. A missing IP (`PublicIPNotFound`) or a busy IP
(`SharedPublicIPNotSupported`) is retried without allocating a fallback.
On a managed default, omitting DNS or IP tags preserves them; empty values
request removal. Changes to existing IP tags require
`enableIPTagMutationForExistingPublicIP`, no prefix and only a
`FirstPartyUsage` difference. Removing the prefix annotation retains the allocation.
Before accepting a managed IP write, SGW checks the returned resource's identity,
ownership, settled static allocation, family, attachment, prefix and requested
metadata. An unrelated tag change does not invalidate the result. An incomplete
or conflicting response retries before LB or status changes. A retry that needs
no metadata write must still verify the allocation returned by the IP read.

For every inbound LB write, SGW checks the returned LB identity, settled public
frontend, Public IP reference, protocol and port pairs, and idle timeout against
the dispatched request. Rule order does not matter. A missing or contradictory
response retries without advancing the applied configuration or retiring the
previous backend ports. On first creation, registration and ingress publication
wait for confirmation. This check uses the write result, not another LB read.

Ingress publication and withdrawal read the Service from the API server, check
its UID and update status with its resource version. A conflict repeats the read
and merge to preserve concurrent changes. A cached address cannot suppress an
update when the live Service is missing that address.

A failed LB identifies a possible repair target, not a serving frontend.
Startup and resync can queue repair for a finalized Service when the canonical
LB and a settled IP agree with the selector, ownership and any same-family
ingress. Only a failed LB may still be missing the IP attachment. The worker
checks the current Service and allocation again, then uses the normal NIC
preparation gate: unchanged backend ports or no published backends need no
new preparation. Required protection must still cover every published or
possibly published backend. The repair PUT uses the observed LB ETag.
The operation retains the pending IP across retries, including after an
ambiguous first create. Repair also requires confirmation of the same IP
attachment and a current Service and operation. A failed model cannot restore
ingress, establish applied ports or recover a rejected policy. Initial sync waits
for active writes, not for the backoff of a pending attachment. The existing
Service worker schedules the retry.

Deletion rechecks the LB for a pending allocation. It retains a discovered
reference on the operation so a retry after the LB disappears cannot fall
back to cleaning up the generated IP. A previously confirmed address remains
available for withdrawal if a repair times out. A failed status update also
retains the last address matched on both the owned IP and the live Service,
including after a restart. If a fresh read omits or contradicts that address
and the same Service UID still advertises it, retry without releasing the IP
or removing the finalizer.
Only the fresh read supplies the address to withdraw and the ETag for deletion.
A pending-only allocation is not evidence of prior ingress. Withdrawal compares
addresses in canonical form so equivalent IPv6 spellings match.
Unrelated ingress entries keep their original contents.
If startup rejected a desired Service before registration, deletion or retype
still queues cleanup when the Service carries the SGW finalizer. Without that
finalizer, a desired-only entry is removed without provisioning or Azure cleanup.
For a detached reference without a confirmed address, check the Service UID
and status directly with the API server on each attempt. Proceed only if the
original Service is gone or has no IP ingress. Never delete the referenced IP.
Startup matches each settled frontend to its Public IP by full network-subscription
ARM ID. It reuses the listed resources and reads out-of-group IPs by ID. Status
and NIC policy recovery use the same observation. If a Service with the SGW
finalizer selects an IP but the list lacks its generated default, startup
checks that default by name. A retried create checks again before attaching
a reference because a timed-out allocation can complete late. If startup kept
a Service in desired state without an operation, resync verifies the frontend again before
accepting the request. Rejected updates recover serving ports
and prior policy from the LB, published addresses and observed NIC rules, not
from the rejected Service spec.

If startup cannot verify the IP of a registered Service with published backends,
SGW keeps the observed frontend identity, family, port mappings and source policy
separate from the serving operation. Draining the last backend does not discard
that evidence. A Service controller retry must confirm the same settled LB rules
and attached IP, then check that the live Service still has the same UID and a
rejected request. Recovery wakes the locations worker, not the LB worker. New
endpoints still wait for normal NIC preparation. An accepted correction or
deletion discards the saved evidence.

If that recovery finds no ingress for the serving IP family, the operation
records `ingressPending` separately from `LastAppliedConfig`. Rejected edits
do not publish the address. The first valid correction, even a revert or a
source-only change, verifies the serving LB, IP and live Service before
restoring missing ingress. A failed LB must be repaired first. The Service
controller retries status failures without repeating a successful LB write.
Deletion cancels pending publication.

Startup seeds registered inbound Services through ordinary `AddService` and
reuses the fetched LB models as retained port observations. While LastAppliedConfig is
unknown, a context-bound live LB read in `Succeeded` provisioning state supplies
the actual baseline once per Service per pass; unfinished responses, historical
rules or attempted ports do not replace that read.
Node-cache absence or mismatch is checked against the live Node API before
publication ownership is retired. Unresolved lookup failures preserve existing
memberships and pending cleanup work. A dirty location with neither a cached
current Node nor retained ownership uses one live Node-list fallback for that
pass; there is no separate discovery loop. An initialization withdrawal ACK also
re-drives any LB update whose last preparation obligation disappeared, without
running NSG I/O during startup. Node address movement still uses the existing
Node event handler. If an unresolved owner moves before its last membership ACK
retires its identity, cleanup can wait for that Node observation or startup;
location-only work cannot reconstruct a discarded owner-to-address relationship.
Source-policy recovery acknowledges a full membership snapshot before pruning
observed-only rules. Per-Service NSG work follows ordinary initialization so it
cannot block the controllers that supply corrected intent or Node identities.
New protected membership still waits for confirmed NSG and LB configuration.
