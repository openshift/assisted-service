package controllers

import (
	"context"
	"encoding/json"
	"fmt"

	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/sirupsen/logrus"
	"github.com/thoas/go-funk"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const infraEnvConsumerKind = "InfraEnv"

// infraEnvConsumerRef returns the canonical consumerRef used by BMAC to reserve
// a hub BMH on behalf of an InfraEnv instance.
func infraEnvConsumerRef(env *aiv1beta1.InfraEnv) *corev1.ObjectReference {
	return &corev1.ObjectReference{
		APIVersion: aiv1beta1.GroupVersion.String(),
		Kind:       infraEnvConsumerKind,
		Namespace:  env.Namespace,
		Name:       env.Name,
		UID:        env.UID,
	}
}

func recordedBMHClaimReceipt(ref *corev1.ObjectReference) string {
	return fmt.Sprintf("%s/%s@%s", ref.Namespace, ref.Name, ref.UID)
}

// hasRecordedBMHClaim reports whether bmh's consumerRef is verifiably a claim
// written by BMAC: canonical shape, same namespace as the host, and an exact
// match with the BMAC receipt annotation. It says nothing about whether the
// claim still matches the selected InfraEnv.
func hasRecordedBMHClaim(bmh *bmh_v1alpha1.BareMetalHost) bool {
	ref := bmh.Spec.ConsumerRef
	if ref == nil {
		return false
	}
	if ref.APIVersion != aiv1beta1.GroupVersion.String() ||
		ref.Kind != infraEnvConsumerKind ||
		ref.Name == "" ||
		ref.Namespace != bmh.Namespace ||
		ref.UID == "" ||
		ref.FieldPath != "" ||
		ref.ResourceVersion != "" {
		return false
	}
	receipt, ok := bmh.GetAnnotations()[BMH_CONSUMER_CLAIM_ANNOTATION]
	return ok && receipt == recordedBMHClaimReceipt(ref)
}

// hasActiveBMHClaim reports whether bmh carries a BMAC claim on env itself:
// a recorded claim whose UID matches a live (non-terminating) InfraEnv.
func hasActiveBMHClaim(bmh *bmh_v1alpha1.BareMetalHost, env *aiv1beta1.InfraEnv) bool {
	if !claimableInfraEnv(env) {
		return false
	}
	if !hasRecordedBMHClaim(bmh) {
		return false
	}
	ref := bmh.Spec.ConsumerRef
	return ref.Name == env.Name && ref.Namespace == env.Namespace && ref.UID == env.UID
}

// claimableInfraEnv reports whether env may be targeted by a new claim.
func claimableInfraEnv(env *aiv1beta1.InfraEnv) bool {
	return env != nil && env.UID != "" && env.DeletionTimestamp.IsZero()
}

// clearRecordedBMHClaim drops the consumer claim and receipt from bmh.
// Callers must only invoke it when hasRecordedBMHClaim(bmh) is true.
func clearRecordedBMHClaim(bmh *bmh_v1alpha1.BareMetalHost) {
	bmh.Spec.ConsumerRef = nil
	if annotations := bmh.GetAnnotations(); annotations != nil {
		delete(annotations, BMH_CONSUMER_CLAIM_ANNOTATION)
	}
}

// agentAttributedForBMHDeletion reports whether destructive Agent work may
// proceed while bmh is being deleted. When the recorded claim still matches
// a live selected InfraEnv, any InfraEnv owner reference on the Agent must
// agree with the claim (a foreign InfraEnv owner ref vetoes attribution).
// When the claimed InfraEnv is gone, terminating or replaced, at least one
// matching InfraEnv owner reference is required. An Agent that can't be
// attributed must be left alone. Read errors are propagated so callers retry
// instead of acting on a false absence; only a definitive answer authorizes
// skipping the work.
func (r *BMACReconciler) agentAttributedForBMHDeletion(ctx context.Context, log logrus.FieldLogger, agent *aiv1beta1.Agent, bmh *bmh_v1alpha1.BareMetalHost) (bool, error) {
	if agent == nil {
		return false, nil
	}
	if !hasRecordedBMHClaim(bmh) {
		// Absent a recorded claim there is nothing to attribute destructive
		// work to; refuse rather than authorize it by assumption.
		log.Warnf("Refusing destructive Agent work on BMH %s/%s without a recorded BMAC claim", bmh.Namespace, bmh.Name)
		return false, nil
	}
	claim := bmh.Spec.ConsumerRef
	ownerRefsAllMatch := true
	ownerRefsAnyMatch := false
	hasInfraEnvOwnerRef := false
	for _, owner := range agent.GetOwnerReferences() {
		if owner.Kind != infraEnvConsumerKind {
			continue
		}
		hasInfraEnvOwnerRef = true
		if owner.UID == claim.UID {
			ownerRefsAnyMatch = true
		} else {
			ownerRefsAllMatch = false
		}
	}
	// Confirm the current selection; read errors propagate so the caller
	// retries rather than authorizing work on an unconfirmed claim.
	target, err := r.confirmClaimTargetInfraEnv(ctx, bmh)
	if err != nil {
		return false, err
	}
	envLive := claimableInfraEnv(target) && target.UID == claim.UID
	if envLive {
		// A live selection confirms accountability of work targeting
		// it; any InfraEnv owner ref must agree with the claim.
		return !hasInfraEnvOwnerRef || ownerRefsAllMatch, nil
	}
	// Env is gone, terminating or replaced; fall back to owner-ref
	// evidence — at least one owner ref attaching the Agent to the
	// claimed instance is enough to attribute it.
	return ownerRefsAnyMatch, nil
}

// bmacEvidence reports whether the host carries private evidence that BMAC
// previously managed it: a recorded claim receipt or the BMAC finalizer.
// The shape-ambiguous BMO payloads (deleteAction delay, force) are only
// attributable to BMAC on such hosts.
func bmacEvidence(bmh *bmh_v1alpha1.BareMetalHost) bool {
	_, hasReceipt := bmh.GetAnnotations()[BMH_CONSUMER_CLAIM_ANNOTATION]
	return hasReceipt || funk.ContainsString(bmh.GetFinalizers(), BMH_FINALIZER_NAME)
}

// isBMACPauseAnnotation reports whether the pause annotation value is one
// BMAC writes.
func isBMACPauseAnnotation(v string) bool {
	return v == bmacAnnotationOwnerValue
}

// isBMACDetachedAnnotation reports whether annotations carry a detached
// value BMAC writes. The canonical force-detach payload is only
// attributable to BMAC when the stale-provisioning remediation marker is
// present (the way retireStaleProvisioningOnRelease treats it); a bare
// {"force":true} is indistinguishable from an operator-written payload.
func isBMACDetachedAnnotation(annotations map[string]string) bool {
	v, ok := annotations[BMH_DETACHED_ANNOTATION]
	if !ok {
		return false
	}
	args := bmh_v1alpha1.DetachedAnnotationArguments{}
	if err := json.Unmarshal([]byte(v), &args); err == nil {
		if args.DeleteAction == bmh_v1alpha1.DetachedDeleteActionDelay && !args.Force {
			return true
		}
		// The stale-provisioning remediation phase-1 payload — only
		// attributable to BMAC together with the remediation marker.
		if staleProvisioningDetachMatches(v) {
			_, hasMarker := annotations[BMH_STALE_PROVISIONING_ANNOTATION]
			return hasMarker
		}
		return false
	}
	return v == bmacAnnotationOwnerValue
}

// confirmClaimTargetInfraEnv resolves the InfraEnv selected by the BMH label
// using the uncached API reader so ownership decisions never rely on a stale
// cache. A nil result with a nil error means the host is unselected or the
// selected InfraEnv could not be found; read errors are propagated so callers
// retry instead of acting on a false absence.
func (r *BMACReconciler) confirmClaimTargetInfraEnv(ctx context.Context, bmh *bmh_v1alpha1.BareMetalHost) (*aiv1beta1.InfraEnv, error) {
	name := ""
	if bmh.Labels != nil {
		name = bmh.Labels[BMH_INFRA_ENV_LABEL]
	}
	if name == "" {
		return nil, nil
	}
	reader := uncachedReader(r.Client, r.APIReader)
	env := &aiv1beta1.InfraEnv{}
	if err := reader.Get(ctx, types.NamespacedName{Name: name, Namespace: bmh.Namespace}, env); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to confirm InfraEnv %s/%s for BMH %s/%s: %w", bmh.Namespace, name, bmh.Namespace, bmh.Name, err)
	}
	return env, nil
}

