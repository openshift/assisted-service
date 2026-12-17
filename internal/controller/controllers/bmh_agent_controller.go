/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/go-openapi/swag"
	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/cluster/validations"
	"github.com/openshift/assisted-service/internal/common/ignition"
	"github.com/openshift/assisted-service/internal/controller/patch"
	"github.com/openshift/assisted-service/internal/host/hostutil"
	"github.com/openshift/assisted-service/internal/spoke_k8s_client"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/conversions"
	logutil "github.com/openshift/assisted-service/pkg/log"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/sirupsen/logrus"
	"github.com/thoas/go-funk"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kubectl/pkg/drain"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type BMACConfig struct {
	MaxConcurrentReconciles int `envconfig:"BMAC_MAX_CONCURRENT_RECONCILES" default:"1"`
}

// BMACReconciler reconciles a Agent object
type BMACReconciler struct {
	client.Client
	APIReader                           client.Reader
	Log                                 logrus.FieldLogger
	Scheme                              *runtime.Scheme
	Installer                           bminventory.InstallerInternals
	SpokeK8sClientFactory               spoke_k8s_client.SpokeK8sClientFactory
	spokeClient                         client.Client
	ConvergedFlowEnabled                bool
	PauseProvisionedBMHs                bool
	StaleProvisioningRemediationEnabled bool
	Drainer                             Drainer
	Config                              *BMACConfig
}

const (
	AGENT_BMH_LABEL                     = "agent-install.openshift.io/bmh"
	BMH_AGENT_ROLE                      = "bmac.agent-install.openshift.io/role"
	BMH_AGENT_HOSTNAME                  = "bmac.agent-install.openshift.io/hostname"
	BMH_AGENT_MACHINE_CONFIG_POOL       = "bmac.agent-install.openshift.io/machine-config-pool"
	BMH_INFRA_ENV_LABEL                 = "infraenvs.agent-install.openshift.io"
	BMH_AGENT_INSTALLER_ARGS            = "bmac.agent-install.openshift.io/installer-args"
	BMH_ANNOTATION                      = "metal3.io/BareMetalHost"
	BMH_API_VERSION                     = "baremetal.cluster.k8s.io/v1alpha1"
	BMH_DETACHED_ANNOTATION             = "baremetalhost.metal3.io/detached"
	BMH_PAUSED_ANNOTATION               = "baremetalhost.metal3.io/paused"
	BMH_STATUS_ANNOTATION               = "baremetalhost.metal3.io/status"
	BMH_INSPECT_ANNOTATION              = "inspect.metal3.io"
	BMH_HARDWARE_DETAILS_ANNOTATION     = "inspect.metal3.io/hardwaredetails"
	BMH_AGENT_IGNITION_CONFIG_OVERRIDES = "bmac.agent-install.openshift.io/ignition-config-overrides"
	BMH_FINALIZER_NAME                  = "bmac.agent-install.openshift.io/deprovision"
	BMH_DELETE_ANNOTATION               = "bmac.agent-install.openshift.io/remove-agent-and-node-on-delete"
	BMH_CLUSTER_REFERENCE               = "bmac.agent-install.openshift.io/cluster-reference"
	BMH_HOST_MANAGEMENT_ANNOTATION      = "bmac.agent-install.openshift.io/allow-provisioned-host-management"
	BMH_SPOKE_CREATED_ANNOTATION        = "bmac.agent-install.openshift.io/spoke-bmh-machine-created"
	MACHINE_ROLE                        = "machine.openshift.io/cluster-api-machine-role"
	MACHINE_TYPE                        = "machine.openshift.io/cluster-api-machine-type"
	MCS_CERT_NAME                       = "ca.crt"
	MCS_CA_BUNDLE_NAME                  = "ca-bundle.crt"
	OPENSHIFT_MACHINE_API_NAMESPACE     = "openshift-machine-api"
	ASSISTED_DEPLOY_METHOD              = "start_assisted_install"
	NODE_LABEL_PREFIX                   = "bmac.agent-install.openshift.io.node-label."
	AGENT_LABEL_PREFIX                  = "bmac.agent-install.openshift.io.agent-label."

	BMH_NODE_DRAIN_START_ANNOTATION   = "bmac.agent-install.openshift.io/drain-started-at"
	BMH_NODE_DRAIN_TIMEOUT_ANNOTATION = "bmac.agent-install.openshift.io/drain-timeout" // in time.Duration format
	BMH_NODE_DRAIN_STATUS_ANNOTATION  = "bmac.agent-install.openshift.io/drain-status"
	BMH_NODE_DRAIN_AGENT_ANNOTATION   = "bmac.agent-install.openshift.io/drain-agent"

	BMH_AGENT_FENCING_CREDENTIALS_SECRET_NAME   = "bmac.agent-install.openshift.io/fencing-credentials-secret-name"   // nolint: gosec
	BMH_AGENT_CREATE_FENCING_CREDENTIALS_SECRET = "bmac.agent-install.openshift.io/create-fencing-credentials-secret" // nolint: gosec
	AGENT_FENCING_NAME_FORMAT                   = "%s-fencing-credentials"

	BMH_STALE_PROVISIONING_ANNOTATION = "bmac.agent-install.openshift.io/stale-provisioning-remediation"

	// BMH_CONSUMER_CLAIM_ANNOTATION is a private bookkeeping annotation written
	// by BMAC alongside spec.consumerRef. It is a receipt that lets BMAC
	// recognize its own claims across label changes and InfraEnv restores; it
	// is not a lock.
	BMH_CONSUMER_CLAIM_ANNOTATION = "bmac.agent-install.openshift.io/consumer-claim"
	bmacAnnotationOwnerValue      = "assisted-service-controller"

	drainStatusSuccess    = "drain succeeded"
	drainStatusInProgress = "draining in progress"
	drainStatusTimeout    = "drain timed out"
)

var (
	InfraEnvImageCooldownPeriod = 60 * time.Second
	// Possible names Hypershift might give the root-CA, we look for any of them
	kubeRootCAHypershiftNames = []string{
		"kube-root-ca",
		"kube-root-ca.crt",
	}
)

const (
	staleProvisioningRemediating = "remediating"
)

// isStaleProvisioning returns true when the Agent has completed installation
// but the BMH is still stuck in StateProvisioning, indicating that Ironic
// failed to report the deployment completion to the hub.
//
// For day 1 hosts (Kind != HostKindAddToExistingClusterHost), completion is
// signalled by Progress.CurrentStage == HostStageDone.
//
// For day 2 hosts (Kind == HostKindAddToExistingClusterHost), we require the
// stronger signal DebugInfo.State == HostStatusAddedToExistingCluster.
// HostStageDone alone is insufficient for day 2: ClusterDeployment.Spec.Installed
// is already true from day 1, so the !installed precheck never fires. Using
// HostStageDone would create a false-positive window of ~15 seconds between
// the agent reporting completion and Ironic's polling loop reporting back to
// BMO. HostStatusAddedToExistingCluster is only set after the backend host
// state machine has fully transitioned and the agent controller has synced —
// at least one reconcile cycle after HostStageDone — by which point Ironic
// has had time to report the deployment completion.
func isStaleProvisioning(agent *aiv1beta1.Agent, bmh *bmh_v1alpha1.BareMetalHost) bool {
	if bmh.Status.Provisioning.State != bmh_v1alpha1.StateProvisioning {
		return false
	}

	if agent.Status.Kind == models.HostKindAddToExistingClusterHost {
		return agent.Status.DebugInfo.State == models.HostStatusAddedToExistingCluster
	}

	return agent.Status.Progress.CurrentStage == models.HostStageDone
}

const certificateAuthoritiesIgnitionOverride = `{
	"ignition": {
	  "version": "3.1.0",
	  "security": {
		"tls": {
		  "certificateAuthorities": [{
			"source": "{{.SOURCE}}"
		  }]
		}
	  }
	}
  }`

// reconcileResult is an interface that encapsulates the result of a Reconcile
// call, as returned by the action corresponding to the current state.
//
// Set the `stop` flag when the `Reconcile` flow should be stopped. For example, the
// required data for the current step is not ready yet. This will prevent the Reconcile
// from going to the next step.
//
// Note: CR modifications are automatically detected and patched by the deferred patch
// mechanism in the main Reconcile function. Individual reconcile steps do not need to
// track or report whether they made changes.
type reconcileResult interface {
	Result() (reconcile.Result, error)
	Stop(ctx context.Context) bool
}

// reconcileComplete is a result indicating that the current reconcile has completed,
// and there is nothing else to do. It allows for setting the implementation or the
// stop flag.
type reconcileComplete struct {
	stop bool
}

func (r reconcileComplete) Result() (result reconcile.Result, err error) {
	return
}

func (r reconcileComplete) Stop(ctx context.Context) bool {
	return r.stop || ctx.Err() != nil
}

type reconcileRequeue struct {
	requeueAfter time.Duration
}

func (r reconcileRequeue) Result() (result reconcile.Result, err error) {
	result = reconcile.Result{
		Requeue:      true, //nolint:staticcheck // Preserve retry behavior when the delay is zero.
		RequeueAfter: r.requeueAfter,
	}
	return result, err
}

func (r reconcileRequeue) Stop(ctx context.Context) bool {
	return true
}

// reconcileError is a result indicating that an error occurred while attempting
// to advance the current reconcile, and that reconciliation should be retried.
type reconcileError struct {
	err error
}

func (r reconcileError) Result() (result reconcile.Result, err error) {
	err = r.err
	return
}

func (r reconcileError) Stop(ctx context.Context) bool {
	return true
}

// +kubebuilder:rbac:groups=metal3.io,resources=baremetalhosts,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=metal3.io,resources=baremetalhosts/status,verbs=get;update;patch

func (r *BMACReconciler) Reconcile(origCtx context.Context, req ctrl.Request) (ctrlResult ctrl.Result, retErr error) {
	ctx := addRequestIdIfNeeded(origCtx)
	log := logutil.FromContext(ctx, r.Log).WithFields(
		logrus.Fields{
			"bare_metal_host":           req.Name,
			"bare_metal_host_namespace": req.Namespace,
		})

	defer func() {
		log.Debug("BareMetalHost Reconcile ended")
	}()

	log.Debug("BareMetalHost Reconcile started")
	bmh := &bmh_v1alpha1.BareMetalHost{}

	// Read the BMH from the API (not the informer cache) so the ownership
	// decision and the deferred snapshot agree on the host's current state.
	reader := uncachedReader(r.Client, r.APIReader)
	if err := reader.Get(ctx, req.NamespacedName, bmh); err != nil {
		if !k8serrors.IsNotFound(err) {
			return reconcileError{err: err}.Result()
		}
		return reconcileComplete{}.Result()
	}

	infraEnv, err := r.findInfraEnvForBMH(ctx, log, bmh)
	if err != nil {
		return reconcileError{err: err}.Result()
	}

	// Reserve the host for this controller before any work happens. If the
	// host is not ours to manage — foreign consumer, ended selection or a
	// terminating InfraEnv — the gate leaves it untouched (except possibly
	// retiring BMAC-private bookkeeping) and the reconcile stops here.
	// Downstream steps must use the confirmed InfraEnv returned here: the
	// cached instance may be a different incarnation of the same name.
	confirmedEnv, proceed, err := r.prepareBMHClaim(ctx, log, bmh, infraEnv)
	if err != nil {
		return reconcileError{err: err}.Result()
	}
	if !proceed {
		return reconcileComplete{}.Result()
	}
	infraEnv = confirmedEnv

	// Initialize the deferred optimistic patch from the post-claim object.
	bmhPatch := client.MergeFromWithOptions(bmh.DeepCopy(), client.MergeFromWithOptimisticLock{})
	defer func() {
		if patchErr := patch.IfNeeded(ctx, r.Client, bmh, bmhPatch, log); patchErr != nil {
			log.WithError(patchErr).Error("failed to patch BMH")
			retErr = errors.Join(retErr, patchErr)
		}
	}()

	// Should we check the status of the BMH resource?
	// Provisioning / Deprovisioning ?
	// What happens if we do the reconcile on a BMH that
	// is in a Deprovisioning state?

	agent, err := r.findAgent(ctx, bmh)
	if err != nil {
		return reconcileError{err: err}.Result()
	}
	if agent != nil {
		log = log.WithFields(logrus.Fields{
			"agent":           agent.Name,
			"agent_namespace": agent.Namespace,
		})
		agentPatch := client.MergeFromWithOptions(agent.DeepCopy(), client.MergeFromWithOptimisticLock{})
		defer func() {
			if err := patch.IfNeeded(ctx, r.Client, agent, agentPatch, log); err != nil {
				log.WithError(err).Error("failed to patch Agent")
				retErr = errors.Join(retErr, err)
			}
		}()
	}

	// Ensure BMH is labeled for backup if it's referenced by an InfraEnv
	if infraEnv != nil {
		if res := r.ensureBMHIsLabelled(ctx, log, bmh); res.Stop(ctx) {
			ctrlResult, retErr = res.Result()
			return
		}
	}

	if res := r.handleBMHFinalizer(ctx, log, bmh, agent); res.Stop(ctx) {
		ctrlResult, retErr = res.Result()
		return
	}

	if agent != nil && agentIsUnbindingPendingUserAction(agent) {
		if res := reconcileUnboundAgent(log, bmh, r.ConvergedFlowEnabled); res.Stop(ctx) {
			ctrlResult, retErr = res.Result()
			return
		}
	}

	// Handle stale BMH provisioning (converged flow): must run before
	// handlePauseAndDetachBMHAnnotations to prevent annotation conflicts.
	if res := r.reconcileBMHStaleProvisioning(ctx, log, bmh, agent); res.Stop(ctx) {
		ctrlResult, retErr = res.Result()
		return
	}

	// The reconcileBMH function below this can stop reconciliation so we want to handle
	// the pause and detach annotations before we get into that function in case
	// they should be removed or re-added.
	if res := r.handlePauseAndDetachBMHAnnotations(ctx, log, bmh, agent); res.Stop(ctx) {
		ctrlResult, retErr = res.Result()
		return
	}

	if res := r.reconcileBMH(ctx, log, bmh, agent, infraEnv); res.Stop(ctx) {
		ctrlResult, retErr = res.Result()
		return
	}

	// handle multiple agents matching the
	// same BMH's Mac Address
	if agent == nil {
		log.Debugf("Stopping BMAC reconcile after reconcileBMH")
		return
	}

	// if we get to this point, it means we have found an Agent that is associated
	// with the BMH being reconciled. We will call both, reconcileAgentSpec and
	// reconcileAgentInventory, every time. The logic to decide whether there's
	// any action to take is implemented in each function respectively.
	if res := r.reconcileAgentSpec(ctx, log, bmh, agent, infraEnv); res.Stop(ctx) {
		ctrlResult, retErr = res.Result()
		return
	}

	// In the converged flow ironic will reconcile the BMH_HARDWARE_DETAILS_ANNOTATION
	if !r.ConvergedFlowEnabled {
		if res := r.reconcileAgentInventory(log, bmh, agent); res.Stop(ctx) {
			ctrlResult, retErr = res.Result()
			return
		}
	}

	if res := r.ensureMCSCert(ctx, log, bmh, agent); res.Stop(ctx) {
		ctrlResult, retErr = res.Result()
		return
	}

	if res := r.reconcileDay2SpokeBMH(ctx, log, bmh, agent); res.Stop(ctx) {
		ctrlResult, retErr = res.Result()
		return
	}
	return
}

