---
title: generated-ssh-keys
authors:
  - "@yoavsc0302"
creation-date: 2026-12-07
last-updated: 2026-12-24
---

# Generated SSH Keys for InfraEnvs and Clusters

## Summary

Users of the assisted Kubernetes API provide SSH public keys themselves: an
InfraEnv's [`sshAuthorizedKey`][infraenv-key] goes into the discovery image,
and an AgentClusterInstall's [`sshPublicKey`][aci-key] goes onto the installed
nodes. Because a key per cluster must be made and managed by hand, some users
share one keypair across all their clusters, so one leak exposes all of them.

This enhancement lets users ask for a generated keypair instead. A new spec
field next to each existing key field names a Secret in the same namespace:
`sshAuthorizedKeySecretRef` on the InfraEnv and `sshPublicKeySecretRef` on the
AgentClusterInstall. If the Secret does not exist, the controller generates a
keypair and stores it there. If it exists, the controller uses the public key
in it. The InfraEnv and the AgentClusterInstall don't use each other's key
automatically. To use one key for both, name the same Secret in both.

## Motivation

Today a user who wants a unique key per cluster has to generate a keypair for
every InfraEnv and cluster, keep the private keys safe, and copy each public
key into the right resource. A hub can manage many clusters, so this work
repeats for every one of them. This manual work is why some users fall back to
one shared keypair, and with one shared key a single leak exposes every cluster
that uses it.

The hub already stores credentials for each cluster: the controller creates
[Secrets with the admin kubeconfig and password][credential-secrets] in the
cluster's namespace. A generated SSH private key can be stored the same way, so
it is protected by the same Kubernetes RBAC as those credentials.

InfraEnvs and clusters often belong to different personas: with
[late binding][late-binding], an infrastructure admin creates InfraEnvs and
boots hosts, and a cluster creator later binds them to clusters. Each already
sets its own key today, so generated keys keep the two separate.

### Goals

- A user can get a unique SSH keypair for an InfraEnv or a cluster without
  generating it themselves.
- It works with early binding, late binding, and any number of InfraEnvs per
  cluster.
- The infrastructure admin's key and the cluster creator's key can be kept
  apart with standard RBAC.
- A user can tell from the InfraEnv's or AgentClusterInstall's status whether
  the controller could read a valid key from the named Secret and, if not, why
  and which key the hosts use.
- Nothing changes for users who set keys in the existing fields.

### Non-Goals

- Generating keys through the REST API. SaaS users provide keys through the
  API and UI, and storing private keys in the service database would make the
  service a holder of user private keys.
- Replacing the key on clusters that are already installed or imported,
  including clusters that share one key today, and rotating keys later. After
  installation the key lives in the cluster's own MachineConfigs, and hosts
  added on day 2 get it from there.
- Sharing one generated key between an InfraEnv and a cluster automatically.

## Proposal

Add one spec field to InfraEnvs and AgentClusterInstalls, read by the
InfraEnv controller and the ClusterDeployments controller, and report the
result in a new `SSHKeySecretAvailable` condition on both. Each field is a
[`LocalObjectReference`][local-ref], like the InfraEnv's
[`pullSecretRef`][pull-secret-ref], and sits next to the key field it is an
alternative to:

```yaml
apiVersion: extensions.hive.openshift.io/v1beta1
kind: AgentClusterInstall
metadata:
  name: my-cluster
  namespace: my-cluster
spec:
  sshPublicKeySecretRef:          # <-- added by this feature
    name: cluster-ssh-key
```

```yaml
apiVersion: agent-install.openshift.io/v1beta1
kind: InfraEnv
metadata:
  name: my-infraenv
  namespace: my-infraenv
spec:
  sshAuthorizedKeySecretRef:      # <-- added by this feature
    name: discovery-ssh-key
```