// prepareBMHClaim makes sure bmh is either reserved for this controller or
// left alone. It reports whether the reconcile may proceed with normal
// management work. Whenever the host is not reserved for us — foreign
// consumers, ended selections, absent or terminating InfraEnvs — it performs
// only the minimal BMAC-private bookkeeping cleanup and reports proceed=false
// so callers stop before touching workload fields, status, Agents or spoke
// clients. The BMH may still be mutated by this function; callers must
// re-initialize any deferred patch from the returned object.
func (r *BMACReconciler) prepareBMHClaim(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, env *aiv1beta1.InfraEnv) (*aiv1beta1.InfraEnv, bool, error) {
	if env != nil {
		log.Debugf("BMH %s/%s is selected for InfraEnv %s/%s per cached read; confirming via API reader", bmh.Namespace, bmh.Name, env.Namespace, env.Name)
	}
	target, err := r.confirmClaimTargetInfraEnv(ctx, bmh)
	if err != nil {
		return nil, false, err
	}

	if !bmh.DeletionTimestamp.IsZero() {
		return r.prepareBMHClaimForDeletion(ctx, log, bmh, target)
	}

	if hasRecordedBMHClaim(bmh) {
		if claimableInfraEnv(target) && target.UID == bmh.Spec.ConsumerRef.UID {
			return target, true, nil
		}
		log.Infof("Releasing BMAC claim on BMH %s/%s: selected InfraEnv is gone, terminating or replaced", bmh.Namespace, bmh.Name)
		return nil, false, r.releaseBMHClaim(ctx, log, bmh)
	}

	if target == nil || !claimableInfraEnv(target) {
		// Not selected, or selection gone, or terminating: nothing to
		// manage and nothing of ours to keep. Retire demonstrably
		// BMAC-private bookkeeping only.
		return nil, false, r.cleanupStaleBMACPrivateBookkeeping(ctx, log, bmh)
	}

	if bmh.Spec.ConsumerRef != nil {
		log.Warnf("BMH %s/%s is consumed by another consumer kind=%s namespace=%s name=%s; leaving it alone",
			bmh.Namespace, bmh.Name, bmh.Spec.ConsumerRef.Kind, bmh.Spec.ConsumerRef.Namespace, bmh.Spec.ConsumerRef.Name)
		// Foreign or unverifiable consumerRef: never clear or replace it.
		// Retire only BMAC-private receipt/finalizer with a version check.
		return nil, false, r.cleanupStaleBMACPrivateBookkeeping(ctx, log, bmh)
	}

	claimed, err := r.acquireBMHClaim(ctx, log, bmh, target)
	if err != nil {
		return nil, false, err
	}
	if !claimed {
		return nil, false, nil
	}
	return target, true, nil
}

