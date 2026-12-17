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
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-openapi/swag"
	"github.com/iancoleman/strcase"
	metal3_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	configv1 "github.com/openshift/api/config/v1"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/controller/controllers/mirrorregistry"
	"github.com/openshift/assisted-service/internal/ignition"
	"github.com/openshift/assisted-service/internal/network"
	"github.com/openshift/assisted-service/internal/oc"
	"github.com/openshift/assisted-service/internal/versions"
	"github.com/openshift/assisted-service/models"
	logutil "github.com/openshift/assisted-service/pkg/log"
	"github.com/openshift/assisted-service/restapi/operations/installer"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/thoas/go-funk"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type imageConditionReason string

// setRebootPendingConditionStatus patches the PPI status, setting or clearing
// the RebootPending condition. No write happens when the condition already
// holds the requested value and message.
func (r *PreprovisioningImageReconciler) setRebootPendingConditionStatus(ctx context.Context, log logrus.FieldLogger, image *metal3_v1alpha1.PreprovisioningImage, url string, pending bool) error {
	current := meta.FindStatusCondition(image.Status.Conditions, string(rebootPendingCondition))
	if pending && current != nil && current.Status == metav1.ConditionTrue && current.Message == url {
		return nil
	}
	if !pending && current == nil {
		return nil
	}
	return r.patchImageStatus(ctx, log, image, func(img *metal3_v1alpha1.PreprovisioningImage) {
		setRebootPendingCondition(img, url, pending)
	})
}

// rebootPendingCondition tracks, durably on the PreprovisioningImage, that a
// BMH reboot is owed for the current image. The wait-for-claim path publishes
// nothing, but the condition survives the cooldown-driven status clearing, so
// a later claim can still trigger the reboot.
const rebootPendingCondition metal3_v1alpha1.ImageStatusConditionType = "RebootPending"

var (
	// errBMHRebootWaitForClaim reports that the host was not reserved at write
	// time; the reboot intent must be kept so a later claim can request it.
	errBMHRebootWaitForClaim = errors.New("bmh is not reserved for this controller; waiting for BMAC claim")
	// errBMHRebootIneligible reports that the host is not eligible for a
	// reboot (e.g. claimed by another consumer); the intent can be dropped.
	errBMHRebootIneligible = errors.New("bmh is not eligible for a reboot")
	// errPPIReplaced reports that the PreprovisioningImage changed under this
	// reconcile (deleted, replaced or being deleted). The InfraEnv is the only
	// selection whose disappearance mid-reconcile is treated as temporary
	// absence; the PPI cannot be "replaced under the same name" from this
	// controller's point of view of pending work, so callers treat the reboot
	// obligation for it as moot.
	errPPIReplaced = errors.New("preprovisioning image was deleted or replaced during the reconcile")

	// errInfraEnvReplaced reports that the InfraEnv was replaced under the
	// same name while the image change was being applied; the reconcile must
	// restart from a fresh read.
	errInfraEnvReplaced = errors.New("infraEnv was replaced during the reconcile")
)

func hasRebootPendingCondition(image *metal3_v1alpha1.PreprovisioningImage) bool {
	condition := meta.FindStatusCondition(image.Status.Conditions, string(rebootPendingCondition))
	return condition != nil && condition.Status == metav1.ConditionTrue
}

func setRebootPendingCondition(image *metal3_v1alpha1.PreprovisioningImage, url string, pending bool) {
	if pending {
		setImageCondition(image.GetGeneration(), &image.Status,
			rebootPendingCondition, metav1.ConditionTrue,
			imageConditionReason("RebootPending"), url)
		return
	}
	setImageCondition(image.GetGeneration(), &image.Status,
		rebootPendingCondition, metav1.ConditionFalse,
		imageConditionReason("RebootCompleted"), "")
}

const (
	BMH_REBOOT_ANNOTATION             = "reboot.metal3.io"
	BMH_REBOOT_FORCE_VALUE            = `{"force": true}`
	archMismatchReason                = "InfraEnvArchMismatch"
	PreprovisioningImageFinalizerName = "preprovisioningimage." + aiv1beta1.Group + "/ai-deprovision"
)

type PreprovisioningImageControllerConfig struct {
	// The default ironic agent image was obtained by running "oc adm release info --image-for=ironic-agent  quay.io/openshift-release-dev/ocp-release:4.11.0-fc.0-x86_64"
	BaremetalIronicAgentImage string `envconfig:"IRONIC_AGENT_IMAGE" default:"quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:d3f1d4d3cd5fbcf1b9249dd71d01be4b901d337fdc5f8f66569eb71df4d9d446"`
	// The default ironic agent image for arm architecture was obtained by running "oc adm release info --image-for=ironic-agent quay.io/openshift-release-dev/ocp-release@sha256:1b8e71b9bccc69c732812ebf2bfba62af6de77378f8329c8fec10b63a0dbc33c"
	// The release image digest for arm architecture was obtained from this link https://mirror.openshift.com/pub/openshift-v4/aarch64/clients/ocp-dev-preview/4.11.0-fc.0/release.txt
	BaremetalIronicAgentImageForArm string `envconfig:"IRONIC_AGENT_IMAGE_ARM" default:"quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cb0edf19fffc17f542a7efae76939b1e9757dc75782d4727fb0aa77ed5809b43"`
}

// PreprovisioningImage reconciles a AgentClusterInstall object
type PreprovisioningImageReconciler struct {
	client.Client
	// APIReader is an uncached reader used to revalidate the BMH reservation
	// immediately before writing to the BMH. Falls back to Client when unset.
	APIReader               client.Reader
	Log                     logrus.FieldLogger
	Installer               bminventory.InstallerInternals
	CRDEventsHandler        CRDEventsHandler
	VersionsHandler         versions.Handler
	OcRelease               oc.Release
	ReleaseImageMirror      string
	Config                  PreprovisioningImageControllerConfig
	hubIronicAgentImage     string
	hubReleaseArchitectures []string
	BMOUtils                BMOUtils
}

// +kubebuilder:rbac:groups=metal3.io,resources=preprovisioningimages,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=metal3.io,resources=preprovisioningimages/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agent-install.openshift.io,resources=infraenvs,verbs=get;list;watch
// +kubebuilder:rbac:groups=agent-install.openshift.io,resources=infraenvs/status,verbs=get
// +kubebuilder:rbac:groups=config.openshift.io,resources=clusterversions,verbs=get;list;watch