// handleBMHFinalizer adds a finalizer to the BMH if it isn't being deleted and the finalizer isn't already present
// If the BMH is being deleted, the associated node is drained and the agent (if any) is annotated and deleted before the BMH is allowed to be removed
// Finalizer handling is only run if the user has annotated the BMH and converged flow is enabled,
// or, when the BMH is annotated with 'paused' annotation.
//
// Callers are expected to have passed the consumer-claim gate in Reconcile.
// A terminating BMH that carries a recorded claim keeps it until the deletion
// work below completes; the claim and receipt are released in the same
// version-checked write that removes this controller's finalizer.
func (r *BMACReconciler) handleBMHFinalizer(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) reconcileResult {
	// return immediately and ensure our finalizer doesn't exist if the BMH is not one of ours (has the infraenv label).
	// A terminating BMH with a recorded claim is an exception: deletion work takes precedence over the vanished selection.
	if _, present := bmh.Labels[BMH_INFRA_ENV_LABEL]; !present {
		if bmh.ObjectMeta.DeletionTimestamp.IsZero() || !hasRecordedBMHClaim(bmh) {
			controllerutil.RemoveFinalizer(bmh, BMH_FINALIZER_NAME)
			return reconcileComplete{stop: true}
		}
	}

	if bmh.ObjectMeta.DeletionTimestamp.IsZero() {
		controllerutil.AddFinalizer(bmh, BMH_FINALIZER_NAME)
		return reconcileComplete{}
	}

	removeAgentOnDelete := r.shouldRemoveAgentOnDelete(bmh)
	if removeAgentOnDelete {
		log.Infof("'%s' annotation was added and converged flow is enabled", BMH_DELETE_ANNOTATION)
	}

	// Register a finalizer if it's absent and should be present, remove the finalizer if it's present and should be absent
	bmhHasFinalizer := funk.ContainsString(bmh.GetFinalizers(), BMH_FINALIZER_NAME)

	// BMH is being deleted and our finalizer is already gone, so ensure
	// any remaining BMAC-private bookkeeping is retired, then stop.
	if !bmhHasFinalizer {
		terminalOwnedCleanup(log, bmh, removeAgentOnDelete)
		return reconcileComplete{stop: true}
	}

	log.Info("Handling BMH delete")
	// Select an Agent attributable to this BMH rather than just the newest
	// MAC match. An Agent owned by a different InfraEnv must never shield
	// the attributed one from cleanup, nor be drained in its place.
	if removeAgentOnDelete && hasRecordedBMHClaim(bmh) {
		excluded := map[types.UID]struct{}{}
		for {
			attributedAgent, selectErr := r.findAttributableAgentExcept(ctx, log, bmh, excluded)
			if selectErr != nil {
				log.WithError(selectErr).Error("Failed to find an attributable Agent for BMH deletion; retrying")
				return reconcileError{err: selectErr}
			}
			agent = attributedAgent

			// The selection may lose attribution between the two checks, so
			// re-validate; on rejection, exclude the candidate and try the
			// next-newest match before dropping the claim.
			if agent == nil {
				break
			}
			attributed, attributionErr := r.agentAttributedForBMHDeletion(ctx, log, agent, bmh)
			if attributionErr != nil {
				return reconcileError{err: attributionErr}
			}
			if attributed {
				break
			}
			excluded[agent.UID] = struct{}{}
			continue
		}
	}
	// agent could be nil here if it wasn't created yet, or if we deleted it, then failed to remove the finalizer for some reason
	// if the agent is missing, just allow the BMH to be removed
	if agent == nil {
		terminalOwnedCleanup(log, bmh, removeAgentOnDelete)
		controllerutil.RemoveFinalizer(bmh, BMH_FINALIZER_NAME)
		return reconcileComplete{stop: true}
	}

	if removeAgentOnDelete {
		attributed, attributionErr := r.agentAttributedForBMHDeletion(ctx, log, agent, bmh)
		if attributionErr != nil {
			log.WithError(attributionErr).Error("Failed to confirm the InfraEnv selection for destructive Agent work; retrying")
			return reconcileError{err: attributionErr}
		}
		if !attributed {
			log.Warn("Skipping destructive Agent work for BMH being deleted: the Agent is not attributed to the InfraEnv this host was reserved for; leaving the Agent alone")
			terminalOwnedCleanup(log, bmh, removeAgentOnDelete)
			controllerutil.RemoveFinalizer(bmh, BMH_FINALIZER_NAME)
			return reconcileComplete{stop: true}
		}
	}

	if removeAgentOnDelete {
		if agent.Spec.ClusterDeploymentName != nil {
			res := r.handleDrain(ctx, log, agent, bmh)
			if res.Stop(ctx) {
				return res
			}

			configureBMHForCleaning(log, bmh)

			if bmh.Status.Provisioning.State != bmh_v1alpha1.StateDeleting {
				log.Info("Waiting for BMH to deprovision")
				return reconcileRequeue{requeueAfter: defaultRequeueAfterOnError}
			}
		}
		if err := r.Delete(ctx, agent); err != nil {
			log.WithError(err).Errorf("Failed to delete agent as a part of BMH removal")
			return reconcileError{err: err}
		}
	}

	log.Infof("Removing BMH finalizer %s", BMH_FINALIZER_NAME)

	terminalOwnedCleanup(log, bmh, removeAgentOnDelete)
	controllerutil.RemoveFinalizer(bmh, BMH_FINALIZER_NAME)
	return reconcileComplete{stop: true}
}

// terminalOwnedCleanup retires everything this controller recorded on a
// terminating host: paused (and, when deleting the agent, detached)
// annotations and the consumer claim. The actual write happens in the
// caller's version-checked patch; nothing else on the host is touched.
func terminalOwnedCleanup(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, removeAgentOnDelete bool) {
	if removeAgentOnDelete {
		removeBMHDetachedAnnotation(log, bmh)
	}
	removeBMHPausedAnnotation(log, bmh)
	if hasRecordedBMHClaim(bmh) {
		clearRecordedBMHClaim(bmh)
	}
}

// This reconcile step takes care of copying data from the BMH into the Agent.
//
// The Agent's spec reconcile will only happen for non-Approved agents. These are
// considered to be `new` and, at this point, the agent has not started the deployment
// yet.
//
// We are only interested in the following data:
//
// - Agent role: bmac.agent-install.openshift.io/role
// - Hostname: bmac.agent-install.openshift.io/hostname
// - Machine Config Pool: bmac.agent-install.openshift.io/machine-config-pool
//
// Unless there are errors, the agent should be `Approved` at the end of this
// reconcile and a label should be set on it referencing the BMH. No changes to
// the BMH should happen in this reconcile step.
func (r *BMACReconciler) reconcileAgentSpec(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent, infraEnv *aiv1beta1.InfraEnv) reconcileResult {

	log.Debugf("Setting agent spec according to BMH")

	// Do all the copying from the BMH annotations to the agent.

	annotations := bmh.ObjectMeta.GetAnnotations()
	if val, ok := annotations[BMH_AGENT_ROLE]; ok {
		if agent.Spec.Role != models.HostRole(val) {
			agent.Spec.Role = models.HostRole(val)
		}
	}

	if val, ok := annotations[BMH_AGENT_HOSTNAME]; ok {
		if agent.Spec.Hostname != val {
			agent.Spec.Hostname = val
		}
	}

	if val, ok := annotations[BMH_AGENT_MACHINE_CONFIG_POOL]; ok {
		if agent.Spec.MachineConfigPool != val {
			agent.Spec.MachineConfigPool = val
		}
	}

	if val, ok := annotations[BMH_AGENT_INSTALLER_ARGS]; ok {
		if agent.Spec.InstallerArgs != val {
			agent.Spec.InstallerArgs = val
		}
	}

	if val, ok := annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]; ok {
		if agent.Spec.IgnitionConfigOverrides != val {
			agent.Spec.IgnitionConfigOverrides = val
		}
	}

	if !agent.Spec.Approved {
		agent.Spec.Approved = true
	}
	if agent.ObjectMeta.Labels == nil {
		agent.ObjectMeta.Labels = make(map[string]string)
	}

	// Label the agent with the reference to this BMH
	name, ok := agent.ObjectMeta.Labels[AGENT_BMH_LABEL]
	if !ok || name != bmh.Name {
		agent.ObjectMeta.Labels[AGENT_BMH_LABEL] = bmh.Name
	}

	// findInstallationDiskID will return an empty string
	// if no disk is found from the list. Should be find
	// to "overwrite" this value everytime as the default
	// is ""
	installationDiskID := r.findInstallationDiskID(agent.Status.Inventory.Disks, bmh.Spec.RootDeviceHints)
	if installationDiskID != "" && bmh.Spec.RootDeviceHints != nil && agent.Spec.InstallationDiskID != installationDiskID {
		agent.Spec.InstallationDiskID = installationDiskID
	}

	if _, err := r.reconcileClusterReference(bmh, agent, infraEnv); err != nil {
		log.WithError(err).Errorf("failed to reconcile bmh cluster reference %s/%s", bmh.Namespace, bmh.Name)
		return reconcileError{err: err}
	}

	r.reconcileNodeLabels(bmh, agent)

	if _, err := r.reconcileAgentLabels(bmh, agent); err != nil {
		log.WithError(err).Errorf("failed to reconcile bmh agent labels %s/%s", bmh.Namespace, bmh.Name)
		return reconcileError{err: err}
	}

	if _, err := r.reconcileAgentFencingCredentials(ctx, bmh, agent); err != nil {
		log.WithError(err).Errorf("failed to reconcile agent fencing credentials %s/%s", bmh.Namespace, bmh.Name)
		return reconcileError{err: err}
	}

	log.Debugf("Agent spec reconcile finished:  %v", agent)

	return reconcileComplete{}
}

func (r *BMACReconciler) reconcileNodeLabels(bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) bool {
	nodeLabels := make(map[string]string)
	funk.ForEach(bmh.ObjectMeta.GetAnnotations(), func(key, value string) {
		if strings.HasPrefix(key, NODE_LABEL_PREFIX) {
			nodeLabels[key[len(NODE_LABEL_PREFIX):]] = value
		}
	})
	agentNodeLabels := agent.Spec.NodeLabels
	if agentNodeLabels == nil {
		agentNodeLabels = make(map[string]string)
	}
	if !reflect.DeepEqual(nodeLabels, agentNodeLabels) {
		agent.Spec.NodeLabels = nodeLabels
		return true
	}
	return false
}

