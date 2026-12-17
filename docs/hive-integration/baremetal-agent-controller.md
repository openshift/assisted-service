Baremetal Agent Controller (a.k.a BMAC)
==

BMAC is a Kubernetes controller responsible for reconciling [BareMetalHost][bmo] and Agent (defined
and maintained in this repo) resources for the agent-based deployment scenario.

Testing
==

The testing environment for BMAC consists of

- [Downstream dev-scripts][dev-scripts] deployment
- [Baremetal Operator][bmo]: It defines the BareMetalHost custom resource
- [Assisted Installer Operator](../operator.md): To deploy and manage the  assisted installer
  deployment. Read the operator docs to know more about its dependencies and installation process.


Each of the components listed above provide their own documentation on how to deploy and configure
them. However, you can find below a set of recommended configs that can be used for each of these
components:

Dev Scripts
===

```bash
# Giving Master nodes some extra CPU since we won't be
# deploying any workers
export MASTER_VCPU=4
export MASTER_MEMORY=20000

# Set specs for workers
export WORKER_VCPU=4
export WORKER_MEMORY=20000
export WORKER_DISK=60

# No workers are needed to test BMAC
export NUM_WORKERS=0

# Add extra workers so we can use it for the deployment.
# SNO requires 1 extra machine to be created.
export NUM_EXTRA_WORKERS=1

# At the time of this writing, this requires the 1195 PR
# mentioned below.
export PROVISIONING_NETWORK_PROFILE=Disabled

# Add extradisks to VMs
export VM_EXTRADISKS=true
export VM_EXTRADISKS_LIST="vda vdb"
export VM_EXTRADISKS_SIZE="30G"

export REDFISH_EMULATOR_IGNORE_BOOT_DEVICE=True
```

The config above should provide you with an environment that is ready to be used for the operator,
assisted installer, and BMAC tests. Here are a few tips that would help simplifying the environment
and the steps required:

- Clone [baremetal-operator][bmo] somewhere and set the `BAREMETAL_OPERATOR_LOCAL_IMAGE` in your config.

**NOTE**

The default hardware requirements for the OCP cluster are higher than the values provided below. A guide on how to customize validator requirements can be found [here](../dev/hardware-requirements.md).

Local Baremetal Operator (optional)
==

**NOTE**

This section is completely optional. If you don't need to run your own clone of the
[baremetal-operator][bmo], just ignore it and proceed to the next step.

---

The [baremetal-operator][bmo] will define the BareMetalHost custom resource required by the agent
based install process. Setting the `BAREMETAL_OPERATOR_LOCAL_IMAGE` should build and run the BMO
already. However, it's recommended to run the [local-bmo][local-bmo] script to facilitate the
deployment and monitoring of the BMO. Here's what using [local-bmo][local-bmo] looks like:

It's possible to disable inspection for the master (and workers) nodes before running the local-bmo
script. This will make the script less noisy which will make debugging easier.

```bash
./metal3-dev/pause-control-plane.sh
```
The `pause-control-plane.sh` script only pauses the control plane. You can do the same for the worker
nodes with the following command

```bash
for host in $(oc get baremetalhost -n openshift-machine-api -o name | grep -e '-worker-'); do
    oc annotate --overwrite -n openshift-machine-api "$host" \
       'baremetalhost.metal3.io/paused=""'
done
```

The steps mentioned above are optional, and only recommended for debugging purposes. Let's now run
[local-bmo][local-bmo] and move on. This script will tail the logs so do it in a separate buffer so
that it can be kept running.

```bash
# Note variable is different from the one in your dev-script
# config file. You can set it to the same path, though.
export BAREMETAL_OPERATOR_PATH=/path/to/your/local/clone
./metal3-dev/local-bmo.sh
```

Assisted Installer Operator
===

Once the dev-script environment is up-and-running, and the [bmo][bmo] has been deployed, you can
proceed to deploying the Assisted Installer Operator. There's a script in the dev-scripts repo that
facilitates this step:

```
[dev@edge-10 dev-scripts]$ ./assisted_deployment.sh install_assisted_service
```

Take a look at the [script itself][assisted-deployment-sh]
to know what variables can be customized for the Assisted Installer Operator deployment.

Creating AgentClusterInstall, ClusterDeployment and InfraEnv resources
===