func (r *PreprovisioningImageReconciler) Reconcile(origCtx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx := addRequestIdIfNeeded(origCtx)
	log := logutil.FromContext(ctx, r.Log).WithFields(
		logrus.Fields{
			"preprovisioning_image":           req.Name,
			"preprovisioning_image_namespace": req.Namespace,
		})

	defer func() {
		log.Debug("PreprovisioningImage Reconcile ended")
	}()

	log.Debug("PreprovisioningImage Reconcile started")

	// Retrieve PreprovisioningImage
	image := &metal3_v1alpha1.PreprovisioningImage{}
	if err := r.Get(ctx, req.NamespacedName, image); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !image.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.handlePreprovisioningImageDeletion(ctx, log, image)
	}

	if !funk.ContainsString(image.GetFinalizers(), PreprovisioningImageFinalizerName) {
		return r.ensurePreprovisioningImageFinalizer(ctx, log, image)
	}

	if err := ensureVeleroExcludeBackupLabel(ctx, log, r.Client, image); err != nil {
		return ctrl.Result{}, err
	}

	if !funk.Some(image.Spec.AcceptFormats, metal3_v1alpha1.ImageFormatISO, metal3_v1alpha1.ImageFormatInitRD) {
		// Currently, the PreprovisioningImageController only support ISO and InitRD image
		log.Infof("Unsupported image format: %s", image.Spec.AcceptFormats)
		return ctrl.Result{}, r.patchImageStatus(ctx, log, image, setUnsupportedFormatCondition)
	}

	// Retrieve InfraEnv
	infraEnv, err := r.findInfraEnvForPreprovisioningImage(ctx, log, image)
	if err != nil {
		log.WithError(err).Error("failed to get corresponding infraEnv")
		return ctrl.Result{}, err
	}
	if infraEnv == nil || !infraEnv.DeletionTimestamp.IsZero() {
		log.Warn("infraEnv is not found or is being deleted")
		return ctrl.Result{}, r.patchImageStatus(ctx, log, image, setInfraEnvNotAvailableCondition)
	}

	log = log.WithFields(logrus.Fields{
		"infra_env":           infraEnv.Name,
		"infra_env_namespace": infraEnv.Namespace,
	})

	imageArch := common.NormalizeCPUArchitecture(image.Spec.Architecture)
	infraArch := common.NormalizeCPUArchitecture(infraEnv.Spec.CpuArchitecture)
	if infraArch != imageArch {
		log.Infof("Image arch %s does not match infraEnv arch %s", imageArch, infraArch)
		return ctrl.Result{}, r.patchImageStatus(ctx, log, image, func(img *metal3_v1alpha1.PreprovisioningImage) {
			setMismatchedArchCondition(img, imageArch, infraArch)
		})
	}

	infraEnvUpdated, err := r.AddIronicAgentToInfraEnv(ctx, log, infraEnv)
	if infraEnvUpdated {
		return ctrl.Result{}, nil
	}
	if err != nil {
		patchErr := r.patchImageStatus(ctx, log, image, func(img *metal3_v1alpha1.PreprovisioningImage) {
			setIronicAgentIgnitionFailureCondition(img, err)
		})
		if patchErr != nil {
			return ctrl.Result{}, patchErr
		}
		return ctrl.Result{}, err
	}

	if infraEnv.Status.CreatedTime == nil {
		log.Info("InfraEnv image has not been created yet")
		// If the status updated successfully, no need to requeue, the change in the infraenv should trigger a reconcile
		return ctrl.Result{}, r.patchImageStatus(ctx, log, image, setNotCreatedCondition)
	}

	// The image has been created sooner than the specified cooldown period
	imageTimePlusCooldown := infraEnv.Status.CreatedTime.Time.Add(InfraEnvImageCooldownPeriod)
	if imageTimePlusCooldown.After(time.Now()) {
		log.Debug("InfraEnv image is too recent. Requeuing and retrying again soon")
		err = r.patchImageStatus(ctx, log, image, setCoolDownCondition)
		if err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true, RequeueAfter: time.Until(imageTimePlusCooldown)}, nil
	}

	err = r.handleImageUpdate(ctx, log, image, infraEnv)
	if errors.Is(err, errInfraEnvReplaced) || errors.Is(err, errPPIReplaced) {
		log.Info("Selection was replaced mid-reconcile; restarting reconcile")
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{}, err
}

func clearImageStatus(image *metal3_v1alpha1.PreprovisioningImage) {
	image.Status.ImageUrl = ""
	image.Status.KernelUrl = ""
	image.Status.ExtraKernelParams = ""
	image.Status.Format = ""
	image.Status.Architecture = ""
}

func getExpectedImageURL(image *metal3_v1alpha1.PreprovisioningImage, infraEnv *aiv1beta1.InfraEnv) string {
	if funk.Contains(image.Spec.AcceptFormats, metal3_v1alpha1.ImageFormatISO) {
		return infraEnv.Status.ISODownloadURL
	}
	if funk.Contains(image.Spec.AcceptFormats, metal3_v1alpha1.ImageFormatInitRD) {
		return infraEnv.Status.BootArtifacts.InitrdURL
	}
	return ""
}

func (r *PreprovisioningImageReconciler) handleImageUpdate(ctx context.Context, log logrus.FieldLogger, image *metal3_v1alpha1.PreprovisioningImage, infraEnv *aiv1beta1.InfraEnv) error {
	bmh, err := r.getBMH(ctx, image)
	if err != nil {
		return err
	}

	expectedURL := getExpectedImageURL(image, infraEnv)
	imageUpdated := image.Status.ImageUrl != "" && image.Status.ImageUrl != expectedURL
	rebootPending := (imageUpdated || hasRebootPendingCondition(image)) && expectedURL != ""

	if rebootPending {
		eligibility, eligibilityErr := r.rebootReadiness(ctx, bmh, image, infraEnv, expectedURL)
		if eligibilityErr != nil {
			return eligibilityErr
		}
		switch eligibility {
		case bmhRebootWaitForClaim:
			// The host is selectable and otherwise claimable but BMAC has not
			// reserved it yet. Record the intent durably and wait for the
			// claim; the BMH watch wakes this controller when it happens.
			log.Info("Waiting for the agent controller to claim the BMH before requesting the reboot")
			return r.setRebootPendingConditionStatus(ctx, log, image, expectedURL, true)
		case bmhRebootIneligible:
			// Foreign or otherwise ineligible host: publish the image status
			// but never touch the BMH. The intent is terminal here, so drop it.
			log.Info("BMH is not eligible for a reboot; publishing image status without one")
			if patchErr := r.patchImageStatus(ctx, log, image, func(img *metal3_v1alpha1.PreprovisioningImage) {
				r.setImage(img, *infraEnv)
				setRebootPendingCondition(img, "", false)
			}); patchErr != nil {
				return patchErr
			}
			log.Info("Images successfully set in PreprovisioningImage status")
			return nil
		}
	}

	log.Info("Setting images in PreprovisioningImage status")
	if err = r.patchImageStatus(ctx, log, image, func(img *metal3_v1alpha1.PreprovisioningImage) {
		r.setImage(img, *infraEnv)
		if rebootPending {
			// Record the reboot obligation in the same patch that publishes
			// the URL; the reboot request itself may happen later.
			setRebootPendingCondition(img, expectedURL, true)
		}
	}); err != nil {
		return err
	}
	log.Info("Images successfully set in PreprovisioningImage status")

	if rebootPending {
		log.Info("Setting reboot annotation on BMH")
		if err = r.setBMHRebootAnnotation(ctx, bmh, image, infraEnv, expectedURL); err != nil {
			switch {
			case errors.Is(err, errBMHRebootWaitForClaim):
				// The reservation was lost between the publish and the
				// write; keep the intent so a later claim can re-request.
				return r.setRebootPendingConditionStatus(ctx, log, image, expectedURL, true)
			case errors.Is(err, errBMHRebootIneligible):
				// A foreign consumer took over; drop the intent.
				return r.setRebootPendingConditionStatus(ctx, log, image, "", false)
			case errors.Is(err, errInfraEnvReplaced), errors.Is(err, errPPIReplaced):
				// The selection changed mid-reconcile; restart instead of
				// consuming this reconcile's image decision. Reconcile maps
				// these sentinels to an Info-level requeue.
				return err
			default:
				log.WithError(err).Error("failed to set BMH reboot annotation")
				return err
			}
		}
		return r.setRebootPendingConditionStatus(ctx, log, image, "", false)
	}

	return nil
}