func (r *BMACReconciler) reconcileAgentLabels(bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) (bool, error) {
	agentLabels := make(map[string]string)

	for key, value := range bmh.ObjectMeta.GetAnnotations() {
		if strings.HasPrefix(key, AGENT_LABEL_PREFIX) {
			agentLabels[key[len(AGENT_LABEL_PREFIX):]] = value
		}
	}
	var ret bool
	labels := agent.GetLabels()
	for key, value := range agentLabels {
		existingValue, exists := getLabel(labels, key)
		if !exists || existingValue != value {
			labels = AddLabel(labels, key, value)
			ret = true
		}
	}
	if ret {
		agent.SetLabels(labels)
	}
	return ret, nil
}

func (r *BMACReconciler) reconcileAgentFencingCredentials(ctx context.Context, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) (bool, error) {
	if val, ok := bmh.ObjectMeta.Annotations[BMH_AGENT_FENCING_CREDENTIALS_SECRET_NAME]; ok {
		if agent.Spec.FencingCredentialsSecretRef != val {
			agent.Spec.FencingCredentialsSecretRef = val
			return true, nil
		}
		return false, nil
	}

	if _, ok := bmh.ObjectMeta.Annotations[BMH_AGENT_CREATE_FENCING_CREDENTIALS_SECRET]; !ok {
		return false, nil
	}

	fencingCredentialsSecretName := fmt.Sprintf(AGENT_FENCING_NAME_FORMAT, agent.ObjectMeta.Name)
	err := r.reconcileFencingCredentialsSecret(ctx, bmh, agent, fencingCredentialsSecretName)
	if err != nil {
		return false, err
	}

	if agent.Spec.FencingCredentialsSecretRef != fencingCredentialsSecretName {
		agent.Spec.FencingCredentialsSecretRef = fencingCredentialsSecretName
		return true, nil
	}
	return false, nil
}

func (r *BMACReconciler) reconcileFencingCredentialsSecret(ctx context.Context, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent, fencingCredentialsSecretName string) error {
	bmhCredentialsSecretRef := types.NamespacedName{Namespace: bmh.Namespace, Name: bmh.Spec.BMC.CredentialsName}
	bmhCredentialsSecret, err := getSecret(ctx, r.Client, r.APIReader, bmhCredentialsSecretRef)
	if err != nil {
		return err
	}

	fencingCredentials := &models.FencingCredentialsParams{
		Address:  swag.String(bmh.Spec.BMC.Address),
		Password: swag.String(string(bmhCredentialsSecret.Data["password"])),
		Username: swag.String(string(bmhCredentialsSecret.Data["username"])),
	}
	if bmh.Spec.BMC.DisableCertificateVerification {
		fencingCredentials.CertificateVerification = swag.String("Disabled")
	} else {
		fencingCredentials.CertificateVerification = swag.String("Enabled")
	}

	fencingCredentialsData := map[string][]byte{
		"address":                 []byte(*fencingCredentials.Address),
		"username":                []byte(*fencingCredentials.Username),
		"password":                []byte(*fencingCredentials.Password),
		"certificateVerification": []byte(*fencingCredentials.CertificateVerification),
	}

	fencingCredentialsSecretRef := types.NamespacedName{Namespace: agent.Namespace, Name: fencingCredentialsSecretName}
	fencingCredentialsSecret, err := getSecret(ctx, r.Client, r.APIReader, fencingCredentialsSecretRef)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return err
		}

		fencingCredentialsSecret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fencingCredentialsSecretName,
				Namespace: agent.Namespace,
			},
			Data: fencingCredentialsData,
		}
		err = r.Create(ctx, fencingCredentialsSecret)
	} else {
		fencingCredentialsSecret.Data = fencingCredentialsData
		err = r.Update(ctx, fencingCredentialsSecret)
	}
	if err != nil {
		return err
	}

	return ensureSecretIsLabelled(ctx, r.Client, fencingCredentialsSecret, fencingCredentialsSecretRef)
}

func (r *BMACReconciler) reconcileClusterReference(bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent, infraEnv *aiv1beta1.InfraEnv) (bool, error) {
	clusterReferenceStr, annotationExists := bmh.Annotations[BMH_CLUSTER_REFERENCE]

	switch {
	case clusterReferenceStr != "":
		if infraEnv != nil && infraEnv.Spec.ClusterRef != nil {
			return false, fmt.Errorf("failed to reconcile cluster reference.  InfraEnv already has cluster reference %s/%s",
				infraEnv.Spec.ClusterRef.Namespace, infraEnv.Spec.ClusterRef.Name)
		}
		splits := strings.Split(clusterReferenceStr, "/")
		if len(splits) != 2 {
			return false, fmt.Errorf("failed to reconcile cluster reference.  Parse of cluster reference %s failed",
				clusterReferenceStr)
		}
		clusterReference := aiv1beta1.ClusterReference{
			Namespace: splits[0],
			Name:      splits[1],
		}

		if !reflect.DeepEqual(agent.Spec.ClusterDeploymentName, &clusterReference) {
			agent.Spec.ClusterDeploymentName = &clusterReference
			return true, nil
		}

	case annotationExists && clusterReferenceStr == "" && agent.Spec.ClusterDeploymentName != nil &&
		(infraEnv == nil || infraEnv.Spec.ClusterRef == nil):
		agent.Spec.ClusterDeploymentName = nil
		return true, nil
	}
	return false, nil
}

func (r *BMACReconciler) handlePauseAndDetachBMHAnnotations(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) reconcileResult {
	// ensure the paused and detached annotations do not exist if the host management annotation is set and the delete annotation is unset
	if metav1.HasAnnotation(bmh.ObjectMeta, BMH_HOST_MANAGEMENT_ANNOTATION) {
		if r.ConvergedFlowEnabled && !metav1.HasAnnotation(bmh.ObjectMeta, BMH_DELETE_ANNOTATION) {
			// remove detached and paused if they exist
			removeBMHDetachedAnnotation(log, bmh)
			removeBMHPausedAnnotation(log, bmh)
			return reconcileComplete{}
		}
		log.Errorf("failed to allow BMH host management for BMH %s/%s. Either converged flow is not enabled or the BMH has the annotation %s",
			bmh.Name, bmh.Namespace, BMH_DELETE_ANNOTATION)
	}

	// detach and pause when provisioned for converged or anytime after reboot for non-converged
	nonConvergedDetachStages := []models.HostStage{models.HostStageFailed, models.HostStageRebooting, models.HostStageJoined, models.HostStageDone}
	if r.ConvergedFlowEnabled && bmh.Status.Provisioning.State == bmh_v1alpha1.StateProvisioned ||
		!r.ConvergedFlowEnabled && agent != nil && funk.Contains(nonConvergedDetachStages, agent.Status.Progress.CurrentStage) {
		res := r.ensureBMHDetached(log, bmh, agent)
		if _, err := res.Result(); err != nil {
			return res
		}
		if r.PauseProvisionedBMHs {
			res := r.addBMHStatusAndPausedAnnotations(log, bmh)
			if _, err := res.Result(); err != nil {
				return res
			}
		}
	}

	// Remove 'paused' annotation if BMH's provisioning state is missing
	if r.PauseProvisionedBMHs && bmh.Status.Provisioning.State == bmh_v1alpha1.StateNone {
		res := r.removePausedAnnotation(log, bmh)
		if _, err := res.Result(); err != nil {
			return res
		}
	}
	return reconcileComplete{}
}

func (r *BMACReconciler) detachedValue(bmh *bmh_v1alpha1.BareMetalHost) (string, error) {
	detachValue := []byte(bmacAnnotationOwnerValue)
	if r.shouldRemoveAgentOnDelete(bmh) {
		arg := bmh_v1alpha1.DetachedAnnotationArguments{DeleteAction: bmh_v1alpha1.DetachedDeleteActionDelay}
		var err error
		detachValue, err = json.Marshal(arg)
		if err != nil {
			return "", err
		}
	}
	return string(detachValue), nil
}

func (r *BMACReconciler) ensureBMHDetached(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) reconcileResult {
	if bmh.ObjectMeta.Annotations == nil {
		bmh.ObjectMeta.Annotations = make(map[string]string)
	}

	// it's possible this BMH doesn't have a matching agent when this is called in some cases
	if agent != nil {
		//check if we are in unbinding-pending-user-action status. If yes, we should not
		//re-apply the detached label because ironic need to restart the host
		boundCondition := conditionsv1.FindStatusCondition(agent.Status.Conditions, aiv1beta1.BoundCondition)
		if boundCondition != nil && boundCondition.Reason == aiv1beta1.UnbindingPendingUserActionReason {
			log.Debugf("Skipping adding detached annotation. pending unbound condition \n %v", agent)
			return reconcileComplete{}
		}
	}

	desiredValue, err := r.detachedValue(bmh)
	if err != nil {
		return reconcileError{err: err}
	}
	currentValue, haveAnnotation := bmh.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]
	if haveAnnotation && currentValue == desiredValue {
		return reconcileComplete{}
	}

	bmh.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = desiredValue
	log.Info("Added detached annotation to BMH")
	return reconcileComplete{stop: true}
}

// Reconcile BMH's HardwareDetails using the agent's inventory
//
// Here we will copy as much data from the Agent's Inventory as possible
// into the `inspect.metal3.io/hardwaredetails` annotation in the BMH.
//
// This will trigger a reconcile on the BMH side, resulting in this data
// being copied from the annotation into the BMH's HardwareDetails status.
//
// Care must be taken to only update the data when really needed. Doing an update
// on every BMAC reconcile will trigger an infinite loop of reconciles between
// BMAC and the BMH reconcile as the former will update the hardwaredetails annotation
// while the latter will continue to update the status.
func (r *BMACReconciler) reconcileAgentInventory(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) reconcileResult {
	log.Debugf("Started agent inventory reconcile")

	// This check should be updated. We should check the agent's conditions instead
	if len(agent.Status.Inventory.Interfaces) == 0 {
		log.Debugf("Skipping Agent Inventory (hardwaredetails) reconcile \n %v", agent)
		return reconcileComplete{}
	}

	bmhAnnotations := bmh.ObjectMeta.GetAnnotations()
	if _, ok := bmhAnnotations[BMH_HARDWARE_DETAILS_ANNOTATION]; ok {
		log.Debugf("%s annotation exists", BMH_HARDWARE_DETAILS_ANNOTATION)
		return reconcileComplete{}
	}

	// Check whether HardwareDetails has been set already. This annotation
	// status should only be set through this Reconcile in this scenario.
	if bmh.Status.HardwareDetails != nil && bmh.Status.HardwareDetails.Hostname != "" {
		log.Debugf("HardwareDetails or Hostname already present in the BMH")
		return reconcileComplete{}
	}

	inventory := agent.Status.Inventory
	hardwareDetails := bmh_v1alpha1.HardwareDetails{}

	// Add the interfaces
	for _, iface := range inventory.Interfaces {
		// BMH handles dual stack in a different way, it requires adding
		// multiple NICs, same mac and name, with different IPs.
		// reference: https://github.com/metal3-io/baremetal-operator/pull/758
		for _, ip := range append(iface.IPV6Addresses, iface.IPV4Addresses...) {
			hardwareDetails.NIC = append(hardwareDetails.NIC, bmh_v1alpha1.NIC{
				IP:        strings.SplitN(ip, "/", 2)[0],
				Name:      iface.Name,
				Model:     iface.Vendor,
				MAC:       iface.MacAddress,
				SpeedGbps: int(iface.SpeedMbps / 1024),
			})
		}
	}

	// Add storage
	for _, d := range inventory.Disks {
		device := d.Path
		if d.ByPath != "" {
			device = d.ByPath
		}
		// missing WWNVendorExtension, WWNWithExtension
		disk := bmh_v1alpha1.Storage{
			Name:         device,
			HCTL:         d.Hctl,
			Model:        d.Model,
			SizeBytes:    bmh_v1alpha1.Capacity(d.SizeBytes),
			SerialNumber: d.Serial,
			WWN:          d.Wwn,
			Vendor:       d.Vendor,
			Rotational:   strings.EqualFold(d.DriveType, string(models.DriveTypeHDD)),
		}

		hardwareDetails.Storage = append(hardwareDetails.Storage, disk)
	}

	// Add the memory information in MebiByte
	if agent.Status.Inventory.Memory.PhysicalBytes > 0 {
		hardwareDetails.RAMMebibytes = int(conversions.BytesToMib(inventory.Memory.PhysicalBytes))
	}

	// Add CPU information
	hardwareDetails.CPU = bmh_v1alpha1.CPU{
		Flags:          inventory.Cpu.Flags,
		Count:          int(inventory.Cpu.Count),
		Model:          inventory.Cpu.ModelName,
		Arch:           inventory.Cpu.Architecture,
		ClockMegahertz: bmh_v1alpha1.ClockSpeed(inventory.Cpu.ClockMegahertz),
	}

	// BMH has a `virtual` field that the Agent does not have
	hardwareDetails.SystemVendor = bmh_v1alpha1.HardwareSystemVendor{
		Manufacturer: inventory.SystemVendor.Manufacturer,
		ProductName:  inventory.SystemVendor.ProductName,
		SerialNumber: inventory.SystemVendor.SerialNumber,
	}

	// Add hostname
	if agent.Spec.Hostname != "" {
		hardwareDetails.Hostname = agent.Spec.Hostname
	} else {
		hardwareDetails.Hostname = inventory.Hostname
	}

	bytes, err := json.Marshal(hardwareDetails)
	if err != nil {
		return reconcileError{err: err}
	}

	setAnnotation(&bmh.ObjectMeta, BMH_HARDWARE_DETAILS_ANNOTATION, string(bytes))
	log.Debugf("Agent Inventory reconciled to BMH \n %v \n %v", agent, bmh)
	return reconcileComplete{stop: true}

}