// prepareBMHClaimForDeletion handles claims on a BMH that is being deleted.
// Deletion takes precedence over a vanished or relabelled InfraEnv: an
// existing claim is retained while finalization work is still pending, and
// released only once the claim has outlived the finalizer.
func (r *BMACReconciler) prepareBMHClaimForDeletion(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, target *aiv1beta1.InfraEnv) (*aiv1beta1.InfraEnv, bool, error) {
	if hasRecordedBMHClaim(bmh) {
		if funk.ContainsString(bmh.GetFinalizers(), BMH_FINALIZER_NAME) {
			// Retain the claim until finalization succeeds; the pipeline
			// runs deletion work only.
			return target, true, nil
		}
		// The claim survived a completed deletion; finish the terminal
		// metadata cleanup, then release.
		removeAgentOnDelete := r.shouldRemoveAgentOnDelete(bmh)
		return nil, false, r.releaseBMHClaimForDeletion(ctx, log, bmh, removeAgentOnDelete)
	}

	if bmh.Spec.ConsumerRef != nil {
		log.Warnf("BMH %s/%s is being deleted with a foreign consumerRef kind=%s namespace=%s name=%s; retiring BMAC-private bookkeeping only",
			bmh.Namespace, bmh.Name, bmh.Spec.ConsumerRef.Kind, bmh.Spec.ConsumerRef.Namespace, bmh.Spec.ConsumerRef.Name)
		return nil, false, r.cleanupStaleBMACPrivateBookkeeping(ctx, log, bmh)
	}

	if claimableInfraEnv(target) && funk.ContainsString(bmh.GetFinalizers(), BMH_FINALIZER_NAME) {
		// Legacy upgrade path: this controller used to manage the host
		// without recording a claim. Acquire one solely to finish the
		// existing cleanup; destructive Agent work is attributed to it. The
		// BMAC finalizer is required as evidence that this controller owes
		// pending deletion work — without it the host is not ours to finish.
		claimed, err := r.acquireBMHClaim(ctx, log, bmh, target)
		if err != nil {
			return nil, false, err
		}
		if !claimed {
			return nil, false, nil
		}
		return target, true, nil
	}

	log.Warnf("Skipping legacy BMH deletion cleanup for %s/%s: no live InfraEnv selection and no recorded claim; refusing to act on hardware or Agents", bmh.Namespace, bmh.Name)
	return nil, false, r.cleanupStaleBMACPrivateBookkeeping(ctx, log, bmh)
}