func initrdExtraKernelParams(infraEnv aiv1beta1.InfraEnv) string {
	params := []string{fmt.Sprintf("coreos.live.rootfs_url=%s rd.bootif=0", infraEnv.Status.BootArtifacts.RootfsURL)}
	for _, arg := range infraEnv.Spec.KernelArguments {
		if arg.Operation == models.KernelArgumentOperationAppend {
			params = append(params, arg.Value)
		}
	}
	return strings.Join(params, " ")
}

func (r *PreprovisioningImageReconciler) setImage(image *metal3_v1alpha1.PreprovisioningImage, infraEnv aiv1beta1.InfraEnv) {
	image.Status.Architecture = infraEnv.Spec.CpuArchitecture
	if funk.Contains(image.Spec.AcceptFormats, metal3_v1alpha1.ImageFormatISO) {
		r.Log.Infof("Updating PreprovisioningImage ImageUrl with ISO artifacts")
		image.Status.Format = metal3_v1alpha1.ImageFormatISO
		image.Status.ImageUrl = infraEnv.Status.ISODownloadURL
		image.Status.KernelUrl = ""
		image.Status.ExtraKernelParams = ""
	} else if funk.Contains(image.Spec.AcceptFormats, metal3_v1alpha1.ImageFormatInitRD) {
		r.Log.Infof("Updating PreprovisioningImage ImageUrl with InitRD artifacts")
		image.Status.Format = metal3_v1alpha1.ImageFormatInitRD
		image.Status.ImageUrl = infraEnv.Status.BootArtifacts.InitrdURL
		image.Status.KernelUrl = infraEnv.Status.BootArtifacts.KernelURL
		image.Status.ExtraKernelParams = initrdExtraKernelParams(infraEnv)
	}
	imageCreatedCondition := conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition)
	reason := imageConditionReason(imageCreatedCondition.Reason)
	ready := metav1.ConditionStatus(imageCreatedCondition.Status)
	message := imageCreatedCondition.Message
	generation := image.GetGeneration()
	setImageCondition(generation, &image.Status,
		metal3_v1alpha1.ConditionImageReady, ready,
		reason, message)

	// infraEnv only have ImageCreatedCondition we will set the PreprovisioningImage ConditionImageError to true
	// if the ImageCreatedCondition reason is ImageCreationErrorReason
	imageErrorStatus := metav1.ConditionFalse
	if imageCreatedCondition.Reason == aiv1beta1.ImageCreationErrorReason {
		imageErrorStatus = metav1.ConditionTrue
	}
	setImageCondition(generation, &image.Status,
		metal3_v1alpha1.ConditionImageError, imageErrorStatus,
		reason, message)
}

func setNotCreatedCondition(image *metal3_v1alpha1.PreprovisioningImage) {
	clearImageStatus(image)
	message := "Waiting for InfraEnv image to be created"
	reason := imageConditionReason(strcase.ToCamel(message))
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageReady, metav1.ConditionFalse,
		reason, message)
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageError, metav1.ConditionFalse,
		reason, message)
}

func setCoolDownCondition(image *metal3_v1alpha1.PreprovisioningImage) {
	clearImageStatus(image)
	message := "Waiting for InfraEnv image to cool down"
	reason := imageConditionReason(strcase.ToCamel(message))
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageReady, metav1.ConditionFalse,
		reason, message)
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageError, metav1.ConditionFalse,
		reason, message)

}

func setUnsupportedFormatCondition(image *metal3_v1alpha1.PreprovisioningImage) {
	clearImageStatus(image)
	message := "Unsupported image format"
	reason := imageConditionReason(strcase.ToCamel(message))
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageReady, metav1.ConditionFalse,
		reason, message)
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageError, metav1.ConditionTrue,
		reason, message)
}

func setMismatchedArchCondition(image *metal3_v1alpha1.PreprovisioningImage, imageArch, infraArch string) {
	clearImageStatus(image)
	message := fmt.Sprintf("PreprovisioningImage CPU architecture (%s) does not match InfraEnv CPU architecture (%s)", imageArch, infraArch)
	reason := imageConditionReason(archMismatchReason)
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageReady, metav1.ConditionFalse,
		reason, message)
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageError, metav1.ConditionTrue,
		reason, message)
}

func setIronicAgentIgnitionFailureCondition(image *metal3_v1alpha1.PreprovisioningImage, err error) {
	clearImageStatus(image)
	message := fmt.Sprintf("Could not add ironic agent to image: %s", err.Error())
	reason := imageConditionReason("IronicAgentIgnitionUpdateFailure")
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageReady, metav1.ConditionFalse,
		reason, message)
	setImageCondition(image.GetGeneration(), &image.Status,
		metal3_v1alpha1.ConditionImageError, metav1.ConditionTrue,
		reason, message)
}

func setInfraEnvNotAvailableCondition(image *metal3_v1alpha1.PreprovisioningImage) {
	clearImageStatus(image)
	message := fmt.Sprintf("InfraEnv %s/%s is not found or is being deleted", image.Labels[InfraEnvLabel], image.Namespace)
	reason := imageConditionReason("InfraEnvNotAvailable")
	setImageCondition(image.GetGeneration(), &image.Status, metal3_v1alpha1.ConditionImageReady, metav1.ConditionFalse, reason, message)
	setImageCondition(image.GetGeneration(), &image.Status, metal3_v1alpha1.ConditionImageError, metav1.ConditionFalse, reason, message)
}