func agentIsUnbindingPendingUserAction(agent *aiv1beta1.Agent) bool {
	boundCondition := conditionsv1.FindStatusCondition(agent.Status.Conditions, aiv1beta1.BoundCondition)
	return boundCondition != nil && boundCondition.Reason == aiv1beta1.UnbindingPendingUserActionReason
}

// Ask BMH to reboot the host if the agent is unbound after installation
//
// By re-attaching the BMH and clearing the Image field on it, BMAC will clear
// the Image data to force the boot from ISO
func reconcileUnboundAgent(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, converged bool) reconcileResult {
	log.Debugf("Started unbound agent reconcile")

	if !converged {
		// proceed with BMH unbind only when the detached annotation is in place (which means that we have not dealt with this case before)
		if _, isDetached := bmh.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]; !isDetached {
			log.Debugf("Skipping Unbound Agent reconcile for bmh %v", bmh)
			return reconcileComplete{}
		}

		// re-attach the bmh and clear the ISO url to force ironic image refresh
		// and re-conciliation of BMH and agent. Also, clear the hw details just
		// in case. They will be regenerated in the reconciles following the agent's
		// reboot
		delete(bmh.ObjectMeta.Annotations, BMH_DETACHED_ANNOTATION)
		delete(bmh.ObjectMeta.Annotations, BMH_PAUSED_ANNOTATION)
		delete(bmh.ObjectMeta.Annotations, BMH_HARDWARE_DETAILS_ANNOTATION)
		delete(bmh.Annotations, BMH_SPOKE_CREATED_ANNOTATION)
		bmh.Spec.Image = nil

		log.Infof("Unbound agent reconciled to BMH")
		return reconcileComplete{stop: true}
	}

	// for converged flow we need to orchestrate deprovisioning the host
	var stop bool
	switch bmh.Status.Provisioning.State {
	case bmh_v1alpha1.StateProvisioned:
		// unset customDeploy to initiate deprovisioning
		if bmh.Spec.CustomDeploy != nil {
			log.Info("deprovisioning BMH")
			bmh.Spec.CustomDeploy = nil
		}
		stop = true
	case bmh_v1alpha1.StateDeprovisioning:
		// wait for deprovision to finish before resetting customDeploy
		stop = true
	}

	// always want the host attached if it's still unbinding pending user action
	if _, ok := bmh.GetAnnotations()[BMH_DETACHED_ANNOTATION]; ok {
		log.Info("removing BMH detached and paused annotations")
		delete(bmh.Annotations, BMH_DETACHED_ANNOTATION)
		delete(bmh.Annotations, BMH_PAUSED_ANNOTATION)
	}
	// Clear annotations that are not relevant after the host is removed from an installed cluster
	if _, ok := bmh.GetAnnotations()[BMH_HARDWARE_DETAILS_ANNOTATION]; ok {
		log.Info("removing BMH hardware details annotation")
		delete(bmh.Annotations, BMH_HARDWARE_DETAILS_ANNOTATION)
	}

	if _, ok := bmh.GetAnnotations()[BMH_SPOKE_CREATED_ANNOTATION]; ok {
		log.Info("removing BMH spoke created annotation")
		delete(bmh.Annotations, BMH_SPOKE_CREATED_ANNOTATION)
	}

	return reconcileComplete{stop: stop}
}

// Utility to verify whether a BMH should be reconciled based on the InfraEnv
//
// This function verifies the following things:
//
// 1. InfraEnv exists
// 2. InfraEnv's ISODownloadURL exists
// 3. The BMH.Spec.URL is the same to the InfraEnv's ISODownload URL
// 4. The InfraEnv's ISO is at least 60 seconds old
//
// If all the checks above are true, then the reconcile won't happen
// and the reconcileBMH function will return.
//
// It is only consulted from reconcileBMH; the InfraEnv event mapper
// intentionally enqueues all labelled hosts.
//
// The function returns 2 booleans, time.Duration and a string:
//
// 1. Should we proceed with the BMH's reconcile
// 2. Should the full `Reconcile` stop as well
// 3. If requeueing is needed, for how long should we back off
// 4. If reconciling should not continue, a reason that will be printed in the log
//
// TODO: This function should return `reconcileResult` or some other interface suitable
//
//	to contain multiple informations instead of a bunch of variables that are later on
//	separately interpreted.
func shouldReconcileBMH(bmh *bmh_v1alpha1.BareMetalHost, infraEnv *aiv1beta1.InfraEnv) (bool, bool, time.Duration, string) {
	// This is a separate check because an existing
	// InfraEnv with an empty ISODownloadURL means the
	// global `Reconcile` function should also return
	// as there is nothing left to do for it. Note that we
	// do not have to explicitly requeue here. As soon as
	// the InfraEnv gets its ISO, reconciliation will be
	// triggered because of the watcher on the InfraEnv CR.
	if infraEnv.Status.ISODownloadURL == "" {
		return false, true, 0, "InfraEnv corresponding to the BMH has no image URL available."
	}

	// The Image URL exists and InfraEnv's URL has not changed
	// nothing else to do.
	if bmh.Spec.Image != nil && bmh.Spec.Image.URL == infraEnv.Status.ISODownloadURL {
		return false, false, 0, "BMH and InfraEnv images are in sync. Nothing to update."
	}

	// The image has been created sooner than the specified cooldown period
	imageTime := infraEnv.Status.CreatedTime.Time.Add(InfraEnvImageCooldownPeriod)
	if imageTime.After(time.Now()) {
		return false, false, time.Until(imageTime), "InfraEnv image is too recent. Requeuing and retrying again soon."
	}

	return true, false, 0, ""
}

func (r *BMACReconciler) findInfraEnvForBMH(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) (*aiv1beta1.InfraEnv, error) {
	for ann, value := range bmh.Labels {
		log.Debugf("BMH label %s value %s", ann, value)

		// Find the `BMH_INFRA_ENV_LABEL`, get the infraEnv configured in it
		// and copy the ISO Url from the InfraEnv to the BMH resource.
		if ann == BMH_INFRA_ENV_LABEL {
			infraEnv := &aiv1beta1.InfraEnv{}

			log.Debugf("Loading InfraEnv %s", value)
			if err := r.Get(ctx, types.NamespacedName{Name: value, Namespace: bmh.Namespace}, infraEnv); err != nil {
				log.WithError(err).Errorf("failed to get infraEnv resource %s/%s", bmh.Namespace, value)
				return nil, client.IgnoreNotFound(err)
			}

			return infraEnv, nil
		}
	}

	return nil, nil
}

// Reconcile the `BareMetalHost` resource
//
// This reconcile step sets the Image.URL value in the `BareMetalHost`
// spec by copying it from the `InfraEnv` referenced in the resource's
// labels. If the previous action succeeds, this step will also set the
// BMH_INSPECT_ANNOTATION to disabled on the BareMetalHost.
//
// The above changes will be done only if the ISODownloadURL value has already
// been set in the `InfraEnv` resource and the Image.URL value has not been
// set in the `BareMetalHost`
func (r *BMACReconciler) reconcileBMH(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent, infraEnv *aiv1beta1.InfraEnv) reconcileResult {
	log.Debugf("Started reconcileBMH")
	log.Debugf("BMH value %v", bmh)

	// Stop `Reconcile` if BMH does not have an InfraEnv.
	if infraEnv == nil {
		return reconcileComplete{stop: true}
	}

	// A detached BMH is considered to be unmanaged by the hub
	// cluster and, therefore, BMAC reconciles on this BMH should
	// not happen.
	//
	// User is expected to remove the `detached` annotation manually
	// to bring this BMH back into the pool of reconciled BMH resources.
	if metav1.HasAnnotation(bmh.ObjectMeta, BMH_DETACHED_ANNOTATION) {
		log.Debugf("Stopped reconcileBMH because it has been detached")
		return reconcileComplete{}
	}

	// in case of converged flow set the custom deploy instead of the annotations
	if r.ConvergedFlowEnabled {
		if bmh.Spec.CustomDeploy == nil || bmh.Spec.CustomDeploy.Method != ASSISTED_DEPLOY_METHOD {
			// Before setting customDeploy, verify the PreprovisioningImage has been
			// updated by the assisted-service PPI controller with the correct ISO.
			// Without this check, BMO may use its own IPA image (previously set on
			// the PPI) to boot the host, causing the deploy step to fail and
			// requiring an extra reboot cycle.
			ppi := &bmh_v1alpha1.PreprovisioningImage{}
			ppiKey := types.NamespacedName{Name: bmh.Name, Namespace: bmh.Namespace}
			if err := r.Get(ctx, ppiKey, ppi); err != nil {
				if !k8serrors.IsNotFound(err) {
					return reconcileError{err: err}
				}
				log.Debug("PreprovisioningImage not found, waiting for it to be created")
				return reconcileComplete{stop: true}
			}
			readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(bmh_v1alpha1.ConditionImageReady))
			if readyCondition == nil || readyCondition.Status != metav1.ConditionTrue || readyCondition.Reason != aiv1beta1.InfraEnvAvailableReason {
				log.WithField("condition", readyCondition).Info("PreprovisioningImage is not ready with assisted-service image, waiting for update")
				return reconcileComplete{stop: true}
			}
			log.Infof("Updating BMH CustomDeploy to %s", ASSISTED_DEPLOY_METHOD)
			bmh.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{Method: ASSISTED_DEPLOY_METHOD}
		}
		return reconcileComplete{}
	}

	annotations := bmh.ObjectMeta.GetAnnotations()
	// Set the following parameters regardless of the state
	// of the InfraEnv and the BMH. There is no need for
	// inspection to happen out of assisted service's loop.
	if _, ok := annotations[BMH_INSPECT_ANNOTATION]; !ok {
		// Let's make sure inspection is disabled for BMH resources
		// that are associated with an agent-based deployment.
		//
		// Ideally, the user would do this while creating the BMH
		// we are just taking extra care that this is the case.
		setAnnotation(&bmh.ObjectMeta, BMH_INSPECT_ANNOTATION, "disabled")
	}

	if bmh.Spec.AutomatedCleaningMode != bmh_v1alpha1.CleaningModeDisabled {
		// Disable AutomatedCleaningMode if the converged flow is not enabled
		// since AutomatedCleaning requires IPA, but disabling the converged flow
		// disables IPA.
		bmh.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeDisabled
	}

	proceed, stopReconcileLoop, requeuePeriod, reason := shouldReconcileBMH(bmh, infraEnv)

	if !proceed {
		if requeuePeriod != 0 {
			log.Debugf("Requeuing reconcileBMH: %s", reason)
			return reconcileRequeue{requeueAfter: requeuePeriod}
		}
		log.Debugf("Stopping reconcileBMH: %s", reason)
		return reconcileComplete{stop: stopReconcileLoop}
	}

	// Set the bmh.Spec.Image field to nil if the BMH is in a non-ready state.
	// This will make sure that any existing image will be de-provisioned first
	// and, therefore, removed from Ironic's cache. The deprovision step is critical
	// to guarantee that Ironic will fetch the latest version of the image.
	if bmh.Status.Provisioning.State != bmh_v1alpha1.StateReady && bmh.Status.Provisioning.State != bmh_v1alpha1.StateAvailable {
		log.Infof("Removing BMH image field to trigger Ironic image refresh")
		bmh.Spec.Image = nil
		return reconcileComplete{stop: true}
	}

	log.Debugf("Setting attributes in BMH")
	// We'll just overwrite this at this point
	// since the nullness and emptyness checks
	// are done at the beginning of this function.
	bmh.Spec.Image = &bmh_v1alpha1.Image{}
	liveIso := "live-iso"
	bmh.Spec.Online = true
	bmh.Spec.Image.URL = infraEnv.Status.ISODownloadURL
	bmh.Spec.Image.DiskFormat = &liveIso

	log.Infof("Image URL has been set in the BMH")
	return reconcileComplete{stop: true}
}