Setting both the key field and the new field is rejected by the admission
webhook, like other fields that [can't be set together][exclusive-fields].

The named Secret, in the same namespace, holds the public key in
`ssh-publickey`. The controller reads only that entry. It does not check the
Secret type, and a Secret the user creates needs no private key:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: cluster-ssh-key
  namespace: my-cluster
data:
  ssh-publickey: <base64>
```

A Secret the controller generates has the type `kubernetes.io/ssh-auth` and
holds both keys, so the user can read the private key from `ssh-privatekey`.

The controller stores the public key in the service exactly like a key in the
existing fields today, so it reaches the discovery image or the
[install config][installcfg]. The controller never writes it into the spec.
In a Secret the user creates that also holds a private key, making sure the
two keys match is the user's responsibility.

### Which key the hosts get, and when

- **InfraEnv:** follows its Secret at any time. A changed or newly generated
  key reaches the discovery image as an edit of `sshAuthorizedKey` does today.
- **AgentClusterInstall:** follows its Secret until installation starts. Then
  the key is written into the install config, and later changes to the Secret
  do not reach the nodes. The admission webhook already
  [rejects spec changes after installation starts][aci-immutable], so the
  existing key field and the new field can't be changed then either. An
  installed or imported cluster counts as started, so the controller never
  generates a key for it.
- **Hosts added on day 2:** get the key [from the installed cluster
  itself][day2-ignition], not from the AgentClusterInstall or its Secret.

### Status

The controller reports the result in the condition. For the AgentClusterInstall
above, after the controller generated the Secret:

```yaml
status:
  conditions:
  - type: SSHKeySecretAvailable   # <-- added by this feature
    status: "True"
    reason: SecretGenerated
    message: The SSH keypair was generated and stored in Secret cluster-ssh-key
```

On each reconcile of an object that names a Secret, the controller picks the
key and reports it. Every message for a False condition says which key the
hosts use now.

| Situation | Public key sent to the hosts | Condition `SSHKeySecretAvailable` |
| --- | --- | --- |
| No Secret named | The existing key field, as today | Not set |
| Secret does not exist: an InfraEnv, or an AgentClusterInstall before installation starts | A new ECDSA P-256 keypair, stored in a new Secret | True, `SecretGenerated` |
| Secret exists with a valid `ssh-publickey`: an InfraEnv, or an AgentClusterInstall before installation starts | Its `ssh-publickey` | True, `SecretFound` |
| Secret exists with a valid `ssh-publickey`, on an AgentClusterInstall after installation started | The key used at installation. The Secret is no longer followed | True, `SecretFound`, and the message says the nodes keep the key used at installation |
| Secret does not exist, on an AgentClusterInstall after installation started | The key used at installation. No new key, because the nodes already have that one | False, `SecretNotFound` |
| Secret has no valid `ssh-publickey` | The current key, if any | False, `SecretInvalid` |

Deleting the Secret of an InfraEnv, or of an AgentClusterInstall before
installation starts, generates a new keypair. Users who want to keep the old
private key must keep a copy of it before deleting the Secret.

### User Stories

#### Story 1: One key per cluster

As a cluster creator, I want each of my clusters to get its own SSH key without
generating keys myself, and to find its private key where I find the cluster's
other credentials, so that a leaked key exposes only one cluster.

#### Story 2: Generated discovery key

As an infrastructure admin, I want a generated discovery SSH key for my
InfraEnvs, so that I can debug hosts in discovery without generating keys or
reusing a key from elsewhere.

#### Story 3: Separate keys per persona

As an infrastructure admin, I want my discovery key and the cluster creators'
keys to be separate, so that neither of us has to share a private key with the
other.

### Implementation Details/Notes/Constraints

#### End-to-end flow

1. The infrastructure admin creates an InfraEnv with
   `sshAuthorizedKeySecretRef.name: discovery-ssh-key`.
2. The InfraEnv controller generates `discovery-ssh-key`, builds the discovery
   image with its public key, and reports `SecretGenerated`.
3. Hosts boot the image and register as Agents. The admin reads the private
   key from `discovery-ssh-key` to debug a host in discovery.
4. The cluster creator creates a ClusterDeployment and an AgentClusterInstall
   with `sshPublicKeySecretRef.name: cluster-ssh-key`. The ClusterDeployments
   controller generates `cluster-ssh-key`.
5. The cluster creator binds Agents to the cluster. The hosts keep running the
   discovery image and keep the discovery key.
6. Installation writes the public key of `cluster-ssh-key` into the install
   config. Installed nodes trust only the cluster key.
7. The cluster creator reads the private key from `cluster-ssh-key` to reach
   the nodes.

With early binding, step 5 happens when the Agents register.

#### Editing the Secret

Users can edit the Secret, for example to replace a leaked key.

- **InfraEnv:** editing the Secret behaves exactly like editing
  `sshAuthorizedKey` today. The new key [marks the image for
  regeneration][image-regen], and hosts managed by a BareMetalHost that is not
  `provisioned` [reboot into the new image][bmh-reboot]. Manually booted hosts
  keep the old key until they boot the new image.
- **AgentClusterInstall:** see
  [Which key the hosts get, and when](#which-key-the-hosts-get-and-when).

#### Sharing and ownership

Objects in one namespace can name the same Secret and share a key, for example
an InfraEnv and an AgentClusterInstall, or the per-node InfraEnvs of one
cluster. Objects in different namespaces cannot, because the Secret is always
read from the object's own namespace. As with `sshAuthorizedKey` and
`sshPublicKey` today, naming different Secrets gives a host one key in
discovery and another once installed. Naming the same Secret gives one key.

If a shared Secret is deleted after installation started, the InfraEnv
generates a new key into it and the cluster keeps its old key. Hosts that boot
the new discovery image get the new key, and the installed nodes keep the old
one.

Like pull secrets, the Secret carries the `agent-install.openshift.io/watch`
label, so the controllers can watch it, and the
`cluster.open-cluster-management.io/backup` label, so hub backups include it.

- **Generated Secret:** created with both labels and with an owner reference to
  every object that uses it, so it is deleted with the last of them.
- **Secret the user created:** the controller only adds the two labels. It
  adds no owner reference and never deletes the Secret.

If two objects try to create the same Secret at once, the one that gets
`AlreadyExists` reads the Secret and uses it.

#### Relevant scenarios

| Scenario | Behavior |
| --- | --- |
| REST API | Not covered (non-goal) |
| Kubernetes API | Supported, through the new fields on InfraEnvs and AgentClusterInstalls |
| ZTP (SiteConfig `ClusterInstance`) | The SiteConfig templates render only the fields they know, so a SiteConfig follow-up must pass the new fields through. Until then, only custom templates can set them |
| Early binding (bind-on-discovery) | InfraEnv key in the discovery image, cluster key on the nodes |
| Late binding | The InfraEnv generates its key without a cluster. A host has the InfraEnv's key while it runs the discovery image, also after it is unbound, and its cluster's key once installed |
| Many InfraEnvs per cluster | Each InfraEnv has its own Secret, or shares one by name within a namespace |
| SNO / multinode / compact / 3+1 | No topology-specific logic |
| Day 1 | Cluster key goes into the install config |
| Day 2, installed and imported clusters | The InfraEnv key reaches the discovery image as `sshAuthorizedKey` does today. See [Which key the hosts get, and when](#which-key-the-hosts-get-and-when) for the cluster key |
| Hosted control planes | The InfraEnv key reaches the discovery image as `sshAuthorizedKey` does today. `sshPublicKeySecretRef` does not apply: the [CAPI agent provider creates the AgentClusterInstall][capi-aci], not the user, and the nodes get their key from [`HostedCluster.spec.sshKey`][hc-sshkey] |
| Observability | The `SSHKeySecretAvailable` condition shows whether the controller could read a valid key from the named Secret and, if not, why and which key the hosts use |
| Hub backup and restore | The Secrets carry the backup label, so keys are restored with the objects that use them, like the cluster's [credential Secrets][credential-secrets], which also have owner references |
| Upgrade and existing objects | No change. Objects without the new field behave as today |
| Networking, platforms, CPU architectures, OCP versions, OLM operators, agent upgrade | Not affected |

### Risks and Mitigations

- **Private keys stored on the hub.** Anyone RBAC allows to read the Secret
  can read the private key, and hub backups include it. Mitigation: the hub
  already keeps credentials that give more access in Secrets in the same
  namespace, under the same RBAC: the admin kubeconfig and password next to
  the cluster key, and the BMC credentials of BareMetalHosts next to the
  discovery key. Users who do not want private keys on the hub keep setting
  only the public key, in the existing field or in a Secret they create.
- **Name clash in a shared namespace.** Two objects can name the same Secret
  by mistake and share a key. If they are an InfraEnv and an
  AgentClusterInstall, the discovery key also opens the installed nodes.
  Mitigation: a key is shared only when the user writes the same name in two
  fields, so choosing distinct names is the user's responsibility, as with any
  Secret they reference.
- **Secret deleted by mistake.** The private key is gone from the hub, and a
  new key is generated: for an InfraEnv this regenerates the discovery image
  and reboots BareMetalHosts that are not `provisioned`. Mitigation: users keep
  a copy of the private key they need. After installation starts, the
  AgentClusterInstall keeps the key the nodes have and reports
  `SecretNotFound`.
- **`ssh-auth` Secrets made by other tools.** They often hold only
  `ssh-privatekey`. Mitigation: the condition reports `SecretInvalid` and
  names the missing `ssh-publickey`.

## Design Details

### Open Questions

None.

### UI Impact

None required for the feature to work. Today the InfraEnv details page in the
ACM console [warns when the InfraEnv has no public key in its
spec][ui-ssh-warning], so it would also warn on an InfraEnv whose key comes
from a Secret. It should warn only when the InfraEnv has no key at all.

### Test Plan

- Unit tests in both controllers: generate, reuse, invalid Secret, deleted
  Secret (InfraEnv, AgentClusterInstall before and after installation starts),
  edited Secret, create conflict, ownership, labels added to a user's Secret,
  Secret with only `ssh-publickey`, `sshPublicKeySecretRef` ignored on day 2
  and imported clusters.
- Webhook unit tests: both the key field and the new field set.
- Kube API subsystem tests: late binding, early binding, shared Secret,
  AgentClusterInstall up to installation.

## Drawbacks

- **Two ways to set the key.** The key can be set in the existing field or
  through the new field, so both controllers gain a second code path to
  maintain.

## Alternatives

- **An annotation instead of a spec field.** Keeps the spec unchanged, like
  the AgentClusterInstall's [`install-config-overrides`][ico-annotation]
  annotation, and SiteConfig's `extraAnnotations` could set it without a
  SiteConfig change. But annotations in assisted are used for overrides and
  escape hatches, while this is a direct alternative to an existing field. A
  spec field gets API docs and schema validation, so a typo in the field name
  is rejected instead of silently ignored.
- **Generate a key by default when none is set.** Needs no action from the
  user, but changes behavior for users who set no key so that nobody has
  SSH access, and stores private keys on hubs that never asked for them.
  Tools that create clusters, such as ZTP templates, can set the field for
  every cluster instead.
- **The InfraEnv uses its cluster's key.** Fails with late binding, where the
  InfraEnv has no cluster, and gives the cluster creator's key to the
  infrastructure admin's image.
- **Fixed Secret names (`<cluster-deployment>-ssh-key`).** Many InfraEnvs per
  cluster would conflict, and users can't choose the name.
- **Random Secret names reported in status.** No clashes, but users can't
  bring a Secret they already have, objects can't share a key, and nothing can
  refer to the Secret before the controller creates it.
- **The controller writes the generated key into the spec.** Shows the key in
  the object, but the spec belongs to the user, and GitOps tools would report
  drift.
- **Fail when the named Secret already exists.** Guarantees no two objects
  share a key, but every object then needs its own Secret name, and templates
  that set many InfraEnvs the same way get errors. Users who want a separate
  key per object already get one by giving each object its own Secret name.
- **Never regenerate a deleted Secret.** Keeps the current key and reports the
  missing Secret, so a deleted Secret never changes a key. But then a user who
  wants a new key must pick a new Secret name, and an InfraEnv would need to
  remember in its status which Secret it already used. Regenerating matches
  how a missing Secret is handled when the object is created.
- **Warn when the Secret's key no longer matches the cluster's key.** After
  installation starts, the controller could compare the Secret with the key
  used at installation. This gives false alarms: when the key is rotated on
  the installed cluster and the Secret is updated to match, and when a shared
  Secret gets a new key from its InfraEnv.

### Choosing the generated key type

The controller always generates ECDSA P-256, with no option:

- **It works with FIPS.** The installer rejects other key types when FIPS is
  enabled ([installconfig.go][installer-fips]), and RHEL OpenSSH refuses
  ed25519 keys in FIPS mode.
- **HyperShift does the same.** Its `--generate-ssh` flag generates one fixed
  type ([sshkeys.go][hypershift-keys]).
- **There is no demand.** We found no request for a key type option.
- **Other types are still possible.** A user can put their own public key in
  the Secret or in the existing key field.

A type field can be added later without breaking anyone.

[infraenv-key]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/api/v1beta1/infraenv_types.go#L74-L76
[aci-key]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/api/hiveextension/v1beta1/agentclusterinstall_types.go#L139-L141
[pull-secret-ref]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/api/v1beta1/infraenv_types.go#L78-L79
[local-ref]: https://pkg.go.dev/k8s.io/api/core/v1#LocalObjectReference
[exclusive-fields]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/pkg/webhooks/agentinstall/v1beta1/agent_admission_hook.go#L158-L160
[aci-immutable]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/pkg/webhooks/hiveextension/v1beta1/agentclusterinstall_validation_hook.go#L275-L296
[late-binding]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/docs/enhancements/agent-late-binding.md
[credential-secrets]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/internal/controller/controllers/clusterdeployments_controller.go#L683-L709
[installcfg]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/internal/installcfg/builder/builder.go#L157
[image-regen]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/internal/bminventory/inventory.go#L5928
[bmh-reboot]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/internal/controller/controllers/preprovisioningimage_controller.go#L224-L226
[day2-ignition]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/internal/ignition/discovery.go#L463-L517
[ui-ssh-warning]: https://github.com/openshift-assisted/assisted-installer-ui/blob/946b838928e6bd8a5cf0bd44d10c0eb4bee0c6fc/libs/ui-lib/lib/cim/components/InfraEnv/EnvironmentDetails.tsx#L240
[ico-annotation]: https://github.com/openshift/assisted-service/blob/42de776a05ecca06f6e5b5c37994fbc2a61891cb/internal/controller/controllers/clusterdeployments_controller.go#L85
[hc-sshkey]: https://github.com/openshift/hypershift/blob/3e1187d5a8e6b628ecc5b83f3299b3f463ea0f16/api/hypershift/v1beta1/hostedcluster_types.go#L734-L742
[capi-aci]: https://github.com/openshift/cluster-api-provider-agent/blob/1c680254ec0498a4c04fa2c2f1a165b909476846/controllers/agentcluster_controller.go#L413-L420
[installer-fips]: https://github.com/openshift/installer/blob/3f7e33ae40292dcb502151784808e9a6d6945c53/pkg/types/validation/installconfig.go#L1597-L1610
[hypershift-keys]: https://github.com/openshift/hypershift/blob/d8ccc4cfd6fb533b8e9c8a624b22740881a0cdbc/cmd/util/sshkeys.go#L14