func setImageCondition(generation int64, status *metal3_v1alpha1.PreprovisioningImageStatus,
	cond metal3_v1alpha1.ImageStatusConditionType, newStatus metav1.ConditionStatus,
	reason imageConditionReason, message string) {
	newCondition := metav1.Condition{
		Type:               string(cond),
		Status:             newStatus,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: generation,
		Reason:             string(reason),
		Message:            message,
	}
	meta.SetStatusCondition(&status.Conditions, newCondition)
}

// Find `PreprovisioningImage` resources that match an InfraEnv
// Only `PreprovisioningImage` resources that have a label with a reference to an InfraEnv
func (r *PreprovisioningImageReconciler) findPreprovisioningImagesByInfraEnv(ctx context.Context, infraEnv *aiv1beta1.InfraEnv) ([]metal3_v1alpha1.PreprovisioningImage, error) {
	infraenvLabel, err := labels.NewRequirement(InfraEnvLabel, selection.Equals, []string{infraEnv.Name})
	if err != nil {
		return []metal3_v1alpha1.PreprovisioningImage{}, errors.Wrapf(err, "invalid label selector for InfraEnv: %v", infraEnv.Name)
	}
	selector := labels.NewSelector().Add(*infraenvLabel)
	imageList := metal3_v1alpha1.PreprovisioningImageList{}
	err = r.Client.List(ctx, &imageList, client.InNamespace(infraEnv.Namespace), &client.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}

	return imageList.Items, nil
}

func (r *PreprovisioningImageReconciler) findInfraEnvForPreprovisioningImage(ctx context.Context, log logrus.FieldLogger, image *metal3_v1alpha1.PreprovisioningImage) (*aiv1beta1.InfraEnv, error) {
	// Find the `InfraEnvLabel` and get the infraEnv CR with a name matching the value
	if value, ok := image.ObjectMeta.Labels[InfraEnvLabel]; ok {
		infraEnv := &aiv1beta1.InfraEnv{}
		log.Debugf("Loading InfraEnv %s", value)
		if err := r.Get(ctx, types.NamespacedName{Name: value, Namespace: image.Namespace}, infraEnv); err != nil {
			log.WithError(err).Errorf("failed to get infraEnv resource %s/%s", image.Namespace, value)
			return nil, client.IgnoreNotFound(err)
		}
		return infraEnv, nil
	}
	return nil, nil
}

func (r *PreprovisioningImageReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&metal3_v1alpha1.PreprovisioningImage{}).
		Watches(&aiv1beta1.InfraEnv{}, handler.EnqueueRequestsFromMapFunc(r.mapInfraEnvPPI)).
		Watches(&metal3_v1alpha1.BareMetalHost{}, handler.EnqueueRequestsFromMapFunc(mapBMHtoPPI)).
		Complete(r)
}

func mapBMHtoPPI(ctx context.Context, a client.Object) []reconcile.Request {
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: a.GetNamespace(),
			Name:      a.GetName(),
		},
	}}
}

func (r *PreprovisioningImageReconciler) mapInfraEnvPPI(ctx context.Context, a client.Object) []reconcile.Request {
	log := logutil.FromContext(ctx, r.Log).WithFields(
		logrus.Fields{
			"infra_env":           a.GetName(),
			"infra_env_namespace": a.GetNamespace(),
		})
	infraEnv := &aiv1beta1.InfraEnv{}

	if err := r.Get(ctx, types.NamespacedName{Name: a.GetName(), Namespace: a.GetNamespace()}, infraEnv); err != nil {
		return []reconcile.Request{}
	}

	images, err := r.findPreprovisioningImagesByInfraEnv(ctx, infraEnv)
	if err != nil {
		log.WithError(err).Infof("failed getting InfraEnv related preprovisioningImages %s/%s ", a.GetNamespace(), a.GetName())
		return []reconcile.Request{}
	}
	if len(images) == 0 {
		return []reconcile.Request{}
	}

	reconcileRequests := []reconcile.Request{}

	for i := range images {
		reconcileRequests = append(reconcileRequests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: images[i].Namespace,
				Name:      images[i].Name,
			},
		})
	}
	return reconcileRequests
}

func (r *PreprovisioningImageReconciler) getIronicAgentImageFromUserOverride(log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) string {
	ironicAgentImage, ok := infraEnv.GetAnnotations()[ironicAgentImageOverrideAnnotation]
	if ok && ironicAgentImage != "" {
		log.Infof("Using override ironic agent image (%s) from infraEnv", ironicAgentImage)
		return ironicAgentImage
	}
	return ""
}

func (r *PreprovisioningImageReconciler) imageMatchesInfraenvArch(log logrus.FieldLogger, infraEnvInternal *common.InfraEnv, ironicImage string) bool {
	if ironicImage == "" {
		return false
	}

	architectures, err := r.OcRelease.GetImageArchitecture(log, ironicImage, infraEnvInternal.PullSecret)
	if err != nil {
		log.WithError(err).Info("Failed to get image architecture for ironic agent image")
		return false
	}

	matches := funk.Contains(architectures, infraEnvInternal.CPUArchitecture)
	if !matches {
		log.Infof("CPU architecture (%v) of Ironic agent image (%s) does not match infraEnv arch (%s)",
			architectures,
			ironicImage,
			infraEnvInternal.CPUArchitecture)
	}
	return matches
}

func (r *PreprovisioningImageReconciler) getIronicAgentImageFromHUB(ctx context.Context, log logrus.FieldLogger, infraEnvInternal *common.InfraEnv) string {
	image := r.hubIronicAgentImage
	architectures := r.hubReleaseArchitectures
	if image == "" {
		cv := &configv1.ClusterVersion{}
		err := r.Get(ctx, types.NamespacedName{Name: "version"}, cv)
		if err != nil {
			log.WithError(err).Warningf("Failed to get ClusterVersion")
			return ""
		}
		architectures, err = r.OcRelease.GetReleaseArchitecture(log, cv.Status.Desired.Image, r.ReleaseImageMirror, infraEnvInternal.PullSecret)
		if err != nil {
			log.WithError(err).Warningf("Failed to get release architecture for (%s)", cv.Status.Desired.Image)
			return ""
		}
		image, err = r.OcRelease.GetIronicAgentImage(log, cv.Status.Desired.Image, r.ReleaseImageMirror, infraEnvInternal.PullSecret)
		if err != nil {
			log.WithError(err).Warningf("Failed to get ironic agent image from release (%s)", cv.Status.Desired.Image)
			return ""
		}
		r.hubIronicAgentImage = image
		r.hubReleaseArchitectures = architectures
		log.Infof("Caching hub ironic agent image %s for architectures %v", image, architectures)
	}

	if !funk.Contains(architectures, infraEnvInternal.CPUArchitecture) {
		log.Warningf("Release image architectures %v do not match infraEnv architecture %s", architectures, infraEnvInternal.CPUArchitecture)
		return ""
	}

	log.Infof("Setting ironic agent image (%s) from HUB cluster", image)
	return image
}

