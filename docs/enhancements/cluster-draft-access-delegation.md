---
title: cluster-draft-access-delegation
authors:
  - "@rivkyrizel"
creation-date: 2026-11-16
last-updated: 2026-12-20
---

# Delegating Edit Access for Cluster Drafts Prior to Installation

**Cluster draft**: a cluster registered in assisted-service but not yet
installed — AMS subscription in `Reserved`, no `external_cluster_id`. SaaS
(RHSSO) flow only.

## Summary

A Managed Service Provider under a single corporate Red Hat account needs two
stages: an administrator verifies the license is paid and creates the draft, then
a support engineer installs it. Today the engineer needs global `OCM Provisioner`
rights, which also lets them create unpaid clusters and defeats the financial
gate — so administrators run every installation themselves.

Subscription-based editing grants are already specified in
`docs/enhancements/tenancy-based-auth.md` and implemented in
`pkg/auth/rhsso_authz_handler.go`. What blocks the workflow is a separate,
resource-independent check requiring `create` on `BareMetalCluster` for *every*
API call. This proposal decouples the right to create a cluster from the right to
act on one you were granted, plus the corrections needed to make a grant safe and
revocable. Scoped to **delegation**, not ownership transfer — see
[Alternatives](#alternatives).

## Motivation

Compliance requires that no cluster be provisioned before the end customer has
paid, so *creation* must stay with administrators while *installation* is
delegated. Neither ownership transfer nor edit delegation works during the draft
phase today, which is the bottleneck this RFE is filed against.

### Goals

- A user with **no** global cluster-creation rights can fully install a single
  delegated draft: configure the cluster and a bound InfraEnv, get boot
  artifacts, discover hosts, install, retrieve credentials.
- The grant is scoped to that draft and its bound resources, and confers no
  ability to create or import other clusters.
- The administrator keeps ownership and can list and revoke grants; revocation
  takes effect within AMS propagation time (seconds to low minutes).
- Revocation is not defeated by resources the engineer created.
- No user gains access they lack today, other than the delegated draft.

### Non-Goals

- Transferring ownership — `clusters.user_name` and the subscription's
  `AccountUsername` keep recording the creating administrator.
- Verifying payment or consuming entitlements in assisted-service. The gate is
  the administrator's act of creating the draft.
- Org-wide provisioning or grant-management authority for engineers.
- Kube-API / on-prem mode — the design rests on AMS, which has no analogue there.

## Proposal

### Root cause: why each attempted workaround failed

Two *independent* gates run on every RHSSO-authenticated request, in this order
(`pkg/auth/rhsso_authz_handler.go:301`):

1. **Global gate** — `allowedToUseAssistedInstaller` (`:380`, called at `:325`)
   issues `AccessReview(username, create, "", BareMetalClusterResource)`. Not
   parameterized by the requested resource; failure is `403` on everything.
2. **Per-resource gate** — `checkClusterBasedAccess` (`:200`) /
   `checkInfraEnvBasedAccess` (`:215`), reached only for `UserRole` (`:338`).
   Writes resolve through `hasSubscriptionAccess` (`:129`): the strict owner, or
   a holder of `AccessReview(update, <ams_subscription_id>, Subscription)` — the
   Cluster Editor grant. Failure returns `404` (`:360`), not `403`.

| Workaround | Gate 1 | Gate 2 | Observed |
|---|---|---|---|
| Cluster Editor only | **fails** | would pass | `403` everywhere, including `GET` of the delegated draft |
| Global Provisioner only | passes | **fails on write** | reads work; writes `404`, reading as "draft isn't there" |
| Both | passes | passes | works — but Provisioner permits creating clusters, defeating the gate |

The customer was never one setting away from success: both gates must pass, and
the only combination satisfying both is the one compliance forbids.

Three corollaries, each removing an item from the RFE's scope:

- **`ENABLE_ORG_TENANCY` is a prerequisite, not a code fix.** Gate 2's
  subscription path is conditional on `isTenancyEnabled()` (`:39-40`) ←
  `ENABLE_ORG_TENANCY`, which defaults to `false` (`pkg/auth/authenticator.go:43`)
  and is set by no manifest here. The flag is currently `false` (disabled during
  testing) and will be re-enabled before the feature is used. When off,
  `hasSubscriptionAccess` never consults AMS and Cluster Editor grants have no
  effect. All new code paths are gated on `isTenancyEnabled()`, keeping existing
  behavior unchanged when the flag is off.
- **The OCM CLI 404 is expected, not a defect.** A draft's subscription is created
  with `Reserve(true)` and no `external_cluster_id`
  (`pkg/ocm/accounts_mgmt.go:38-67`); that field is set only at install
  (`internal/bminventory/inventory.go:1467`), when status also moves to `Active`
  (`internal/cluster/cluster.go:1927`). CLI subcommands resolving through
  `clusters_mgmt` find nothing. Role bindings for a draft must target the
  **subscription**. Docs/CLI item, not an assisted-service change.
- **Pull-secret ownership transfer cannot apply.** That procedure re-associates an
  *installed* cluster; a draft's ownership lives in `clusters.user_name` and the
  subscription's `AccountUsername` (`pkg/ocm/accounts_mgmt.go:41`), neither
  touched by a pull secret update.

### User Stories

1. As an administrator for a managed service provider working under a single
   corporate Red Hat account, I have to make sure no cluster is installed before
   the end customer has paid. I'd like to verify the license and register the
   cluster draft myself, and then let a support engineer in my organization carry
   out the actual installation. However, today the only way to let an engineer
   install is to grant them global provisioner rights, which also lets them create
   unpaid clusters on their own and defeats the financial gate — so I end up
   running every installation myself.
2. As a support engineer, I'd like to take a cluster draft that an administrator
   has already approved and complete its installation — configure the cluster and
   its InfraEnv, download the ISO, boot and discover the hosts, install, and
   retrieve the credentials. However, today I either cannot act on the draft at
   all without provisioner rights, or being given those rights also lets me create
   and import any other cluster, which my organization does not want me to be able
   to do.
3. As an administrator who has delegated a draft, I'd like to see who currently
   has access to it and be able to revoke that access at any time, including while
   the engineer is still working — and be confident that once I revoke it, the
   engineer can no longer change the cluster, its InfraEnv, or its hosts. However,
   today there is no way to delegate access to a single draft in the first place,
   so there is nothing for me to list or revoke.

### Implementation

**1. Move the create check out of blanket middleware (core change).**
`ocmAuthorizer` continues calling `allowedToUseAssistedInstaller` and caching the
result as `payload.IsAuthorized`, but no longer fails immediately when
`!isAuthorized`. Creation routes (`v2RegisterCluster`, `v2ImportCluster`) check
`IsAuthorized` at the handler and return `403` if false, preserving the financial
gate. `RegisterInfraEnv` requires `IsAuthorized=true` when no `cluster_id` is set
(unbound creation stays provisioner-only); when `cluster_id` is set, the caller
must pass that cluster's update check instead. List routes stay reachable so the
console can surface the draft.

**Reads by callers without the create right must still require ownership or a
grant.** This part is load-bearing. `GET` resolves to `hasOwnerAccess` →
`isObjectOwnedByOrg` (`:119-123`) — org-wide read, today reachable only by callers
who already pass gate 1. Dropping gate 1 naively would let *any* authenticated org
member read *every* cluster in the organization, including kubeconfig and kubeadmin
password, with no grant at all. Instead, `checkClusterBasedAccess` dispatches on
`IsAuthorized` for reads: provisioners (`IsAuthorized=true`) continue to get
`hasOwnerAccess` (org-wide when tenancy is enabled, unchanged); non-provisioners
(`IsAuthorized=false`) are routed to `hasSubscriptionAccess` — strict owner or
explicit grant holder. Without a grant, reads return `404`, the same result as
today. The same split applies to list results filtered by `OwnedBy` (`:71`).

**2. Make delete permission configurable.** `checkClusterBasedAccess:205-209` maps both
`UpdateAction` and `DeleteAction` to `ocm.AMSActionUpdate`, so an editing grant is
also a deletion grant: the engineer can `DELETE /v2/clusters/{id}`, which also
deletes the `Reserved` subscription (`internal/bminventory/inventory.go:1229`).
This behavior was deliberately introduced by
[MGMT-10142 / PR #3722](https://github.com/openshift/assisted-service/pull/3722),
and existing grant holders may depend on it. Add `ALLOW_DELETE_WITH_EDIT_GRANT`,
defaulting to `true` to preserve that behavior. When `false`, route `DeleteAction`
to `ocm.AMSActionDelete` for clusters and bound resources; updates still require
`ocm.AMSActionUpdate`. Owners and privileged roles retain their existing access.
Set the flag to `false` for administrator-only deletion with update-only engineer
grants. Confirm the AMS delete role mapping and migrate affected grant holders
before changing the production setting; setting it back to `true` restores
compatibility. An `update` grant covers all other lifecycle write operations —
configure, cancel, reset, reinstall, and day-2 add workers — since all map to
`UpdateAction`. Grants are per individual user; group-based delegation is not
supported by the AMS `AccessReview` interface. The grant is scoped to the
subscription: it covers all installation attempts on the same draft (including
resets); deleting the draft and creating a new one requires a new grant.

**3. Make revocation survive engineer-created resources.**
`checkInfraEnvBasedAccess:246-250` grants write to the creator before consulting
the bound cluster, so an InfraEnv the engineer created stays writable after
revocation. For a **bound** InfraEnv the cluster check becomes authoritative and
the creator short-circuit is dropped; unbound InfraEnvs keep owner-only behavior.
Administrators are unaffected, passing the cluster check as owner. Changes
behavior for a user whose InfraEnv is later bound to a cluster they cannot edit —
call out in release notes.

**4. Engineer-created resource ownership.** Resources the engineer creates (hosts,
InfraEnvs) are stamped with the engineer's `user_name`, which is correct for
audit. With `ENABLE_ORG_TENANCY=true`, `OwnedBy` filters by `org_id` for
provisioners, so the administrator sees all org resources in lists regardless. No
new ownership concept is needed. The cluster record retains the administrator's
`user_name`.

**5. Bound the revocation delay `T`.** Not purely a policy choice: the OCM client
caches the authz payload per username for 10 minutes (`pkg/ocm/client.go:96`) and
`ocmAuthorizer:316-323` reads `IsAuthorized` from it. Neither the subscription
access review nor the ownership lookups are cached — `MGMT-9443 TODO: cache this`
at `:113` is still open — so per-draft revocation takes effect on the next
request. After change #1 the cached flag no longer gates delegated access and `T`
reduces to AMS propagation time. Any future caching of the per-resource decision
must ship with invalidation.

**6. Residual access after revocation — the real figures.** Discovery ISO URLs are
signed with a token defaulting to **4 hours** (`IMAGE_EXPIRATION_TIME`,
`internal/bminventory/inventory.go:109`), and `imageTokenAuthorizer` (`:272`)
validates only that the token's `sub` matches the requested InfraEnv ID — no user,
no grant — so no invalidation mechanism exists today. Already-downloaded ISOs and
retrieved credentials are permanently beyond revocation. These are system
properties, not open questions: the customer accepts them, or token invalidation
is scoped as separate work.

**Cross-component work.** AMS/OCM: confirm grants can be assigned, listed and
revoked on `Reserved` subscriptions, which role maps to `update` vs `delete`, and
propagation latency for `T`. Console: grant management on the draft, and the full
install journey for a user without Provisioner rights. OCM CLI/docs: document that grants target the **subscription ID** (not the
cluster ID); drafts have no `clusters_mgmt` record, so CLI cluster subcommands
return 404 as expected. Console is sufficient for the full installation workflow.

| Scenario | Applicability |
|---|---|
| REST / Kube-API | REST (SaaS, RHSSO) only; Kube-API unaffected |
| Late binding | Bound InfraEnv in scope; unbound creation stays provisioner-only |
| SNO / multinode / compact / 3+1 | Orthogonal — authorization is per cluster record |
| Day 1 / day 2 | Day 2 already resolves to the day-1 subscription (`:141-149`) |
| Day 2 on imported clusters | Import stays provisioner-only |
| Observability | New events distinguishing grant-mediated from owner actions |
| Networking / platforms / arch / OCP version / OLM / agent upgrade | Unaffected |

For a compliance-driven account, audit matters: `eventsapi.Handler` already
carries the acting username, but nothing marks an action as grant-mediated.

### Risks and Mitigations

- **Read scope is the principal risk.** Org-wide read already exists
  (`:119-123`), but today only callers passing the global create gate reach it.
  Removing that gate naively would expand read and credential access to every
  authenticated org member, grant or not. The implemented read model (grant-gated
  for non-provisioners, org-wide for provisioners — see implementation #1) prevents
  this: non-provisioner reads return `404` without a grant, the same as today.
- **Relaxing the global gate widens the reachable API surface.** Mitigated by
  route-level create checks and the per-resource gate; tests must assert denial,
  not only permission.
- **Fail closed.** AMS unreachable returns `500` (`ocmAuthorizer:326`); any new
  path must preserve that. An authorization outage must never widen access.
- **Behavior changes** from opting into separate delete permission (#2) and
  revocation (#3) need release notes and an AMS role check.

## Design Details

### UI Impact

Grant management on a draft (assign, list, revoke), and the full install journey
rendering for a non-provisioner, including surfacing the delegated draft in
cluster lists. Denials should be distinguishable from "not found" — today a failed
write check returns `404` (`:360`), presenting as a missing cluster.

### Test Plan

- **Unit.** Extend the table-driven harness in
  `pkg/auth/rhsso_authz_handler_test.go`: delegated user without create rights
  reaching cluster and InfraEnv endpoints; same user denied on register/import;
  **non-provisioner org member without grant denied read (404) and credential
  download; provisioner org member reads unchanged (org-wide)**; edit-grant
  deletion preserved when `ALLOW_DELETE_WITH_EDIT_GRANT` is unset or `true`;
  when `false`, an update-only grant cannot delete but a separate delete grant
  can, while updates remain allowed. Cover clusters and bound resources, and
  preserve owner and privileged access in both modes. Write denied on a
  self-created bound InfraEnv after revocation; `500` rather than allow on AMS
  errors.
- **Subsystem.** Delegated install against the mocked OCM client: grant → install
  → revoke mid-flight.
- **Manual QA (staging, real identities).** Verify assignment/listing/revocation
  while `Reserved`; a full install by a non-provisioner from a fresh session;
  denial of creation, import, grant management and unassigned drafts; revocation
  before, during and after discovery taking effect within AMS propagation time; and
  issued image tokens remaining valid up to `IMAGE_EXPIRATION_TIME` after
  revocation.

## Drawbacks

This is a Red Hat-side authorization change driven by one customer's internal
financial process, which could instead be enforced organizationally — a separate
account per approval stage, each with its own provisioners. Splitting create from
act also makes an already intricate authorizer harder to reason about: three
interacting notions of access (strict ownership, org tenancy, subscription grant)
plus route-specific create checks, where the failure mode is silent
over-permission — as the read-scope risk demonstrates. The `404`-for-`403` masking
that confused this investigation also remains unaddressed.

## Alternatives

- **Ownership transfer (the RFE's primary request).** Rejected as primary: it
  requires mutating `AccountUsername` on the AMS subscription, a capability that
  does not exist, plus `clusters.user_name` locally — and it loses the
  administrator's access and audit trail, which the compliance story depends on.
  If AMS gains subscription reassignment, this becomes viable and simpler.
- **Native license-gating in assisted-service.** Rejected per non-goals:
  entitlement state belongs in AMS, and modeling it here couples the installer to
  commercial workflows.
- **Global Provisioner plus after-the-fact audit.** Rejected — the requirement is
  preventive, not detective.
- **Enable `ENABLE_ORG_TENANCY` and grant Cluster Editor, no code change.** A
  prerequisite to rule out, not an alternative: gate 1 still demands the create
  right. But it determines how much of this is genuinely new work.
- **Administrator creates the InfraEnv and hands over the ISO.** No code change,
  but the engineer still cannot drive installation or fix discovery problems.