// acquireBMHClaim persists the BMAC reservation on bmh in a dedicated write
// that carries no workload changes. The claim takes effect only once the API
// server acknowledges the patch; bmh is updated in place with the returned
// resourceVersion.
func (r *BMACReconciler) acquireBMHClaim(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, env *aiv1beta1.InfraEnv) (bool, error) {
	base := bmh.DeepCopy()
	bmh.Spec.ConsumerRef = infraEnvConsumerRef(env)
	setAnnotation(&bmh.ObjectMeta, BMH_CONSUMER_CLAIM_ANNOTATION, recordedBMHClaimReceipt(bmh.Spec.ConsumerRef))

	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.Client.Patch(ctx, bmh, patch); err != nil {
		bmh.Spec.ConsumerRef = base.Spec.ConsumerRef
		bmh.ObjectMeta.Annotations = base.ObjectMeta.Annotations
		if k8serrors.IsNotFound(err) {
			// The host vanished between read and claim; nothing to manage.
			log.Infof("Stopping reconcile: BMH %s/%s disappeared before it could be claimed", bmh.Namespace, bmh.Name)
			return false, nil
		}
		return false, fmt.Errorf("failed to claim BMH %s/%s for InfraEnv %s/%s: %w", bmh.Namespace, bmh.Name, env.Namespace, env.Name, err)
	}
	log.Infof("Claimed BMH %s/%s for InfraEnv %s/%s", bmh.Namespace, bmh.Name, env.Namespace, env.Name)
	return true, nil
}

// staleProvisioningDetachMatches reports whether the detach annotation is the
// force-detach payload BMAC writes during stale-provisioning remediation
// (phase 1) and not a payload replaced by another controller.
func staleProvisioningDetachMatches(v string) bool {
	args := bmh_v1alpha1.DetachedAnnotationArguments{}
	if err := json.Unmarshal([]byte(v), &args); err != nil {
		return false
	}
	return args.Force && args.DeleteAction == ""
}

// retireStaleProvisioningOnRelease removes the remediation marker and the
// force-detach payload BMAC writes, only when both are still present in the
// exact values BMAC wrote. A detach payload replaced by another controller
// is left untouched.
func retireStaleProvisioningOnRelease(log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) {
	hasMarker := metav1.HasAnnotation(bmh.ObjectMeta, BMH_STALE_PROVISIONING_ANNOTATION)
	if !hasMarker {
		return
	}
	delete(bmh.ObjectMeta.Annotations, BMH_STALE_PROVISIONING_ANNOTATION)
	if v, ok := bmh.GetAnnotations()[BMH_DETACHED_ANNOTATION]; ok && staleProvisioningDetachMatches(v) {
		delete(bmh.Annotations, BMH_DETACHED_ANNOTATION)
	}
	log.Infof("Retired stale-provisioning remediation annotations on BMH %s/%s", bmh.Namespace, bmh.Name)
}

// releaseBMHClaim removes the BMAC reservation (ref and receipt) and this
// controller's finalizer from bmh in one version-checked write. Nothing else
// is touched besides BMAC's own stale-provisioning remediation marker and
// the force-detach payload it wrote, if any: image, power state, cleaning
// mode, foreign annotations and other finalizers are left alone. Callers
// must only invoke it when hasRecordedBMHClaim(bmh) is true.
func (r *BMACReconciler) releaseBMHClaim(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) error {
	base := bmh.DeepCopy()
	clearRecordedBMHClaim(bmh)
	controllerutil.RemoveFinalizer(bmh, BMH_FINALIZER_NAME)
	retireStaleProvisioningOnRelease(log, bmh)
	if v, ok := bmh.GetAnnotations()[BMH_PAUSED_ANNOTATION]; ok && isBMACPauseAnnotation(v) {
		// The pause is verifiably BMAC-written; retire it in the same
		// version-checked write so a released host is not stranded paused.
		delete(bmh.GetAnnotations(), BMH_PAUSED_ANNOTATION)
		log.Infof("Releasing reservation on host %s/%s: retired the BMAC-written paused annotation", bmh.Namespace, bmh.Name)
	}
	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.Client.Patch(ctx, bmh, patch); err != nil {
		bmh.Spec.ConsumerRef = base.Spec.ConsumerRef
		bmh.ObjectMeta.Annotations = base.ObjectMeta.Annotations
		bmh.ObjectMeta.Finalizers = base.ObjectMeta.Finalizers
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to release BMAC claim on BMH %s/%s: %w", bmh.Namespace, bmh.Name, err)
	}
	log.Infof("Released BMAC claim on BMH %s/%s", bmh.Namespace, bmh.Name)
	return nil
}