func (r *PreprovisioningImageReconciler) getIronicAgentImageFromClusterImageSet(ctx context.Context, log logrus.FieldLogger, infraEnvInternal *common.InfraEnv) string {
	cv := &configv1.ClusterVersion{}
	err := r.Get(ctx, types.NamespacedName{Name: "version"}, cv)
	if err != nil {
		log.WithError(err).Warnf("Failed to get ClusterVersion for ClusterImageSet query")
		return ""
	}

	hubVersion := cv.Status.Desired.Version
	log.Infof("Querying ClusterImageSet for hub version %s and spoke architecture %s", hubVersion, infraEnvInternal.CPUArchitecture)

	releaseImage, err := r.VersionsHandler.GetReleaseImage(ctx, hubVersion, infraEnvInternal.CPUArchitecture, infraEnvInternal.PullSecret)
	if err != nil {
		log.WithError(err).Warnf("Failed to get release image from ClusterImageSet for version %s and arch %s", hubVersion, infraEnvInternal.CPUArchitecture)
		return ""
	}

	if releaseImage == nil || releaseImage.URL == nil || *releaseImage.URL == "" {
		log.Warnf("No release image found in ClusterImageSet for version %s and arch %s", hubVersion, infraEnvInternal.CPUArchitecture)
		return ""
	}

	ironicAgentImage, err := r.OcRelease.GetIronicAgentImage(log, *releaseImage.URL, r.ReleaseImageMirror, infraEnvInternal.PullSecret)
	if err != nil {
		log.WithError(err).Warnf("Failed to extract ironic agent image from release %s", *releaseImage.URL)
		return ""
	}

	log.Infof("Found ironic agent image (%s) from ClusterImageSet for spoke arch %s", ironicAgentImage, infraEnvInternal.CPUArchitecture)
	return ironicAgentImage
}

func (r *PreprovisioningImageReconciler) getIronicAgentDefaultImage(log logrus.FieldLogger, infraEnvInternal *common.InfraEnv) string {
	var ironicAgentImage string
	if infraEnvInternal.CPUArchitecture == common.ARM64CPUArchitecture {
		ironicAgentImage = r.Config.BaremetalIronicAgentImageForArm
	} else {
		ironicAgentImage = r.Config.BaremetalIronicAgentImage
	}

	log.Infof("Setting default ironic agent image (%s)", ironicAgentImage)
	return ironicAgentImage
}

// getIronicAgentImageByPriority returns the ironic agent image based on priority order
// Priority 1: User override annotation
// Priority 2: ICC config (if architecture matches)
// Priority 3: Hub release image (if architectures matches OR using a multi release image)
// Priority 4: ClusterImageSet query
// Priority 5: Default image (lowest priority)
func (r *PreprovisioningImageReconciler) getIronicAgentImageByPriority(
	ctx context.Context,
	log logrus.FieldLogger,
	infraEnv *aiv1beta1.InfraEnv,
	infraEnvInternal *common.InfraEnv,
	iccIronicAgentImage string,
) string {
	if image := r.getIronicAgentImageFromUserOverride(log, infraEnv); image != "" {
		return image
	}

	if iccIronicAgentImage != "" && r.imageMatchesInfraenvArch(log, infraEnvInternal, iccIronicAgentImage) {
		log.Debugf("Setting ironic agent image (%s) from ICC config", iccIronicAgentImage)
		return iccIronicAgentImage
	}

	if image := r.getIronicAgentImageFromHUB(ctx, log, infraEnvInternal); image != "" {
		return image
	}

	if image := r.getIronicAgentImageFromClusterImageSet(ctx, log, infraEnvInternal); image != "" {
		return image
	}

	return r.getIronicAgentDefaultImage(log, infraEnvInternal)
}

func (r *PreprovisioningImageReconciler) getIronicConfig(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, infraEnvInternal *common.InfraEnv) (*ICCConfig, error) {
	iccConfig, err := r.BMOUtils.getICCConfig(ctx)
	if err != nil {
		log.WithError(err).Info("ICC configuration is not available")
	}

	if iccConfig != nil {
		log.Debugf("Using ironic URLs from ICC config (Base: %s, Inspector: %s)", iccConfig.IronicBaseURL, iccConfig.IronicInspectorBaseUrl)
	} else {
		iccConfig = &ICCConfig{}
		if err := r.fillIronicServiceURLs(ctx, infraEnv, infraEnvInternal, iccConfig); err != nil {
			return nil, err
		}
	}

	iccConfig.IronicAgentImage = r.getIronicAgentImageByPriority(ctx, log, infraEnv, infraEnvInternal, iccConfig.IronicAgentImage)

	if iccConfig.IronicAgentImage == "" {
		return nil, fmt.Errorf("Failed to determine ironic config")
	}

	log.Debugf("Ironic Agent Image is (%s) Ironic URL is (%s) Inspector URL is (%s)",
		iccConfig.IronicAgentImage,
		iccConfig.IronicBaseURL,
		iccConfig.IronicInspectorBaseUrl)
	return iccConfig, nil
}