// Reconcile the `BareMetalHost` resource on the spoke cluster
//
// Baremetal-operator in the hub cluster creates a host using the live-iso feature. To add this host as a node
// to an existing spoke cluster, the following things need to be done:
// - Check cluster deployment to see if day2 flow needs to be triggered.
// - Get the kubeconfig client from secret data
// - Creates a new Machine
// - Create BMH with externallyProvisioned set to true and set the newly created machine as ConsumerRef
// BMH_HARDWARE_DETAILS_ANNOTATION is needed for auto approval of the CSR.
func (r *BMACReconciler) reconcileDay2SpokeBMH(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) reconcileResult {
	if metav1.HasAnnotation(bmh.ObjectMeta, BMH_SPOKE_CREATED_ANNOTATION) {
		log.Debugf("Stopped reconcileDay2SpokeBMH because it has already been created")
		return reconcileComplete{}
	}
	cd, installed, err := r.getClusterDeploymentAndCheckIfInstalled(ctx, log, agent)
	if err != nil {
		return reconcileError{err: err}
	}
	if !installed {
		log.Debugf("Skipping spoke BareMetalHost reconcile for agent %s/%s since it's not day2.", agent.Name, agent.Namespace)
		return reconcileComplete{}
	}

	key := types.NamespacedName{
		Namespace: agent.Spec.ClusterDeploymentName.Namespace,
		Name:      getClusterDeploymentAdminKubeConfigSecretName(cd),
	}
	isNonePlatform, propagateError, err := isNonePlatformCluster(ctx, r.Client, cd)
	if err != nil {
		log.WithError(err).Errorf("Failed to determine if platform is none for cluster deployment %s/%s", cd.Namespace, cd.Name)
		// In case ACI reference doesn't exist or ACI not found do not reconcile again since such a change in these will trigger BMH reconciliation
		// In all other cases propagate the error
		if propagateError {
			return reconcileError{err: err}
		}
		return reconcileComplete{}
	}
	if isNonePlatform {
		// If none platform do not attempt to create spoke BMH
		return reconcileComplete{}
	}
	skipSpokeBMH, err := isBaremetalPlatformWithoutMAPI(ctx, r.Client, r.Installer, cd)
	if err != nil {
		log.WithError(err).Errorf("Failed to determine if cluster deployment %s/%s is baremetal platform without MAPI capability", cd.Namespace, cd.Name)
		if propagateError {
			return reconcileError{err: err}
		}
		return reconcileComplete{}
	}
	if skipSpokeBMH {
		log.Debugf("Skipping spoke BareMetalHost creation for agent %s/%s since it's baremetal platform without MAPI capability", agent.Name, agent.Namespace)
		return reconcileComplete{}
	}

	if !funk.ContainsString([]string{
		models.HostStatusInstalling,
		models.HostStatusInstallingInProgress,
		// MCS certificate reconciliation can stop a BMH reconcile before the
		// spoke BMH/Machine are created. The next reconcile may happen after the
		// Agent has joined the cluster; allow it to backfill the missing resources.
		models.HostStatusAddedToExistingCluster,
	}, agent.Status.DebugInfo.State) {
		log.Debugf("Agent status %q is not eligible to create the spoke BMH for %s on cluster %s", agent.Status.DebugInfo.State, bmh.Name, agent.Spec.ClusterDeploymentName.Name)
		return reconcileComplete{stop: false}
	}

	secret, err := getSecret(ctx, r.Client, r.APIReader, key)
	if err != nil {
		return reconcileError{err: err}
	}
	if err = ensureSecretIsLabelled(ctx, r.Client, secret, key); err != nil {
		return reconcileError{err: err}
	}

	spokeClient, err := r.getSpokeClient(cd, secret)
	if err != nil {
		log.WithError(err).Errorf("failed to create spoke kubeclient")
		return reconcileError{err: err}
	}

	checksum, url, err, stopReconcileLoop := r.getChecksumAndURL(ctx, spokeClient)
	if err != nil {
		log.WithError(err).Errorf("failed to get checksum and url value from master spoke machine")
		if stopReconcileLoop {
			log.Debug("Stopping reconcileDay2SpokeBMH")
			return reconcileComplete{stop: stopReconcileLoop}
		}
		return reconcileError{err: err}
	}

	machineNSName := types.NamespacedName{
		Name:      fmt.Sprintf("%s-%s", cd.Name, bmh.Name),
		Namespace: OPENSHIFT_MACHINE_API_NAMESPACE,
	}

	_, err = r.ensureSpokeBMH(ctx, log, spokeClient, bmh, machineNSName, agent)
	if err != nil {
		log.WithError(err).Errorf("failed to create or update spoke BareMetalHost")
		return reconcileError{err: err}
	}

	_, err = r.ensureSpokeMachine(ctx, log, spokeClient, bmh, cd, machineNSName, checksum, url, string(agent.Status.Role))
	if err != nil {
		log.WithError(err).Errorf("failed to create or update spoke Machine")
		return reconcileError{err: err}
	}

	setAnnotation(&bmh.ObjectMeta, BMH_SPOKE_CREATED_ANNOTATION, time.Now().String())
	return reconcileComplete{}
}

// Finds the installation disk based on the RootDeviceHints
func (r *BMACReconciler) findInstallationDiskID(devices []aiv1beta1.HostDisk, hints *bmh_v1alpha1.RootDeviceHints) string {
	if hints == nil {
		return ""
	}

	disks := make([]*models.Disk, len(devices))

	for i, dev := range devices {
		disks[i] = &models.Disk{
			Bootable:                dev.Bootable,
			ByID:                    dev.ByID,
			ByPath:                  dev.ByPath,
			ByPaths:                 dev.ByPaths,
			DriveType:               models.DriveType(strings.ToUpper(dev.DriveType)),
			Hctl:                    dev.Hctl,
			ID:                      dev.ID,
			InstallationEligibility: models.DiskInstallationEligibility{Eligible: dev.InstallationEligibility.Eligible},
			IoPerf:                  &models.IoPerf{SyncDuration: dev.IoPerf.SyncDurationMilliseconds},
			Model:                   dev.Model,
			Name:                    dev.Name,
			Path:                    dev.Path,
			Serial:                  dev.Serial,
			SizeBytes:               dev.SizeBytes,
			Smart:                   dev.Smart,
			Vendor:                  dev.Vendor,
			Wwn:                     dev.Wwn,
		}
	}

	acceptable := hostutil.GetAcceptableDisksWithHints(disks, hints)
	if len(acceptable) > 0 {
		return getDiskID(acceptable)
	}

	// If hints are provided but we did not find an eligible disk, we need to raise an error.
	// By no means we should pass empty disk ID, as that would mean that the o/installer can use
	// any of the available disks. This is counterintuitive for users providing rootDeviceHints
	// and may cause unexpected behaviour, e.g. wiping drive that must have its data preserved.
	// Because BMAC should not direcly modify Conditions on the Agent CR (it would be racing with
	// the Agent Reconciler), we let the assisted installer handle error caused by the incorrect
	// disk further in the process.
	return "/dev/not-found-by-hints"
}

// Given a list of acceptable disks,
// find the multipath disk ID, if it exists,
// otherwise return the ID of the first disk in the list.
func getDiskID(disks []*models.Disk) string {
	for _, disk := range disks {
		if strings.EqualFold(string(disk.DriveType), string(models.DriveTypeMultipath)) {
			return disk.ID
		}
	}
	return disks[0].ID
}

// Finds the agents related to this ClusterDeployment
//
// The ClusterDeployment <-> agent relation is one-to-many.
// This function returns all Agents whose ClusterDeploymentName name
// matches this ClusterDeployment's name.
func (r *BMACReconciler) findAgentsByClusterDeployment(ctx context.Context, clusterDeployment *hivev1.ClusterDeployment) []*aiv1beta1.Agent {
	agentList := aiv1beta1.AgentList{}
	err := r.Client.List(ctx, &agentList, client.MatchingLabels{AgentLabelClusterDeploymentNamespace: clusterDeployment.Namespace})
	if err != nil {
		return []*aiv1beta1.Agent{}
	}

	// There may be more than one Agent that maps to the same BMH
	// if the cluster deployment had previous failed installations.
	// Only the newest agent for each BMH is returned.
	bmhToAgentMap := map[string]*aiv1beta1.Agent{}
	for i, agent := range agentList.Items {
		if agent.Spec.ClusterDeploymentName == nil {
			continue
		}
		if agent.Spec.ClusterDeploymentName.Name != clusterDeployment.Name {
			continue
		}
		if bmhName, ok := agent.ObjectMeta.Labels[AGENT_BMH_LABEL]; ok {
			if existingAgent, ok := bmhToAgentMap[bmhName]; ok {
				// if there are two Agent with the same bmhName, return the newest
				if agent.ObjectMeta.CreationTimestamp.After(existingAgent.ObjectMeta.CreationTimestamp.Time) {
					bmhToAgentMap[bmhName] = &agentList.Items[i]
				}
			} else {
				bmhToAgentMap[bmhName] = &agentList.Items[i]
			}
		}
	}

	agents := []*aiv1beta1.Agent{}
	for _, agent := range bmhToAgentMap {
		agents = append(agents, agent)
	}

	return agents
}

// Finds the agents related to this BMH
//
// The BMH <-> agent relation should be one-to-one. This
// function returns the agent that matches the following
// criteria.
//
// An agent is only related to the BMH if it has an iface
// whose MacAddress matches the BootMACAddress set in the BMH.
//
// In the scenario where more than one Agent match the BootMACAdress
// from the BMH, this function will return the newest Agent. Using the
// CreationTimestamp is authoritative for this scenario because the
// newest agent will be the latest agent registered, and therefore the
// active one.
//
// `nil` will be returned if no agent matches
func (r *BMACReconciler) findAgent(ctx context.Context, bmh *bmh_v1alpha1.BareMetalHost) (*aiv1beta1.Agent, error) {
	agents, err := r.agentsByMAC(ctx, bmh)
	if err != nil {
		return nil, err
	}
	if len(agents) == 0 {
		return nil, nil
	}
	return agents[0], nil
}

// agentsByMAC lists Agents whose MAC addresses match the BMH's BootMACAddress,
// newest first.
func (r *BMACReconciler) agentsByMAC(ctx context.Context, bmh *bmh_v1alpha1.BareMetalHost) ([]*aiv1beta1.Agent, error) {
	agentList := aiv1beta1.AgentList{}
	if err := r.Client.List(ctx, &agentList, client.InNamespace(bmh.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list agents in namespace %s: %w", bmh.Namespace, err)
	}

	agents := []*aiv1beta1.Agent{}
	for i := range agentList.Items {
		for _, agentInterface := range agentList.Items[i].Status.Inventory.Interfaces {
			if agentInterface.MacAddress != "" && strings.EqualFold(bmh.Spec.BootMACAddress, agentInterface.MacAddress) {
				agents = append(agents, &agentList.Items[i])
				break
			}
		}
	}

	sort.Slice(agents, func(i, j int) bool {
		return agents[i].ObjectMeta.CreationTimestamp.After(agents[j].ObjectMeta.CreationTimestamp.Time)
	})

	return agents, nil
}

// findAttributableAgentExcept selects the newest MAC-matching Agent
// attributable to the BMH's claim (newest first by CreationTimestamp), which
// is not necessarily the newest match overall: an Agent owned by a different
// InfraEnv must never hide the attributed one from destructive deletion work.
// UIDs in excluded are skipped, allowing callers to re-select after a
// candidate was rejected. When the BMH carries no recorded claim, attribution
// is not required and the newest match is returned. A nil agent means no
// suitable Agent exists to act on.
func (r *BMACReconciler) findAttributableAgentExcept(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, excluded map[types.UID]struct{}) (*aiv1beta1.Agent, error) {
	agents, err := r.agentsByMAC(ctx, bmh)
	if err != nil {
		return nil, err
	}
	if excluded != nil {
		filtered := agents[:0]
		for _, agent := range agents {
			if _, skip := excluded[agent.UID]; skip {
				continue
			}
			filtered = append(filtered, agent)
		}
		agents = filtered
	}
	if !hasRecordedBMHClaim(bmh) {
		if len(agents) == 0 {
			return nil, nil
		}
		return agents[0], nil
	}
	for _, agent := range agents {
		attributed, err := r.agentAttributedForBMHDeletion(ctx, log, agent, bmh)
		if err != nil {
			return nil, err
		}
		if attributed {
			return agent, nil
		}
	}
	return nil, nil
}

// Find `BareMetalHost` resources that match an agent
//
// Only `BareMetalHost` resources that match one of the Agent's
// MAC addresses will be returned.
func (r *BMACReconciler) findBMHByAgent(ctx context.Context, agent *aiv1beta1.Agent) (*bmh_v1alpha1.BareMetalHost, error) {
	bmhList := bmh_v1alpha1.BareMetalHostList{}
	err := r.Client.List(ctx, &bmhList, client.InNamespace(agent.Namespace))
	if err != nil {
		return nil, err
	}

	for _, bmh := range bmhList.Items {
		for _, agentInterface := range agent.Status.Inventory.Interfaces {
			if agentInterface.MacAddress != "" && strings.EqualFold(bmh.Spec.BootMACAddress, agentInterface.MacAddress) {
				return &bmh, nil
			}
		}
	}
	return nil, nil
}

// mapInfraEnvToBMH enqueues every BMH in the event's namespace that carries
// the InfraEnv's opt-in label. It deliberately does not consult the InfraEnv:
// the event object may be stale or already gone (a delete), and the label is
// what binds a host to an InfraEnv. ISO-readiness is not a prerequisite
// either — the reconcile path decides what to do with an unsynchronized
// selection. This fans out to every labelled host on every InfraEnv event
// and each reconcile performs an uncached InfraEnv read; that cost is the
// price of correctness on delete events, so keep the mapper simple.
func (r *BMACReconciler) mapInfraEnvToBMH(ctx context.Context, obj client.Object) []reconcile.Request {
	bmhList := &bmh_v1alpha1.BareMetalHostList{}
	if err := r.Client.List(ctx, bmhList, client.InNamespace(obj.GetNamespace()), client.MatchingLabels{BMH_INFRA_ENV_LABEL: obj.GetName()}); err != nil {
		r.Log.WithError(err).Errorf("failed to list BMHs for InfraEnv %s/%s", obj.GetNamespace(), obj.GetName())
		return []reconcile.Request{}
	}

	requests := make([]reconcile.Request, 0, len(bmhList.Items))
	for _, bmh := range bmhList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: bmh.Namespace,
				Name:      bmh.Name,
			},
		})
	}
	return requests
}