// releaseBMHClaimForDeletion performs the terminal cleanup for a BMH whose
// claim survived the deletion of the BMAC finalizer: it retires the paused
// (and, when deprovisioning the agent, detached) annotations and releases the
// claim in one version-checked write. The base snapshot must be taken before
// any mutation so the deletions are visible in the merged patch.
func (r *BMACReconciler) releaseBMHClaimForDeletion(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, removeAgentOnDelete bool) error {
	base := bmh.DeepCopy()
	terminalOwnedCleanup(log, bmh, removeAgentOnDelete)

	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.Client.Patch(ctx, bmh, patch); err != nil {
		bmh.Spec.ConsumerRef = base.Spec.ConsumerRef
		bmh.ObjectMeta.Annotations = base.ObjectMeta.Annotations
		bmh.ObjectMeta.Finalizers = base.ObjectMeta.Finalizers
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to retire BMAC claim on terminating BMH %s/%s: %w", bmh.Namespace, bmh.Name, err)
	}
	log.Infof("Retired BMAC claim on terminating BMH %s/%s", bmh.Namespace, bmh.Name)
	return nil
}

// cleanupStaleBMACPrivateBookkeeping removes only values this controller
// wrote — the consumer-claim receipt, this controller's finalizer, and (on
// a terminating host) its own pause/detach markers — never its consumerRef
// and never anything of a foreign consumer's. The pause/detach retirement
// only happens on an unclaimed terminating host and only for values BMAC
// itself writes. It is idempotent and a no-op when there is nothing of ours
// to retire.
func (r *BMACReconciler) cleanupStaleBMACPrivateBookkeeping(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) error {
	base := bmh.DeepCopy()
	dirty := false
	annotations := bmh.GetAnnotations()
	if annotations != nil {
		// Capture evidence before retiring the receipt: the receipt may be
		// the only remaining proof that this host was ever managed.
		evidence := bmacEvidence(bmh)
		if _, ok := annotations[BMH_CONSUMER_CLAIM_ANNOTATION]; ok {
			delete(annotations, BMH_CONSUMER_CLAIM_ANNOTATION)
			dirty = true
		}
		// A BMAC-written pause blocks the next consumer from provisioning;
		// retire it whenever we retire our own bookkeeping from a host
		// we previously managed (receipt or finalizer present).
		if v, ok := annotations[BMH_PAUSED_ANNOTATION]; ok && isBMACPauseAnnotation(v) && evidence {
			log.Infof("Retiring BMAC-written pause annotation on host %s/%s", bmh.Namespace, bmh.Name)
			delete(annotations, BMH_PAUSED_ANNOTATION)
			dirty = true
		}
		if !bmh.DeletionTimestamp.IsZero() && bmh.Spec.ConsumerRef == nil && evidence {
			// Unclaimed terminating host that BMAC previously managed: retire
			// BMAC's own detach markers so BMO can process the host's
			// deletion. The BMAC pause was already retired above (evidence
			// gate). Hosts without BMAC evidence are left entirely alone.
			if isBMACDetachedAnnotation(annotations) {
				delete(annotations, BMH_DETACHED_ANNOTATION)
				dirty = true
			}
		}
	}
	if funk.ContainsString(bmh.GetFinalizers(), BMH_FINALIZER_NAME) {
		controllerutil.RemoveFinalizer(bmh, BMH_FINALIZER_NAME)
		dirty = true
	}
	if !dirty {
		return nil
	}

	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.Client.Patch(ctx, bmh, patch); err != nil {
		bmh.ObjectMeta.Annotations = base.ObjectMeta.Annotations
		bmh.ObjectMeta.Finalizers = base.ObjectMeta.Finalizers
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to retire stale BMAC bookkeeping on BMH %s/%s: %w", bmh.Namespace, bmh.Name, err)
	}
	return nil
}