// AddIronicAgentToInfraEnv updates the infra-env in the database with the ironic agent ignition config if required
// returns true when the infra-env was updated, false otherwise
func (r *PreprovisioningImageReconciler) AddIronicAgentToInfraEnv(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) (bool, error) {
	// Retrieve infraenv from the database
	key := types.NamespacedName{
		Name:      infraEnv.Name,
		Namespace: infraEnv.Namespace,
	}
	infraEnvInternal, err := r.Installer.GetInfraEnvByKubeKey(key)
	if err != nil {
		log.WithError(err).Error("failed to get corresponding infraEnv")
		return false, err
	}

	iccConfig, err := r.getIronicConfig(ctx, log, infraEnv, infraEnvInternal)
	if err != nil {
		log.WithError(err).Errorf("Failed to get Ironic configuration")
		return false, err
	}

	conf, err := ignition.GenerateIronicConfig(iccConfig.IronicBaseURL, iccConfig.IronicInspectorBaseUrl, *infraEnvInternal, iccConfig.IronicAgentImage)
	if err != nil {
		log.WithError(err).Error("failed to generate Ironic ignition config")
		return false, err
	}

	updated := false
	if string(conf) != infraEnvInternal.InternalIgnitionConfigOverride {
		log.Infof("Updating Ironic config: Agent Image (%s) Ironic URL (%s) Inspector URL (%s)",
			iccConfig.IronicAgentImage,
			iccConfig.IronicBaseURL,
			iccConfig.IronicInspectorBaseUrl)

		var mirrorRegistryConfiguration *common.MirrorRegistryConfiguration
		if infraEnvInternal.MirrorRegistryConfiguration != "" {
			mirrorRegistryConfiguration, err = r.processMirrorRegistryConfig(ctx, log, infraEnv)
			if err != nil {
				log.WithError(err).Error("failed to process mirror registry config")
				return false, err
			}
		}

		_, err = r.Installer.UpdateInfraEnvInternal(ctx, installer.UpdateInfraEnvParams{InfraEnvID: *infraEnvInternal.ID, InfraEnvUpdateParams: &models.InfraEnvUpdateParams{}}, swag.String(string(conf)), mirrorRegistryConfiguration)
		if err != nil {
			return false, err
		}
		updated = true
		r.CRDEventsHandler.NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace)
	}
	if _, haveAnnotation := infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation]; !haveAnnotation {
		setAnnotation(&infraEnv.ObjectMeta, EnableIronicAgentAnnotation, "true")
		if err := r.Client.Update(ctx, infraEnv); err != nil {
			// Just warn here if the update fails as this annotation is just informational
			log.WithError(err).Warnf("failed to set %s annotation on infraEnv", EnableIronicAgentAnnotation)
		}
	}

	return updated, nil
}

func (r *PreprovisioningImageReconciler) getIPFamilyForInfraEnv(ctx context.Context, infraEnv *aiv1beta1.InfraEnv, internalInfraEnv *common.InfraEnv) (v4 bool, v6 bool, err error) {
	ipFamilyAnnotation := infraEnv.GetAnnotations()[infraEnvIPFamilyAnnotation]
	if ipFamilyAnnotation != "" {
		families := strings.Split(ipFamilyAnnotation, ",")
		return funk.Contains(families, ipv4Family), funk.Contains(families, ipv6Family), nil
	}
	if internalInfraEnv.ClusterID == "" {
		return false, false, fmt.Errorf("cannot find address family for non-bound infraEnv")
	}
	cluster, err := r.Installer.GetClusterInternal(ctx, installer.V2GetClusterParams{ClusterID: internalInfraEnv.ClusterID})
	if err != nil {
		return false, false, err
	}
	return network.GetConfiguredAddressFamilies(cluster)
}

func (r *PreprovisioningImageReconciler) fillIronicServiceURLs(ctx context.Context, infraEnv *aiv1beta1.InfraEnv, internalInfraEnv *common.InfraEnv, iccConfig *ICCConfig) error {
	ironicIPs, inspectorIPs, err := r.BMOUtils.GetIronicIPs()
	if err != nil {
		return err
	}

	// default to the first IP returned
	// v4 for dualstack hub or whatever family the single stack is
	ironicURL := getUrlFromIP(ironicIPs[0])
	inspectorURL := getUrlFromIP(inspectorIPs[0])

	if len(ironicIPs) > 1 {
		v4, v6, err := r.getIPFamilyForInfraEnv(ctx, infraEnv, internalInfraEnv)
		r.Log.Debugf("infraEnv IP families: v4: %t, v6: %t", v4, v6)
		if err != nil {
			r.Log.WithError(err).Warnf("failed to determine IP family for infraEnv %s", internalInfraEnv.ID)
		} else if !v4 && v6 {
			// spoke is single stack v6 so take v6 hub address
			ironicURL = getUrlFromIP(ironicIPs[1])
			inspectorURL = getUrlFromIP(inspectorIPs[1])
		}
	}

	iccConfig.IronicBaseURL = ironicURL
	iccConfig.IronicInspectorBaseUrl = inspectorURL
	return nil
}

func (r *PreprovisioningImageReconciler) getBMH(ctx context.Context, image *metal3_v1alpha1.PreprovisioningImage) (*metal3_v1alpha1.BareMetalHost, error) {
	bmhKey := types.NamespacedName{Namespace: image.Namespace}
	for _, owner := range image.GetOwnerReferences() {
		if owner.Kind == "BareMetalHost" {
			bmhKey.Name = owner.Name
		}
	}

	if bmhKey.Name == "" {
		return nil, fmt.Errorf("failed to find BMH owner for preprovisioningimage")
	}

	bmh := &metal3_v1alpha1.BareMetalHost{}
	if err := r.Get(ctx, bmhKey, bmh); err != nil {
		return nil, errors.Wrapf(err, "failed to get owning bmh %s", bmhKey)
	}
	return bmh, nil
}

type bmhRebootEligibility int

const (
	bmhRebootIneligible bmhRebootEligibility = iota
	bmhRebootWaitForClaim
	bmhRebootEligible
)

// classifyBMHReboot decides whether the BMH may be rebooted for a changed
// image. live is a fresh read of the BMH; infraEnv is the environment
// selected for the image. The BMH must be reserved for assisted service by
// BMAC, owned by this PreprovisioningImage instance and select the same
// InfraEnv. A terminating InfraEnv is treated as temporary absence — the
// reboot intent is preserved rather than dropped, unless a foreign or
// mismatching claim would be required to honor it.
func classifyBMHReboot(live *metal3_v1alpha1.BareMetalHost, image *metal3_v1alpha1.PreprovisioningImage, infraEnv *aiv1beta1.InfraEnv) bmhRebootEligibility {
	if live == nil || !live.DeletionTimestamp.IsZero() {
		return bmhRebootIneligible
	}
	if live.Status.Provisioning.State == metal3_v1alpha1.StateProvisioned {
		return bmhRebootIneligible
	}
	if infraEnv.Namespace != live.Namespace {
		return bmhRebootIneligible
	}
	if live.Labels[BMH_INFRA_ENV_LABEL] != infraEnv.Name {
		// The host no longer selects this environment (or never did).
		return bmhRebootIneligible
	}
	if !infraEnv.DeletionTimestamp.IsZero() {
		// The selected InfraEnv is terminating. Preserve the reboot intent
		// for the pending replacement, but never reboot into a terminating
		// environment, and never let a foreign or mismatching claim authorize
		// one.
		if hasRecordedBMHClaim(live) {
			ref := live.Spec.ConsumerRef
			if ref.Name == infraEnv.Name && ref.UID == infraEnv.UID {
				return bmhRebootWaitForClaim
			}
			return bmhRebootIneligible
		}
		if live.Spec.ConsumerRef != nil {
			return bmhRebootIneligible
		}
		return bmhRebootWaitForClaim
	}
	// The PreprovisioningImage must be owned by this exact host instance.
	var ownerUID types.UID
	for _, owner := range image.GetOwnerReferences() {
		if owner.Kind == "BareMetalHost" {
			ownerUID = owner.UID
		}
	}
	if ownerUID == "" || ownerUID != live.UID {
		return bmhRebootIneligible
	}
	if hasRecordedBMHClaim(live) {
		if hasActiveBMHClaim(live, infraEnv) {
			return bmhRebootEligible
		}
		// The recorded claim is stale (different InfraEnv or incarnation):
		// BMAC releases it on its next BMH reconcile and re-claims, and the
		// BMH watch wakes this controller then. Waiting preserves the image
		// change instead of consuming it now for a reboot that can never fire.
		return bmhRebootWaitForClaim
	}
	if live.Spec.ConsumerRef != nil {
		// Foreign or unverifiable consumerRef: never reboot for its owner.
		return bmhRebootIneligible
	}
	// Otherwise claimable: wait for BMAC to reserve the host.
	return bmhRebootWaitForClaim
}