A number of resources has to be created in order to have the deployment fully ready for deploying OCP clusters. A typical workflow is as follows

* create the [PullSecret](crds/pullsecret.yaml)
  * in order to create it directly from file you can use the following
  ```
  kubectl create secret -n assisted-installer generic pull-secret --from-file=.dockerconfigjson=pull_secret.json
  ```
* create the [ClusterImageSet](crds/clusterImageSet.yaml)
* optionally create a [custom `ConfigMap` overriding default Assisted Service configuration](operator.md#specifying-environmental-variables-via-configmap)
* create the [AgentClusterInstall](crds/agentClusterInstall.yaml) or [AgentClusterInstall for SNO](crds/agentClusterInstall-SNO.yaml)
  * more manifests (e.g. IPv6 deployments) can be found [here](https://docs.google.com/document/d/1jDrwSyKFssIh-yxJ-wSdB-OCcPvsfm06P54oTk1C6BI/edit#heading=h.acv4csx2xph6)
* create the [ClusterDeployment](crds/clusterDeployment.yaml)
* create the [InfraEnv](crds/infraEnv.yaml)
* patch BareMetalOperator to watch namespaces other than `openshift-machine-api`
  ```
  $ oc patch provisioning provisioning-configuration --type merge -p '{"spec":{"watchAllNamespaces": true}}'
  ```

---
**NOTE**

When deploying `AgentClusterInstall` for SNO it is important to make sure that `machineNetwork` subnet matches the subnet used by libvirt VMs (configured by passing `EXTERNAL_SUBNET_V4` to the [dev-scripts config](https://github.com/openshift-metal3/dev-scripts/blob/master/config_example.sh)). It defaults to `192.168.111.0/24` therefore the sample manifest linked above needs to be adapted.

At this moment it's good to check logs and verify that there are no conflicting parameters, the ISO has been created correctly and that the installation can be started once a suitable node is provided.

To check if the ISO has been created correctly, do
```
oc get infraenv myinfraenv -o jsonpath='{.status.isoDownloadURL}' -n assisted-installer
```

Creating BareMetalHost resources
===

The [baremetal operator][bmo] creates the `BareMetalHost` resources for the existing nodes
automatically. For scenarios using extra worker nodes (like SNO), it will be necessary to create
`BareMetalHost` resources manually. Luckily enough, `assisted_deployment.sh` is one step ahead
and it has prepared the manifest for us already.

```
less ocp/ostest/saved-assets/assisted-installer-manifests/06-extra-host-manifests.yaml
```

The created `BareMetalHost` manifest contains already a correct namespace as well as annotations to disable the inspection and cleaning. Below is an example on what it could look like.

Please remember to change the value of the `infraenvs.agent-install.openshift.io` label in case you are using different than the default one (`myinfraenv`).

```
apiVersion: metal3.io/v1alpha1
kind: BareMetalHost
metadata:
  name: ostest-worker-0
  namespace: assisted-installer
  annotations:
    inspect.metal3.io: disabled
  labels:
    infraenvs.agent-install.openshift.io: "myinfraenv"
spec:
  online: true
  bootMACAddress: 00:ec:ee:f8:5a:ba
  automatedCleaningMode: disabled
  bmc:
    address: ....
    credentialsName: bmc-secret
```

Setting `inspect.metal3.io` is optional since BMAC will add it automatically. 
Without it, the `BareMetalHost` will boot IPA and spend additional time in the
inspecting phase when the manifest is applied.

Setting the `infraenvs.agent-install.openshift.io` is required and it must be set to the name of
the InfraEnv to use. Without it, BMAC won't be able to set the ISO Url in the BareMetalHost resource.

It is possible to specify `RootDeviceHints` for the `BareMetalHost` resource. Root device hints are
used to tell the installer what disk to use as the installation disk. Refer to the
[baremetal-operator documentation](https://github.com/metal3-io/baremetal-operator/blob/master/docs/api.md#rootdevicehints) to know more.

---
**NOTE**

Prior to ACM 2.9: BMAC sets the field `automatedCleaningMode` to `disabled` even if 
the `BareMetalHost` manifest specifies another value (e.g. `automatedCleaningMode: metadata`).

In ACM 2.9+: BMAC no longer sets `automatedCleaningMode` and will respect the value set
in the `BareMetalHost` manifest when created.

If the `automatedCleaningMode` field is not set when the `BareMetalHost` manifest is created, then the 
BMO's webhook will automatically set the field to `metadata`.

---
**NOTE**

BMAC uses the `RootDeviceHints` from the `BareMetalHost` resource to find a matching disk in the corresponding `Agent`'s inventory, and then sets that disk in `agent.Spec.InstallationDiskID`. If the hints provided to the BMH do not match any disk discovered in the discovery phase, BMAC sets the disk in the Agent's Spec as `/dev/not-found-by-hints`. This will cause the service to notice that the specified disk does not exist and fail the respective validation, showing the following condition in the `Agent` resource.

```
message: 'The Spec could not be synced due to an input error: Requested installation
  disk is not part of the host''s valid disks'
reason: InputError
```

The log of the service will show the following message indicating that the specified disk (as set by BMAC) is not available. Please note this message is not exposed to the user, but only written in the service log:

```
level=error msg="failed to set installation disk path </dev/not-found-by-hints> host <29d87175-[...]-eb1efd15fdc0> infra env <d46b1dcd-[...]-2412cd69a0b4>" func="github.com/openshift/assisted-service/internal/bminventory.(*bareMetalInventory).updateHostDisksSelectionConfig" file="/go/src/github.com/openshift/origin/internal/bminventory/inventory.go:5229" error="Requested installation disk is not part of the host's valid disks"
```

BareMetalHost reservation and consumerRef
===

The `infraenvs.agent-install.openshift.io` label is a **selection**: it tells assisted-service that this host belongs to the named InfraEnv. It is not a claim.

While assisted-service manages a `BareMetalHost`, it records a reservation in `spec.consumerRef`:

```yaml
spec:
  consumerRef:
    apiVersion: agent-install.openshift.io/v1beta1
    kind: InfraEnv
    namespace: assisted-installer
    name: myinfraenv
    uid: 2eb0a4db-0a01-4a0b-9a4f-9c2f5c4d3a01
```

This is the Metal3 "in use" convention: the baremetal-operator treats a non-nil `consumerRef` as "the host is in use". BMAC sets the reference before making any modifications, keeps it for as long as it manages the host, and clears it when it stops managing the host.

BMAC additionally records a private annotation, `bmac.agent-install.openshift.io/consumer-claim`, in the format `<namespace>/<name>@<uid>`. Together with `spec.consumerRef` it is how BMAC recognizes its own reservations (for cleanup after a label change or an InfraEnv restore) versus foreign ones. This receipt is a correctness and bookkeeping device, not a security boundary: anyone who can update the BareMetalHost spec and annotations could forge or delete it. The real trust boundary is RBAC on BareMetalHost writes.

Reservation rules BMAC follows:

- The reference is a compare-and-swap reservation. BMAC never overwrites or clears a `consumerRef` it does not own, and never clears someone else's reservation in order to proceed.
- If the BMH carries a `consumerRef` written by another consumer (a `Machine`, an `InfraEnv` without BMAC's receipt annotation, a foreign controller), BMAC leaves the host's consumer-facing state alone: no provisioning, no Agent work, no spoke Machine creation, and no node drain on deletion. BMAC still retires its private bookkeeping (the receipt annotation, its finalizer and BMAC-written pause markers (`baremetalhost.metal3.io/paused` with value `assisted-service-controller`)). Normal `paused` semantics — BMO will not touch a paused host — apply only until that cleanup runs. BMAC never unpauses a pause it didn't write.
- Release happens when management ends: the label is removed, the InfraEnv is deleted or terminating, or the InfraEnv is restored under the same name with a new UID. Releasing removes the reservation, the receipt annotation, BMAC's finalizer and BMAC's own pause annotation (`baremetalhost.metal3.io/paused` with the value `assisted-service-controller`) — the image, power state, cleaning mode, foreign annotations and other finalizers are left untouched. If BMAC itself wrote a stale-provisioning remediation marker and a force-detach payload (`{"force":true}`) as part of an aborted remediation, the release also retires those two annotations; any detach payload differing from the one BMAC writes — or written by another controller — is left in place. A reservation pointing at a replaced InfraEnv incarnation is released and re-acquired automatically; no manual intervention is needed in that case.
- Pausing, detaching, unbinding or provisioning is **not** a release: the reservation stays for as long as BMAC may still need to act on the host (including deletion).
- On deletion, the reservation is kept until the deletion finalization completes, then cleared together with BMAC's finalizer in the same write. If the InfraEnv was deleted before the BMH and the host carries no live selection and no recorded claim (e.g. a host from a version that used only the label, or a restored-then-deleted environment whose agents are already gone), BMAC retires only its private bookkeeping and removes its finalizer — it does not drain or delete an Agent it cannot attribute (a foreign Agent or one bound to a different InfraEnv must never be deprovisioned or deleted).

**BMO detached vs BMAC relinquished.** The BMO `baremetalhost.metal3.io/detached` annotation means the host is forcibly detached from Ironic — it does not express who manages the host. A BMAC-cleared `consumerRef` means assisted-service no longer manages the host. The two are independent: a host can have its reservation released by BMAC while BMO still considers it detached.

You can verify a reservation with read-only commands:

```
$ oc get bmh "$BMH" -n "$NS" -o jsonpath='{.spec.consumerRef}'
$ oc get infraenv "$ENV" -n "$NS" -o jsonpath='{.metadata.uid}'
$ oc get bmh "$BMH" -n "$NS" -o jsonpath='{.metadata.annotations.bmac\.agent-install\.openshift\.io/consumer-claim}'
```

A present `consumerRef` is always printed by the first command (even a foreign `Machine` reference, which may carry no UID of its own); empty output means no reference at all, hence no reservation. A reservation made by assisted-service always has an API version, a kind of `InfraEnv`, a non-empty `uid` matching the InfraEnv instance it was claimed for, and a receipt annotation of `<namespace>/<name>@<uid>`. The referenced InfraEnv may have since been replaced under the same name (same name, new UID); when that happens the reservation is stale and is released automatically on the next reconcile — see the "stale" case in Troubleshooting below. If the BMH shows a `consumerRef` without BMAC's receipt annotation, assisted-service will not manage or modify the host — leave the reference alone.

Handing a host to another consumer:

1. If the host is in use by another consumer — `spec.consumerRef` is set and does not belong to assisted-service — the current consumer must release the reservation through its own workflow first. Removing the opt-in label does not clear a foreign `consumerRef`, and BMAC will not either.
2. To release the host **from assisted-service** specifically: remove the opt-in label, then wait until `spec.consumerRef` is cleared (BMAC reconciles the BMH and releases the reservation).
3. If assisted-service paused or detached the host (`PauseProvisionedBMHs` / converged flow), the release already retires the BMAC-written `baremetalhost.metal3.io/paused` annotation. BMAC-written `baremetalhost.metal3.io/status`, a PAUSE value written by another controller, and any `baremetalhost.metal3.io/detached` annotation are left in place: the detach payload is a generic BMO-defined value that is not exclusive to assisted-service, so retiring it risks changing deletion behavior for a different owner of the host — remove it manually if the new consumer wants BMO to manage it. The release retires at most one exception: an assisted-service-written stale-provisioning marker and force-detach payload (`{"force":true}`) from an aborted remediation. Any detach payload differing from the one BMAC writes — or written by another controller — is left in place. The new consumer cannot act on a paused host.
4. Then attach the host to the new consumer.

Do **not** erase a foreign `consumerRef` yourself to make assisted-service adopt a host that is already in use — BMAC refuses to manage a host it cannot reserve.

Rollout and upgrades:

- Existing BMHs with no `consumerRef` that are eligible are reserved lazily on the next reconcile, without resetting hardware.
- When uninstalling or downgrading assisted-service, remove the opt-in label first and wait for the reservation to clear **while the claim-aware controller is still running**. Older assisted-service versions do not understand `consumerRef` and will not release reservations created by newer ones.

Installation flow
===

After all the resources described above are created the installation starts automatically. A detailed flow is out of scope of this document and can be found [here](architecture.md#installation-flow).

An `Agent` resource will be created that can be monitored during the installation proces as in the example below

```
$ oc get agent -A
$ oc get agentclusterinstalls test-agent-cluster-install -o json | jq '.status.conditions[] |select(.type | contains("Completed"))'
```

After the installation succeeds there are two new secrets created in the `assisted-installer` namespace

```
assisted-installer  single-node-admin-kubeconfig  Opaque  1  12h
assisted-installer  single-node-admin-password    Opaque  2  12h
```

Kubeconfig can be exported to the file with

```
$ oc get secret single-node-admin-kubeconfig -o json -n assisted-installer | jq '.data' | cut -d '"' -f 4 | tr -d '{}' | base64 --decode > /tmp/kubeconfig-sno.yml
```

---
**NOTE**

`ClusterDeployment` resource defines `baseDomain` for the installed OCP cluster. This one will be used in the generated kubeconfig file so it may happen (depending on the domain chosen) that there is no connectivity caused by name not being resolved. In such a scenario a manual intervention may be needed (e.g. manual entry in `/etc/hosts`).

Troubleshooting
==

- I have created the BMH, the ClusterDeployment, and the InfraEnv resources. Why doesn't the node start?

The first thing to do is to verify that an ISO has been created and that it is associated with the
BMH. Here are a few commands that can be run to achieve this:

```
$ oc describe infraenv $YOUR_INFRAENV | grep ISO
$ oc describe bmh $YOUR_BMH | grep Image
```
**NOTE**

In case the HUB cluster version is 4.11 or above instead of checking the `Image` on the BMH you should check the PreprovisioningImage status:
```
$ oc get preprovisioningimage -n {BMH_NAMESPACE} {BMH_NAME} -ojsonpath={'.status}' | jq
```

---
- InfraEnv's ISO Url doesn't have an URL set

This means something may have gone wrong during the ISO generation. Check the assisted-service logs
(and docs) to know what happened.

---
- InfraEnv has an URL associated but the BMH Image URL field is not set:

Check that the `infraenvs.agent-install.openshift.io` label is set in your `BareMetalHost` resource
and that the value matches the name of the InfraEnv's. Remember that both resources **must** be in
the same namespace.

Check that resources in the `openshift-machine-api` are up and running. `cluster-baremetal-operator`
is responsible for handling the state of the BMH so if that one is not running, your BMH will never
move forward.

Check that `cluster-baremetal-operator` is not configured to ignore any namespaces or CRDs. You can
do it by checking the `overrides` section in

```
$ oc describe clusterversion version --namespace openshift-cluster-version
```

---
- URL is set everywhere, node still doesn't start

Double check that the `BareMetalHost` definition has `online` set to true. BMAC should take care of
this during the reconcile but, you know, software, computer gnomes, and dark magic.

---
- Node boots but it loooks like it is booting something else

Check that the `inspect.metal3.io` and `automatedCleaningMode` are both set to `disabled`. This will
prevent Ironic from doing inspection and any cleaning, which will speed up the deployment process
and prevent it from running IPA before running the ISO.

This should be set automatically by BMAC in the part linked [here](https://github.com/openshift/assisted-service/blob/v1.0.22.1/internal/controller/controllers/bmh_agent_controller.go#L531-L545)
but if that is not the case, start from checking the assisted-service logs as there may be more
errors related to the BMH.

**NOTE**

In case the HUB cluster version is 4.11 or above these annotations shouldn't be set and the IPA is expected to run on the node and register with Ironic.
Try checking the BMH custom deploy method is set to `start_assisted_install`
```
$ oc get bmh -n  {BMH_NAMESPACE} {BMH_NAME} -ojsonpath={'.spec.customDeploy}' | jq
```

---
- The BMH is not managed by assisted-service (no ISO URL set, nothing else happens)

Check `spec.consumerRef` on the BMH:

```
$ oc get bmh "$BMH" -n "$NS" -o jsonpath='{.spec.consumerRef}'
$ oc get infraenv "$ENV" -n "$NS" -o jsonpath='{.metadata.uid}'
```

If assisted-service manages the host, the UID in `spec.consumerRef` matches the live InfraEnv's UID. If the reference is nil and the host carries the opt-in label, check the InfraEnv still exists and is not terminating — BMAC does not act on a missing or terminating selection. A replaced InfraEnv (same name, new UID) is acted on normally when the host was never reserved; replacement only matters when a recorded reservation points at the old incarnation — that is the stale case handled below.

A BMAC claim is recorded as `spec.consumerRef` together with a private receipt annotation (`bmac.agent-install.openshift.io/consumer-claim`). The complete claim shape that makes a reservation **BMAC's own** is:

1. `apiVersion` is `agent-install.openshift.io/v1beta1`.
2. `kind` is `InfraEnv`.
3. `namespace` equals the BMH's namespace.
4. `name` and `uid` are both non-empty.
5. `fieldPath` and `resourceVersion` are both empty.
6. The receipt annotation exists and its value exactly equals `<namespace>/<name>@<uid>`.

If any of these checks fail, the reservation is **foreign**: BMAC will never clear it. It can be released only through a handoff — the owning consumer must release it through its own workflow.

If all of these checks pass, the reservation is **BMAC's own**. Two outcomes are possible:

- The label selects the same **live** InfraEnv instance that the reservation names: BMAC keeps the claim and continues to manage the host.
- The label selects a **different** InfraEnv, the referenced InfraEnv is gone, terminating, or has been replaced (same name, new UID): the reservation is **stale**. BMAC releases it automatically on its next reconcile, and re-adopts the host for the current selection if it is valid.

The PreprovisioningImage carries a `RebootPending` condition when the image changed but the BMH is not (yet) reserved for assisted-service: the `reboot.metal3.io` annotation is only written for a verifiable assisted-service reservation. `Status: True` (reason `RebootPending`, message carries the image URL to be applied) means the reconciliation is waiting for BMAC to reserve the host (or the reboot request is in flight); `Status: False` (reason `RebootCompleted`) means the reboot intent reached a terminal state — the annotation has been written (reboot imminent or done), or the host was found ineligible to reboot (e.g. claimed by another consumer, mismatched owner, provisioned, a missing or deleting host, an InfraEnv/BMH namespace mismatch, or relabelled) and the pending intent was dropped; in the latter case no reboot will be requested for this image. Until the reservation is established there is nothing to do — the agent controller claims the host on its own reconcile, and the PreprovisioningImage controller (which watches BareMetalHosts) then requests the reboot automatically.

The host carries a user-visible `drain-agent` annotation (`bmac.agent-install.openshift.io/drain-agent`) recording which Agent instance (`<agent-namespace>/<agent-name>@<agent-UID>@<cd-namespace>/<cd-name>`; a drain only runs for Agents bound to a ClusterDeployment, so the annotation always carries a `<cd-namespace>/<cd-name>` suffix) the node drain is bound to; it is written at the start of a drain and pinned on the success/timeout branches. A change of the ClusterDeployment the drain is bound to starts a fresh drain-timeout budget; an Agent re-registration under the same ClusterDeployment inherits the recorded budget. Check the annotation when diagnosing "BMH stuck in Terminating during deprovisioning".

Compare the full receipt annotation value against the consumerRef — not just that it exists — and check the selection label before expecting an automatic release.

If the reference points at another consumer entirely (a `Machine`, an InfraEnv without a matching receipt, another controller), assisted-service deliberately leaves the host untouched: no image sync, no Agent work, and no deprovisioning on deletion. Such a host must be handed off before assisted-service will adopt it: the owning consumer must release `spec.consumerRef` through its own workflow while the opt-in label stays on the host; removing the opt-in label alone cannot cause adoption, and BMAC refuses to manage a host it cannot reserve. Never erase a foreign `consumerRef` to force adoption.

---
- Node boots, but nothing else seems to be happening

Check that an agent has been registered for this cluster and BMH. You can verify this by chekcing
the existing agents and find the one that has an interface with a MacAddress that matches the BMH
`BootMACAddress`.

Remember that in between the node booting from the Discovery ISO and the Agent CR being created you
may need to wait a few minutes.

**NOTE**

In case the HUB cluster version is 4.11 or above, IPA is expected to start the assisted agent on the node in order for the node to register.
Try checking the BMH custom deploy method is set to `start_assisted_install`
```
$ oc get bmh -n  {BMH_NAMESPACE} {BMH_NAME} -ojsonpath={'.spec.customDeploy}' | jq
```


If there is an agent, the next thing to check is that all validations have passed. This can be done
by inspecting the `ClusterDeployment` and verify that the validation phase has succeeded.


[bmo]: https://github.com/openshift/baremetal-operator
[local-bmo]: https://github.com/openshift-metal3/dev-scripts/blob/master/metal3-dev/local-bmo.sh
[dev-scripts]: https://github.com/openshift-metal3/dev-scripts/
[assisted-deployment-sh]: https://github.com/openshift-metal3/dev-scripts/blob/master/assisted_deployment.sh