func (r *BMACReconciler) ensureSpokeBMH(ctx context.Context, log logrus.FieldLogger, spokeClient client.Client, bmh *bmh_v1alpha1.BareMetalHost, machineName types.NamespacedName, agent *aiv1beta1.Agent) (*bmh_v1alpha1.BareMetalHost, error) {
	bmhSpoke, mutateFn := r.newSpokeBMH(log, bmh, machineName, agent)
	if result, err := controllerutil.CreateOrUpdate(ctx, spokeClient, bmhSpoke, mutateFn); err != nil {
		return nil, err
	} else if result != controllerutil.OperationResultNone {
		log.Info("Spoke BareMetalHost created")
	}
	return bmhSpoke, nil
}

// get spokeMachineMaster and retrieve checksum , url to set into spokeMachineWorker
func (r *BMACReconciler) getChecksumAndURL(ctx context.Context, spokeClient client.Client) (string, string, error, bool) {
	var checksum, url string
	machineList := &machinev1beta1.MachineList{}
	err := spokeClient.List(ctx, machineList, client.MatchingLabels{MACHINE_TYPE: string(models.HostRoleMaster)})
	if err != nil {
		return checksum, url, err, false
	}
	//MGMT-10570 check that the master list is not empty before referencing it
	//Stop the reconciliation in this case because it is a fatal error
	if len(machineList.Items) == 0 {
		return checksum, url, errors.New("There are no machines with master label"), true
	}

	providerSpec := machineList.Items[0].Spec.ProviderSpec.Value
	if providerSpec == nil {
		return checksum, url, errors.New("master machine has nil ProviderSpec"), false
	}

	var providerSpecValueObj map[string]interface{}
	if err = json.Unmarshal(providerSpec.Raw, &providerSpecValueObj); err != nil {
		return checksum, url, err, false
	}

	imageRaw, ok := providerSpecValueObj["image"]
	if !ok || imageRaw == nil {
		return checksum, url, errors.New("master machine ProviderSpec missing 'image' field"), false
	}
	image, ok := imageRaw.(map[string]interface{})
	if !ok {
		return checksum, url, errors.New("master machine ProviderSpec 'image' field has unexpected type"), false
	}

	checksum, _ = image["checksum"].(string)
	url, _ = image["url"].(string)

	return checksum, url, nil, false
}

func (r *BMACReconciler) ensureSpokeMachine(ctx context.Context, log logrus.FieldLogger, spokeClient client.Client, bmh *bmh_v1alpha1.BareMetalHost, clusterDeployment *hivev1.ClusterDeployment, machineName types.NamespacedName, checksum, URL, role string) (*machinev1beta1.Machine, error) {
	machineSpoke, mutateFn := r.newSpokeMachine(bmh, clusterDeployment, machineName, checksum, URL, role)
	if result, err := controllerutil.CreateOrUpdate(ctx, spokeClient, machineSpoke, mutateFn); err != nil {
		return nil, err
	} else if result != controllerutil.OperationResultNone {
		log.Info("Spoke Machine created")
	}
	return machineSpoke, nil
}

// Get MCS cert from the spoke cluster, encode it and add it to BMH
// To increase the capacity of the spoke cluster on day2, while adding day2 nodes to the spoke cluster,
// we need to pull the MCS certificate from the spoke cluster and inject it as part of the ignition config
// before the node boots so that there is no failure due to Certificate signed by Unknown Authority
// Ref: https://access.redhat.com/solutions/4799921
func (r *BMACReconciler) ensureMCSCert(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) reconcileResult {
	cd, installed, err := r.getClusterDeploymentAndCheckIfInstalled(ctx, log, agent)
	if err != nil {
		return reconcileError{err: err}
	}
	if !installed {
		log.Debugf("Skipping spoke MCS cert for agent %s/%s since it's not day2.", agent.Name, agent.Namespace)
		return reconcileComplete{}
	}

	key := types.NamespacedName{
		Namespace: agent.Spec.ClusterDeploymentName.Namespace,
		Name:      getClusterDeploymentAdminKubeConfigSecretName(cd),
	}

	secret, err := getSecret(ctx, r.Client, r.APIReader, key)
	if err != nil {
		log.WithError(err).Errorf("failed to get secret %s", key)
		return reconcileError{err: err}
	}
	if err = ensureSecretIsLabelled(ctx, r.Client, secret, key); err != nil {
		return reconcileError{err: err}
	}

	spokeClient, err := r.getSpokeClient(cd, secret)
	if err != nil {
		log.WithError(err).Errorf("failed to create spoke kubeclient")
		return reconcileError{err: err}
	}

	MCSCert, ignitionWithMCSCert, err := r.createIgnitionWithMCSCert(ctx, spokeClient)
	if err != nil {
		log.WithError(err).Errorf("failed to create ignition with mcs cert")
		return reconcileError{err: err}
	}
	bmhAnnotations := bmh.ObjectMeta.GetAnnotations()
	userIgnition, ok := bmhAnnotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]

	// check if bmh already has MCS cert in it
	if strings.Contains(userIgnition, MCSCert) {
		log.Debug("BMH already has MCS cert set")
		return reconcileComplete{}
	}

	// User has set ignition via annotation
	if ok {
		log.Debug("User has set ignition via annotation")
		res, err := ignition.MergeIgnitionConfig([]byte(ignitionWithMCSCert), []byte(userIgnition))
		if err != nil {
			log.WithError(err).Errorf("Error while merging the ignitions")
			return reconcileError{err: err}
		}
		setAnnotation(&bmh.ObjectMeta, BMH_AGENT_IGNITION_CONFIG_OVERRIDES, res)
	} else {
		log.Debug("User has not set ignition via annotation so we set the annotation with ignition containing MCS cert from spoke cluster")
		setAnnotation(&bmh.ObjectMeta, BMH_AGENT_IGNITION_CONFIG_OVERRIDES, ignitionWithMCSCert)
	}
	log.Info("MCS certificate injected")
	return reconcileComplete{stop: true}
}

func (r *BMACReconciler) createIgnitionWithMCSCert(ctx context.Context, spokeClient client.Client) (string, string, error) {
	configMap := &corev1.ConfigMap{}
	var encodedMCSCrt, ignitionWithMCSCert string
	var certData string

	// MCS CA certificate lookup. In OCP 4.19, the MCO introduced a cert controller
	// that manages machine-config-server-ca separately from kube-system/root-ca.
	// When a pre-4.19 cluster upgrades to 4.19+, the cert controller creates
	// machine-config-server-ca with a new CA, but kube-system/root-ca is not
	// updated, causing them to diverge. We read machine-config-server-ca first
	// since it is the authoritative source for the MCS TLS certificate CA.
	// Fallbacks:
	// - kube-system/root-ca: pre-4.19 clusters where machine-config-server-ca does not exist
	// - openshift-config/kube-root-ca or kube-root-ca.crt: Hypershift hosted clusters
	type caSource struct {
		namespace string
		name      string
		key       string
	}
	sources := []caSource{
		{"openshift-machine-config-operator", "machine-config-server-ca", MCS_CA_BUNDLE_NAME},
		{"kube-system", "root-ca", MCS_CERT_NAME},
	}
	for _, hs := range kubeRootCAHypershiftNames {
		sources = append(sources, caSource{"openshift-config", hs, MCS_CERT_NAME})
	}

	var err error
	for _, src := range sources {
		key := types.NamespacedName{
			Namespace: src.namespace,
			Name:      src.name,
		}
		if err = spokeClient.Get(ctx, key, configMap); err == nil {
			certData = strings.TrimSpace(configMap.Data[src.key])
			break
		}
		// Only try the next source if the configmap doesn't exist.
		// fail fast on other errors
		if !k8serrors.IsNotFound(err) {
			return encodedMCSCrt, ignitionWithMCSCert, err
		}
	}
	if err != nil {
		return encodedMCSCrt, ignitionWithMCSCert, err
	}
	if len(certData) == 0 {
		return encodedMCSCrt, ignitionWithMCSCert, fmt.Errorf("ConfigMap %s/%s does not contain CA certificate data", configMap.Namespace, configMap.Name)
	}
	if err = validations.ValidatePEMCertificateBundle(certData); err != nil {
		return encodedMCSCrt, ignitionWithMCSCert, fmt.Errorf("ConfigMap %s/%s contains invalid CA certificate data: %w", configMap.Namespace, configMap.Name, err)
	}
	encodedMCSCrt = base64.StdEncoding.EncodeToString([]byte(certData))
	ignitionWithMCSCert, err = r.formatMCSCertificateIgnition(encodedMCSCrt)
	if err != nil {
		return encodedMCSCrt, ignitionWithMCSCert, fmt.Errorf("Failed to create ignition string with MCS cert")
	}
	return encodedMCSCrt, ignitionWithMCSCert, nil
}

func (r *BMACReconciler) newSpokeBMH(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, machineName types.NamespacedName, agent *aiv1beta1.Agent) (*bmh_v1alpha1.BareMetalHost, controllerutil.MutateFn) {
	bmhSpoke := &bmh_v1alpha1.BareMetalHost{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bmh.Name,
			Namespace: OPENSHIFT_MACHINE_API_NAMESPACE,
		},
	}
	mutateFn := func() error {
		// inspection must be disabled when providing hardware details
		// ensure it is always disabled even for converged
		setAnnotation(&bmhSpoke.ObjectMeta, BMH_INSPECT_ANNOTATION, "disabled")
		bmhSpoke.Spec = bmh.Spec
		// remove the credentials from the spoke's Spec so
		// that BMO will set the status to unmanaged
		bmhSpoke.Spec.BMC = bmh_v1alpha1.BMCDetails{}
		bmhSpoke.Spec.Image = bmh.Spec.Image
		bmhSpoke.Spec.ConsumerRef = &corev1.ObjectReference{
			APIVersion: machinev1beta1.SchemeGroupVersion.String(),
			Kind:       "Machine",
			Name:       machineName.Name,
			Namespace:  machineName.Namespace,
		}

		// HardwareDetails annotation needs a special case. The annotation gets removed once it's consumed by the baremetal operator
		// and data is copied to the bmh status. So we are reconciling the annotation from the agent status inventory.
		// If HardwareDetails annotation is already copied from hub bmh.annotation above, this won't overwrite it.
		if _, err := r.reconcileAgentInventory(log, bmhSpoke, agent).Result(); err != nil {
			return err
		}
		return nil
	}

	return bmhSpoke, mutateFn
}