// rebootReadiness reports whether the BMH can be rebooted for the pending
// image change right now, using a fresh uncached read when an APIReader is
// wired. expectedURL is the image selection that was computed for this
// reconcile; the fresh InfraEnv must still yield the same URL.
func (r *PreprovisioningImageReconciler) rebootReadiness(ctx context.Context, bmh *metal3_v1alpha1.BareMetalHost, image *metal3_v1alpha1.PreprovisioningImage, infraEnv *aiv1beta1.InfraEnv, expectedURL string) (bmhRebootEligibility, error) {
	reader := uncachedReader(r.Client, r.APIReader)
	live := &metal3_v1alpha1.BareMetalHost{}
	if err := reader.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: bmh.Namespace}, live); err != nil {
		if k8serrors.IsNotFound(err) {
			return bmhRebootIneligible, nil
		}
		return bmhRebootIneligible, errors.Wrapf(err, "failed to re-read BMH %s/%s", bmh.Namespace, bmh.Name)
	}
	freshEnv, freshImage, err := r.freshSelection(ctx, reader, image, infraEnv, expectedURL)
	if errors.Is(err, errInfraEnvReplaced) {
		return bmhRebootIneligible, err
	}
	if errors.Is(err, errPPIReplaced) {
		return bmhRebootIneligible, errPPIReplaced
	}
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// The InfraEnv may be between delete and same-name recreation;
			// the published image must keep its reboot intent.
			return bmhRebootWaitForClaim, nil
		}
		return bmhRebootIneligible, errors.Wrapf(err, "failed to re-read selection for BMH %s/%s", bmh.Namespace, bmh.Name)
	}
	return classifyBMHReboot(live, freshImage, freshEnv), nil
}

// freshSelection re-reads the InfraEnv and the PreprovisioningImage through
// the uncached reader. The selection must still yield the URL this reconcile
// computed; a change discards this reconcile's image decision so the caller
// can restart from a fresh read.
func (r *PreprovisioningImageReconciler) freshSelection(ctx context.Context, reader client.Reader, image *metal3_v1alpha1.PreprovisioningImage, infraEnv *aiv1beta1.InfraEnv, expectedURL string) (*aiv1beta1.InfraEnv, *metal3_v1alpha1.PreprovisioningImage, error) {
	freshEnv := &aiv1beta1.InfraEnv{}
	key := types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}
	if err := reader.Get(ctx, key, freshEnv); err != nil {
		return nil, nil, err
	}
	// The selection the image was computed from must still be the same
	// InfraEnv instance; a same-name replacement orphans this reconcile's
	// decision, so the caller must restart from a fresh read.
	if freshEnv.UID != infraEnv.UID {
		return nil, nil, errInfraEnvReplaced
	}
	if got := getExpectedImageURL(image, freshEnv); got != expectedURL {
		return nil, nil, errInfraEnvReplaced
	}
	freshImage := &metal3_v1alpha1.PreprovisioningImage{}
	imageKey := types.NamespacedName{Name: image.Name, Namespace: image.Namespace}
	if err := reader.Get(ctx, imageKey, freshImage); err != nil {
		if k8serrors.IsNotFound(err) {
			// The PPI itself is gone; the image change can never be consumed.
			return nil, nil, errPPIReplaced
		}
		return nil, nil, err
	}
	if freshImage.UID != image.UID {
		// The PPI was replaced under the same name (or completed deletion).
		return nil, nil, errPPIReplaced
	}
	if !freshImage.DeletionTimestamp.IsZero() {
		// The PPI is being deleted; do not write for it.
		return nil, nil, errPPIReplaced
	}
	return freshEnv, freshImage, nil
}

func (r *PreprovisioningImageReconciler) setBMHRebootAnnotation(ctx context.Context, bmh *metal3_v1alpha1.BareMetalHost, image *metal3_v1alpha1.PreprovisioningImage, infraEnv *aiv1beta1.InfraEnv, expectedURL string) error {
	key := types.NamespacedName{Name: bmh.Name, Namespace: bmh.Namespace}
	reader := uncachedReader(r.Client, r.APIReader)

	// outcome records why the retry loop stopped, so the caller can keep or
	// drop the durable reboot intent.
	outcome := 0
	const (
		outSuccess = iota
		outWaitForClaim
		outIneligible
		outInfraEnvReplaced
		outPPIReplaced
	)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &metal3_v1alpha1.BareMetalHost{}
		if err := reader.Get(ctx, key, live); err != nil {
			if k8serrors.IsNotFound(err) {
				outcome = outIneligible
				return nil
			}
			return err
		}
		freshEnv, freshImage, err := r.freshSelection(ctx, reader, image, infraEnv, expectedURL)
		if errors.Is(err, errInfraEnvReplaced) {
			outcome = outInfraEnvReplaced
			return nil
		}
		if errors.Is(err, errPPIReplaced) {
			outcome = outPPIReplaced
			return nil
		}
		if err != nil {
			if k8serrors.IsNotFound(err) {
				// The InfraEnv may be between delete and same-name recreation;
				// the published image must keep its reboot intent.
				outcome = outWaitForClaim
				return nil
			}
			return err
		}
		switch classifyBMHReboot(live, freshImage, freshEnv) {
		case bmhRebootEligible:
		case bmhRebootWaitForClaim:
			outcome = outWaitForClaim
			return nil
		default:
			outcome = outIneligible
			return nil
		}
		if live.GetAnnotations()[BMH_REBOOT_ANNOTATION] == BMH_REBOOT_FORCE_VALUE {
			// Reboot already requested; skip the no-op write.
			outcome = outSuccess
			return nil
		}
		patch := client.MergeFromWithOptions(live.DeepCopy(), client.MergeFromWithOptimisticLock{})
		setAnnotation(&live.ObjectMeta, BMH_REBOOT_ANNOTATION, BMH_REBOOT_FORCE_VALUE)
		if err := r.Patch(ctx, live, patch); err != nil {
			return err
		}
		r.Log.Infof("Setting reboot annotation on BMH %s", bmh.Name)
		outcome = outSuccess
		return nil
	})
	if err != nil {
		return errors.Wrapf(err, "failed to add reboot annotation to BMH %s/%s", bmh.Namespace, bmh.Name)
	}
	switch outcome {
	case outSuccess:
		return nil
	case outWaitForClaim:
		return errBMHRebootWaitForClaim
	case outIneligible:
		r.Log.Info("Skipping BMH reboot: the BMH reservation or ownership no longer holds")
		return errBMHRebootIneligible
	case outInfraEnvReplaced:
		return errInfraEnvReplaced
	case outPPIReplaced:
		return errPPIReplaced
	}
	return nil
}

// ensurePreprovisioningImageFinalizer adds a finalizer to the PreprovisioningImage
func (r *PreprovisioningImageReconciler) ensurePreprovisioningImageFinalizer(ctx context.Context, log logrus.FieldLogger, image *metal3_v1alpha1.PreprovisioningImage) (ctrl.Result, error) {
	controllerutil.AddFinalizer(image, PreprovisioningImageFinalizerName)
	if err := r.Update(ctx, image); err != nil {
		log.WithError(err).Errorf("failed to add finalizer %s to PreprovisioningImage %s/%s", PreprovisioningImageFinalizerName, image.Namespace, image.Name)
		return ctrl.Result{Requeue: true}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

// handlePreprovisioningImageDeletion handles the deletion of a PreprovisioningImage by checking if any BMHs
// with automated cleaning enabled still reference it.
func (r *PreprovisioningImageReconciler) handlePreprovisioningImageDeletion(ctx context.Context, log logrus.FieldLogger, image *metal3_v1alpha1.PreprovisioningImage) (ctrl.Result, error) {
	if !funk.ContainsString(image.GetFinalizers(), PreprovisioningImageFinalizerName) {
		// Allow deletion of the PreprovisioningImage if the finalizer is not present
		return ctrl.Result{}, nil
	}

	// Get the BMH that owns this PreprovisioningImage
	bmh, err := r.getBMH(ctx, image)
	if err != nil {
		if client.IgnoreNotFound(err) == nil || strings.Contains(err.Error(), "failed to find BMH owner") {
			// BMH not found or this preprovisioningimage is not owned by a BMH, allow deletion of the PreprovisioningImage
			log.Info("BMH not found, removing PreprovisioningImage finalizer")
			controllerutil.RemoveFinalizer(image, PreprovisioningImageFinalizerName)
			if err = r.Update(ctx, image); err != nil {
				log.WithError(err).Errorf("failed to remove finalizer %s from PreprovisioningImage %s/%s", PreprovisioningImageFinalizerName, image.Namespace, image.Name)
				return ctrl.Result{Requeue: true}, err
			}
			return ctrl.Result{}, nil
		}
		log.WithError(err).Error("failed to get BMH for PreprovisioningImage")
		return ctrl.Result{RequeueAfter: longerRequeueAfterOnError}, err
	}

	// PreprovisioningImage should wait for a BMH with automated cleaning enabled to be deleted or finish deprovisioning
	if bmh.Spec.AutomatedCleaningMode != metal3_v1alpha1.CleaningModeDisabled {
		if bmh.DeletionTimestamp.IsZero() {
			log.Infof("Cannot delete PreprovisioningImage yet: BMH %s/%s with automatedCleaningMode=%s is not being deleted",
				bmh.Namespace, bmh.Name, bmh.Spec.AutomatedCleaningMode)
			return ctrl.Result{Requeue: true}, nil
		}
		// already deprovisioned is true when the BMH is either in state powering off before delete or deleting
		alreadyDeprovisioned := funk.Contains([]metal3_v1alpha1.ProvisioningState{metal3_v1alpha1.StatePoweringOffBeforeDelete, metal3_v1alpha1.StateDeleting}, bmh.Status.Provisioning.State)
		if !alreadyDeprovisioned {
			log.Infof("Cannot delete PreprovisioningImage yet: BMH %s/%s with automatedCleaningMode=%s has not finished deprovisioning yet. Current state: %s",
				bmh.Namespace, bmh.Name, bmh.Spec.AutomatedCleaningMode, bmh.Status.Provisioning.State)
			return ctrl.Result{Requeue: true}, nil
		}
	}

	// Safe to delete, remove finalizer
	log.Info("Removing finalizer from PreprovisioningImage")
	controllerutil.RemoveFinalizer(image, PreprovisioningImageFinalizerName)
	if err := r.Update(ctx, image); err != nil {
		log.WithError(err).Errorf("failed to remove finalizer %s from PreprovisioningImage %s/%s", PreprovisioningImageFinalizerName, image.Namespace, image.Name)
		return ctrl.Result{Requeue: true}, err
	}
	return ctrl.Result{}, nil
}

// processMirrorRegistryConfig retrieves the mirror registry configuration from the referenced ConfigMap
func (r *PreprovisioningImageReconciler) processMirrorRegistryConfig(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) (*common.MirrorRegistryConfiguration, error) {
	mirrorRegistryConfiguration, userTomlConfigMap, err := mirrorregistry.ProcessMirrorRegistryConfig(ctx, log, r.Client, infraEnv.Spec.MirrorRegistryRef)
	if err != nil {
		return nil, err
	}
	if mirrorRegistryConfiguration != nil {
		namespacedName := types.NamespacedName{Name: infraEnv.Spec.MirrorRegistryRef.Name, Namespace: infraEnv.Spec.MirrorRegistryRef.Namespace}
		if err = ensureConfigMapIsLabelled(ctx, r.Client, userTomlConfigMap, namespacedName); err != nil {
			return nil, errors.Wrapf(err, "Unable to mark infraenv mirror configmap for backup")
		}
	}

	return mirrorRegistryConfiguration, nil
}

// patchImageStatus updates the PreprovisioningImage status using the given condition setter function
func (r *PreprovisioningImageReconciler) patchImageStatus(
	ctx context.Context,
	log logrus.FieldLogger,
	image *metal3_v1alpha1.PreprovisioningImage,
	conditionSetter func(*metal3_v1alpha1.PreprovisioningImage),
) error {
	patch := client.MergeFrom(image.DeepCopy())
	conditionSetter(image)
	return r.Status().Patch(ctx, image, patch)
}