func (r *BMACReconciler) newSpokeMachine(bmh *bmh_v1alpha1.BareMetalHost, clusterDeployment *hivev1.ClusterDeployment, machineName types.NamespacedName, checksum, URL, role string) (*machinev1beta1.Machine, controllerutil.MutateFn) {
	machine := &machinev1beta1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName.Name,
			Namespace: machineName.Namespace,
		},
	}
	mutateFn := func() error {
		setAnnotation(&machine.ObjectMeta, BMH_ANNOTATION, fmt.Sprintf("%s/%s", OPENSHIFT_MACHINE_API_NAMESPACE, bmh.Name))

		providerSpecValueFormat := `{
						"apiVersion": "{{.BMH_API_VERSION}}",
						"kind": "BareMetalMachineProviderSpec",
						"image": {
						"checksum": "{{.CHECKSUM}}",
						"url": "{{.URL}}"
						}}`

		tmpl, err := template.New("valueString").Parse(providerSpecValueFormat)
		if err != nil {
			return err
		}
		buf := &bytes.Buffer{}
		var providerSpecValue = map[string]interface{}{
			"BMH_API_VERSION": BMH_API_VERSION,
			"CHECKSUM":        checksum,
			"URL":             URL,
		}
		if err = tmpl.Execute(buf, providerSpecValue); err != nil {
			return err
		}

		machine.Spec = machinev1beta1.MachineSpec{
			ProviderSpec: machinev1beta1.ProviderSpec{
				Value: &runtime.RawExtension{
					Raw: buf.Bytes(),
				},
			},
		}

		// Setting the same labels as the rest of the machines in the spoke cluster
		machine.Labels = AddLabel(machine.Labels, machinev1beta1.MachineClusterIDLabel, clusterDeployment.Name)
		machine.Labels = AddLabel(machine.Labels, MACHINE_ROLE, role)
		machine.Labels = AddLabel(machine.Labels, MACHINE_TYPE, role)
		return nil
	}

	return machine, mutateFn
}

func (r *BMACReconciler) getSpokeClient(clusterDeployment *hivev1.ClusterDeployment,
	secret *corev1.Secret) (client.Client, error) {
	var err error
	// We only set `spokeClient` during tests. Do not
	// set it as it would cache the client, which would
	// make the reconcile useless to manage multiple spoke
	// clusters.
	if r.spokeClient != nil {
		return r.spokeClient, err
	}
	return r.SpokeK8sClientFactory.CreateFromSecret(clusterDeployment, secret)
}

// Returns a list of BMH ReconcileRequests for a given Agent
func (r *BMACReconciler) agentToBMHReconcileRequests(ctx context.Context, agent *aiv1beta1.Agent) []reconcile.Request {
	// No need to list all the `BareMetalHost` resources if the agent
	// already has the reference to one of them.
	if val, ok := agent.ObjectMeta.Labels[AGENT_BMH_LABEL]; ok {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Namespace: agent.Namespace,
			Name:      val,
		}}}
	}

	bmh, err := r.findBMHByAgent(ctx, agent)
	if bmh == nil || err != nil {
		return []reconcile.Request{}
	}

	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: bmh.Namespace,
		Name:      bmh.Name,
	}}}
}

func (r *BMACReconciler) SetupWithManager(mgr ctrl.Manager) error {
	mapAgentToBMH := func(ctx context.Context, a client.Object) []reconcile.Request {
		agent := &aiv1beta1.Agent{}

		if err := r.Get(ctx, types.NamespacedName{Name: a.GetName(), Namespace: a.GetNamespace()}, agent); err != nil {
			return []reconcile.Request{}
		}

		return r.agentToBMHReconcileRequests(ctx, agent)
	}

	mapClusterDeploymentToBMH := func(ctx context.Context, a client.Object) []reconcile.Request {
		clusterDeployment := &hivev1.ClusterDeployment{}

		if err := r.Get(ctx, types.NamespacedName{Name: a.GetName(), Namespace: a.GetNamespace()}, clusterDeployment); err != nil {
			return []reconcile.Request{}
		}

		// Don't queue any reconcile if the ClusterDeployment
		// has not been installed.
		if !clusterDeployment.Spec.Installed {
			return []reconcile.Request{}
		}

		reconcileRequests := []reconcile.Request{}
		agents := r.findAgentsByClusterDeployment(ctx, clusterDeployment)
		for _, agent := range agents {
			reconcileRequests = append(reconcileRequests, r.agentToBMHReconcileRequests(ctx, agent)...)
		}

		return reconcileRequests
	}

	mapPPItoBMH := func(ctx context.Context, a client.Object) []reconcile.Request {
		// PreprovisioningImage has the same name/namespace as its owning BMH
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Name:      a.GetName(),
				Namespace: a.GetNamespace(),
			},
		}}
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("baremetal-agent-controller").
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Config.MaxConcurrentReconciles}).
		For(&bmh_v1alpha1.BareMetalHost{}).
		Watches(&aiv1beta1.Agent{}, handler.EnqueueRequestsFromMapFunc(mapAgentToBMH)).
		Watches(&aiv1beta1.InfraEnv{}, handler.EnqueueRequestsFromMapFunc(r.mapInfraEnvToBMH)).
		Watches(&hivev1.ClusterDeployment{}, handler.EnqueueRequestsFromMapFunc(mapClusterDeploymentToBMH)).
		Watches(&bmh_v1alpha1.PreprovisioningImage{}, handler.EnqueueRequestsFromMapFunc(mapPPItoBMH)).
		Complete(r)
}

func (r *BMACReconciler) formatMCSCertificateIgnition(mcsCert string) (string, error) {
	var ignitionParams = map[string]string{
		"SOURCE": fmt.Sprintf("data:text/plain;charset=utf-8;base64,%s", mcsCert),
	}
	tmpl, err := template.New("nodeIgnition").Parse(certificateAuthoritiesIgnitionOverride)
	if err != nil {
		return "", err
	}
	buf := &bytes.Buffer{}
	if err = tmpl.Execute(buf, ignitionParams); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (r *BMACReconciler) getClusterDeploymentAndCheckIfInstalled(ctx context.Context, log logrus.FieldLogger, agent *aiv1beta1.Agent) (*hivev1.ClusterDeployment, bool, error) {
	if agent.Spec.ClusterDeploymentName == nil {
		log.Debugf("Agent is not bound yet")
		return nil, false, nil
	}

	clusterDeployment := &hivev1.ClusterDeployment{}

	cdKey := types.NamespacedName{
		Namespace: agent.Spec.ClusterDeploymentName.Namespace,
		Name:      agent.Spec.ClusterDeploymentName.Name,
	}
	var err error
	if err = r.Get(ctx, cdKey, clusterDeployment); err != nil {
		log.WithError(err).Errorf("failed to get clusterDeployment resource %s/%s", cdKey.Namespace, cdKey.Name)
		return clusterDeployment, false, err
	}

	// If the cluster is not installed yet, we can't get kubeconfig for the cluster yet.
	if !clusterDeployment.Spec.Installed {
		log.Debugf("ClusterDeployment %s/%s for agent is not installed yet", clusterDeployment.Namespace, clusterDeployment.Name)
		// If cluster is not Installed, wait until a reconcile is trigged by a ClusterDeployment watch event instead
		return clusterDeployment, false, err
	}
	return clusterDeployment, true, err
}

func (r *BMACReconciler) ensureBMHIsLabelled(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) reconcileResult {
	if !metav1.HasLabel(bmh.ObjectMeta, BackupLabel) {
		metav1.SetMetaDataLabel(&bmh.ObjectMeta, BackupLabel, BackupLabelValue)
		log.Infof("Added backup label to BMH %s/%s", bmh.Namespace, bmh.Name)
		return reconcileComplete{}
	}

	return reconcileComplete{}
}

func removeBMHDetachedAnnotation(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) {
	if v, ok := bmh.GetAnnotations()[BMH_DETACHED_ANNOTATION]; ok && isBMACDetachedAnnotation(bmh.GetAnnotations()) {
		log.Infof("removing BMH detached annotation (%q)", v)
		delete(bmh.GetAnnotations(), BMH_DETACHED_ANNOTATION)
	}
}

func removeBMHPausedAnnotation(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) {
	if v, ok := bmh.GetAnnotations()[BMH_PAUSED_ANNOTATION]; ok && isBMACPauseAnnotation(v) {
		log.Infof("removing BMH paused annotation (%q)", v)
		delete(bmh.GetAnnotations(), BMH_PAUSED_ANNOTATION)
	}
}

// shouldRemoveAgentOnDelete reports whether the BMH carries the
// remove-agent-and-node-on-delete annotation and converged flow is enabled.
func (r *BMACReconciler) shouldRemoveAgentOnDelete(bmh *bmh_v1alpha1.BareMetalHost) bool {
	_, has := bmh.GetAnnotations()[BMH_DELETE_ANNOTATION]
	return has && r.ConvergedFlowEnabled
}

func configureBMHForCleaning(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) {
	removeBMHDetachedAnnotation(log, bmh)
	removeBMHPausedAnnotation(log, bmh)

	if bmh.Spec.AutomatedCleaningMode != bmh_v1alpha1.CleaningModeMetadata {
		log.Infof("setting BMH cleaning mode to %s", bmh_v1alpha1.CleaningModeMetadata)
		bmh.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeMetadata
	}
}

// drainTargetKey identifies the Agent instance and the ClusterDeployment
// whose spoke API selects the node; the hostname is excluded because it can
// change independently of drain intent. Drain progress recorded for one
// target is never applied to another.
func drainTargetKey(agent *aiv1beta1.Agent) string {
	cdName := "none"
	if agent.Spec.ClusterDeploymentName != nil {
		cdName = agent.Spec.ClusterDeploymentName.Namespace + "/" + agent.Spec.ClusterDeploymentName.Name
	}
	return fmt.Sprintf("%s/%s@%s@%s", agent.Namespace, agent.Name, agent.UID, cdName)
}

// drainTargetCD extracts the ClusterDeployment component of a drain target
// key. The drain timeout budget resets only when that component changes;
// Agent re-registration under the same ClusterDeployment inherits the
// recorded budget so a flapping agent cannot postpone drain timeouts forever.
func drainTargetCD(key string) string {
	if i := strings.LastIndex(key, "@"); i >= 0 {
		return key[i+1:]
	}
	return ""
}

func (r *BMACReconciler) handleDrain(ctx context.Context, log logrus.FieldLogger, agent *aiv1beta1.Agent, bmh *bmh_v1alpha1.BareMetalHost) reconcileResult {
	// Drain progress recorded for one Agent must not satisfy another.
	currentDrainStatus := bmh.GetAnnotations()[BMH_NODE_DRAIN_STATUS_ANNOTATION]
	currentDrainTarget := bmh.GetAnnotations()[BMH_NODE_DRAIN_AGENT_ANNOTATION]
	drainTarget := drainTargetKey(agent)
	drainRelevant := currentDrainTarget != "" && currentDrainTarget == drainTarget

	// A change of target starts a fresh timeout budget, but only when the
	// ClusterDeployment component changed: Agent re-registration under the
	// same ClusterDeployment inherits the recorded budget so a flapping
	// agent cannot postpone drain timeouts forever. An absent recording is
	// left untouched: it carries no ownership of the start annotation.
	currentDrainCD := drainTargetCD(currentDrainTarget)
	drainCD := drainTargetCD(drainTarget)
	if currentDrainCD != "" && currentDrainCD != drainCD {
		delete(bmh.GetAnnotations(), BMH_NODE_DRAIN_START_ANNOTATION)
	}

	drainTimedOut, err := nodeDrainTimedout(bmh)
	if err != nil {
		message := fmt.Sprintf("failed to check node drain timeout: %s", err.Error())
		log.Error(message)
		setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, message)
		return reconcileComplete{stop: true}
	}

	if (currentDrainStatus == drainStatusSuccess || currentDrainStatus == drainStatusTimeout) && drainRelevant {
		return reconcileComplete{}
	}

	if drainTimedOut {
		log.Warn("Timed out waiting to drain node, continuing with deprovisioning")
		setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusTimeout)
		setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTarget)
		return reconcileComplete{}
	}

	// have not alredy succeeded or timed out, run drain

	if _, present := bmh.GetAnnotations()[BMH_NODE_DRAIN_START_ANNOTATION]; !present {
		setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, time.Now().UTC().Truncate(time.Second).Format(time.RFC3339))
	}
	// Pin the target so subsequent retries keep the budget and the result.
	if bmh.GetAnnotations()[BMH_NODE_DRAIN_AGENT_ANNOTATION] != drainTarget {
		setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTarget)
	}

	requeue, err := r.drainAgentNode(ctx, log, agent)
	if err != nil {
		errString := fmt.Sprintf("failed to drain node: %s", err.Error())
		if currentDrainStatus != errString {
			setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, errString)
		}
		return reconcileError{err: err}
	}
	if requeue {
		if currentDrainStatus != drainStatusInProgress {
			setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusInProgress)
		}
		return reconcileRequeue{requeueAfter: 20 * time.Second}
	}

	setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess)
	setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTarget)
	return reconcileComplete{}
}

// nodeDrainTimedout returns true if the node drain should be skipped due to timout, false if draining should be run
func nodeDrainTimedout(bmh *bmh_v1alpha1.BareMetalHost) (bool, error) {
	annotations := bmh.GetAnnotations()
	timeoutValue, timeoutExists := annotations[BMH_NODE_DRAIN_TIMEOUT_ANNOTATION]
	startValue, startExists := annotations[BMH_NODE_DRAIN_START_ANNOTATION]

	if !startExists || !timeoutExists {
		return false, nil
	}

	drainTimeout, err := time.ParseDuration(timeoutValue)
	if err != nil {
		return false, err
	}
	firstTimeDrain, err := time.Parse(time.RFC3339, startValue)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	diff := now.Sub(firstTimeDrain)
	return diff.Seconds() >= drainTimeout.Seconds(), nil
}

func nodeUnreachable(node *corev1.Node) bool {
	if node == nil {
		return false
	}
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionUnknown
		}
	}
	return false
}

// Mostly taken from https://github.com/kubernetes-sigs/cluster-api/blob/539760a/internal/controllers/machine/machine_controller.go#L586
func (r *BMACReconciler) drainAgentNode(ctx context.Context, log logrus.FieldLogger, agent *aiv1beta1.Agent) (bool, error) {
	log = log.WithFields(logrus.Fields{
		"spoke_cluster_name":      agent.Spec.ClusterDeploymentName.Name,
		"spoke_cluster_namespace": agent.Spec.ClusterDeploymentName.Namespace,
	})
	log.Info("Draining agent node...")
	// get spoke connection
	spokeSecret, err := spokeKubeconfigSecret(ctx, log, r.Client, r.APIReader, agent.Spec.ClusterDeploymentName)
	if err != nil {
		log.WithError(err).Error("failed to get spoke kubeconfig secret")
		return false, err
	}

	clusterDeploymentKey := types.NamespacedName{
		Namespace: agent.Spec.ClusterDeploymentName.Namespace,
		Name:      agent.Spec.ClusterDeploymentName.Name,
	}
	clusterDeployment := &hivev1.ClusterDeployment{}
	err = r.Client.Get(ctx, clusterDeploymentKey, clusterDeployment)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			clusterDeployment = nil
			err = nil
		}
	}
	if err != nil {
		log.WithError(err).Error("failed to get cluster deployment")
		return false, err
	}
	client, clientset, err := r.SpokeK8sClientFactory.ClientAndSetFromSecret(clusterDeployment, spokeSecret)
	if err != nil {
		log.WithError(err).Error("failed to create spoke client")
		return false, err
	}

	nodeName := getAgentHostname(agent)
	node, err := client.GetNode(ctx, nodeName)
	if err != nil {
		log.WithError(err).Errorf("failed to get node %s", nodeName)
		return false, err
	}

	out := new(bytes.Buffer)
	drainHelper := &drain.Helper{
		Client:              clientset,
		Ctx:                 ctx,
		Force:               true,
		IgnoreAllDaemonSets: true,
		DeleteEmptyDirData:  true,
		GracePeriodSeconds:  -1,
		Timeout:             20 * time.Second,
		OnPodDeletionOrEvictionFinished: func(pod *corev1.Pod, usingEviction bool, err error) {
			verbStr := "Deleted"
			if usingEviction {
				verbStr = "Evicted"
			}
			if err != nil {
				log.Warnf("%s Pod %s/%s from Node %s, %s", verbStr, pod.Namespace, pod.Name, nodeName, err.Error())
				return
			}
			log.Infof("%s Pod %s/%s from Node %s", verbStr, pod.Namespace, pod.Name, nodeName)
		},
		Out:    out,
		ErrOut: out,
	}
	if nodeUnreachable(node) {
		// When the node is unreachable and some pods are not evicted for as long as this timeout, we ignore them.
		drainHelper.SkipWaitForDeleteTimeoutSeconds = 60 * 5 // 5 minutes
	}
	if err := r.Drainer.RunCordonOrUncordon(drainHelper, node, true); err != nil {
		log.WithError(err).Errorf("failed to cordon node %s: output: %s", nodeName, out)
		return false, fmt.Errorf("failed to cordon node %s: %w", nodeName, err)
	}
	if err := r.Drainer.RunNodeDrain(drainHelper, nodeName); err != nil {
		log.WithError(err).Warnf("failed to drain node %s within %d timeout", nodeName, drainHelper.Timeout)
		log.Debugf("node %s drain output: %s", nodeName, out)
		return true, nil
	}

	return false, nil
}

// Adding 'status' and 'paused' annotations to the BMH.
// This is required to ensure that the BMH is keeping its status
// (when moving the BMH to another hub).
// I.e. when the BMH is applied on another hub without we need
// the 'status' annotation to restore it by BMO.
// See BMO docs for more details: https://github.com/metal3-io/metal3-docs/blob/6a656b3eb195c1b09ba35fcad4d011c6cb02dbc2/docs/user-guide/src/bmo/status_annotation.md
func (r *BMACReconciler) addBMHStatusAndPausedAnnotations(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) reconcileResult {
	if bmh.ObjectMeta.Annotations == nil {
		bmh.ObjectMeta.Annotations = make(map[string]string)
	}

	if bmh.Status.OperationalStatus != bmh_v1alpha1.OperationalStatusDetached {
		// The BMH is not yet detached, thus we shouldn't pause it in this state
		// (since 'detached' OperationalStatus won't be saved in status annotation).
		return reconcileComplete{}
	}

	// Convert BMH status to a JSON string
	statusJson, err := json.Marshal(bmh.Status)
	if err != nil {
		return reconcileError{err: err}
	}
	desiredValue := string(statusJson)

	// Add 'status' annotation if missing
	currentValue, hasAnnotation := bmh.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION]
	if !hasAnnotation || currentValue != desiredValue {
		bmh.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION] = desiredValue
		log.Info("Added status annotation to BMH")
	}

	// Add 'paused' annotation if missing
	desiredValue = bmacAnnotationOwnerValue
	currentValue, hasAnnotation = bmh.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION]
	if !hasAnnotation || currentValue != desiredValue {
		bmh.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = desiredValue
		log.Info("Added paused annotation to BMH")
		return reconcileComplete{}
	}

	return reconcileComplete{}
}

// Removes 'paused' annotation for letting BMO to restore BMH's status (using the 'status' annotation).
func (r *BMACReconciler) removePausedAnnotation(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) reconcileResult {
	_, hasPausedAnnotation := bmh.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION]
	_, hasStatusAnnotation := bmh.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION]
	if hasPausedAnnotation && hasStatusAnnotation {
		delete(bmh.ObjectMeta.Annotations, BMH_PAUSED_ANNOTATION)
		log.Info("Removed paused annotation from BMH")
		return reconcileComplete{stop: true}
	}
	return reconcileComplete{}
}

// reconcileBMHStaleProvisioning detects and remediates the stale provisioning
// condition: the Agent has completed installation but the BMH is stuck in
// StateProvisioning because Ironic lost its connection to BMO before delivering
// the deploy-complete callback.
//
// The fix cannot simply patch BMH.status directly while Ironic still tracks the
// node — BMO would immediately overwrite the status on its next reconcile. We
// therefore force-detach first: BMO deletes the Ironic node entirely, then the
// live status patch to StateProvisioned is safe. When BMO next reconciles it
// calls Adopt(), finds the Ironic node re-created in "active", and completes
// without re-provisioning.
//
// A marker annotation (BMH_STALE_PROVISIONING_ANNOTATION) tracks the
// four-phase state machine across reconcile loops:
//
//  1. Detect stale status; set force-detach annotation + marker="remediating".
//  2. Wait for BMO to process the force-detach (OperationalStatus == "detached").
//  3. Patch BMH.status.provisioning.state to StateProvisioned via r.Status().Patch().
//  4. BMH exits StateProvisioning: remove the force-detach annotation (triggering
//     BMO re-attach) and, once OperationalStatus clears, remove the marker.
//     If an external actor already resolved the state, all annotations are cleaned
//     up in a single reconcile.
func (r *BMACReconciler) reconcileBMHStaleProvisioning(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, agent *aiv1beta1.Agent) reconcileResult {
	// Prechecks. If any condition is not satisfied and the marker is present,
	// clean up the marker and force-detach annotation rather than silently
	// no-oping — someone may have manually deleted or unbound the Agent while
	// remediation was in progress, and we must not leave stale annotations.
	precheckCleanup := func() reconcileResult {
		if metav1.HasAnnotation(bmh.ObjectMeta, BMH_STALE_PROVISIONING_ANNOTATION) {
			log.Infof("Stale provisioning remediation aborted: precheck no longer satisfied, cleaning up")
			delete(bmh.ObjectMeta.Annotations, BMH_STALE_PROVISIONING_ANNOTATION)
			if currentDetach, hasDetach := bmh.GetAnnotations()[BMH_DETACHED_ANNOTATION]; hasDetach && staleProvisioningDetachMatches(currentDetach) {
				delete(bmh.ObjectMeta.Annotations, BMH_DETACHED_ANNOTATION)
			}
		}
		return reconcileComplete{}
	}

	if !r.StaleProvisioningRemediationEnabled {
		return precheckCleanup()
	}

	if !r.ConvergedFlowEnabled || agent == nil {
		return precheckCleanup()
	}

	_, installed, err := r.getClusterDeploymentAndCheckIfInstalled(ctx, log, agent)
	if err != nil {
		return reconcileError{err: err}
	}
	if !installed {
		return precheckCleanup()
	}

	_, hasMarker := bmh.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION]

	// isStaleProvisioning == false: BMH is no longer stuck in StateProvisioning (or it never was).
	if !isStaleProvisioning(agent, bmh) {
		if !hasMarker {
			return reconcileComplete{}
		}

		// Retire the force-detach payload BMAC wrote during remediation; a
		// payload replaced by another actor is left untouched.
		if currentDetach, hasDetach := bmh.GetAnnotations()[BMH_DETACHED_ANNOTATION]; hasDetach && staleProvisioningDetachMatches(currentDetach) {
			delete(bmh.ObjectMeta.Annotations, BMH_DETACHED_ANNOTATION)
		}

		// Phase 4: BMO is still processing the detach (OperationalStatus still
		// "detached"). The detach annotation has been removed above to trigger
		// re-attach; wait one more reconcile for BMO to complete the re-import
		// before removing the marker and letting the pipeline continue.
		if bmh.Status.OperationalStatus == bmh_v1alpha1.OperationalStatusDetached {
			log.Debugf("Stale provisioning remediation phase 4: BMH no longer stale, waiting for BMO to clear OperationalStatus (currently %s)", bmh.Status.OperationalStatus)
			return reconcileComplete{stop: true}
		}

		// Remediation complete (or resolved externally). Remove the marker.
		log.Infof("Stale provisioning remediation complete, BMH state is now %s", bmh.Status.Provisioning.State)
		delete(bmh.ObjectMeta.Annotations, BMH_STALE_PROVISIONING_ANNOTATION)
		return reconcileComplete{}
	}

	// isStaleProvisioning == true: BMH is still stuck in StateProvisioning.

	if !hasMarker {
		// Fresh detection: check if another actor already set the detach annotation.
		if currentDetach, hasDetach := bmh.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]; hasDetach {
			log.Debugf("Stale provisioning detected but detach annotation already set by another actor (%s), skipping remediation", currentDetach)
			return reconcileComplete{}
		}
		// Phase 1: begin remediation — set force-detach so BMO deletes the Ironic
		// node, giving us a clean slate to patch the status without a race.
		log.Infof("Stale provisioning remediation phase 1: host installed but BMH stuck in %s, setting force-detach", bmh.Status.Provisioning.State)
		if bmh.ObjectMeta.Annotations == nil {
			bmh.ObjectMeta.Annotations = make(map[string]string)
		}
		bmh.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
		detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
		detachJson, err := json.Marshal(detachArg)
		if err != nil {
			return reconcileError{err: err}
		}
		bmh.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
		return reconcileComplete{stop: true}
	}

	// Marker is present from a previous reconcile loop.

	// Phase 2: waiting for BMO to process the force-detach.
	if bmh.Status.OperationalStatus != bmh_v1alpha1.OperationalStatusDetached {
		log.Debugf("Stale provisioning remediation phase 2: waiting for BMO to detach (OperationalStatus=%s)", bmh.Status.OperationalStatus)
		return reconcileComplete{stop: true}
	}

	// Phase 3: BMO has detached the node. Patch the live status to StateProvisioned.
	// The detach annotation is removed in the following reconcile (Phase 4) after the
	// API server confirms the status change, so the two writes stay in separate loops.
	//
	// Use a deep copy as the patch target so the deferred metadata patch (which tracks
	// the original bmh pointer) is not contaminated by the status field mutations or
	// the resourceVersion bump from r.Status().Patch() — both would cause a spurious
	// optimistic-lock conflict on the deferred write.
	bmhForStatusPatch := bmh.DeepCopy()
	statusPatch := client.MergeFromWithOptions(bmhForStatusPatch.DeepCopy(), client.MergeFromWithOptimisticLock{})
	bmhForStatusPatch.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
	bmhForStatusPatch.Status.Provisioning.CustomDeploy = bmh.Spec.CustomDeploy

	if err := r.Status().Patch(ctx, bmhForStatusPatch, statusPatch); err != nil {
		log.WithError(err).Warn("Stale provisioning remediation phase 3: failed to patch BMH status to provisioned")
		return reconcileError{err: err}
	}

	log.Infof("Stale provisioning remediation phase 3: successfully patched BMH status to provisioned")

	return reconcileComplete{stop: true}
}
