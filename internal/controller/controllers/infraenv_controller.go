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
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"strings"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/controller/controllers/mirrorregistry"
	"github.com/openshift/assisted-service/internal/gencrypto"
	"github.com/openshift/assisted-service/internal/imageservice"
	"github.com/openshift/assisted-service/internal/infraenv"
	"github.com/openshift/assisted-service/internal/versions"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/auth"
	logutil "github.com/openshift/assisted-service/pkg/log"
	"github.com/openshift/assisted-service/restapi/operations/installer"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/thoas/go-funk"
	"gorm.io/gorm"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const (
	defaultRequeueAfterPerRecoverableError = 2 * bminventory.WindowBetweenRequestsInSeconds
	InfraEnvFinalizerName                  = "infraenv." + aiv1beta1.Group + "/ai-deprovision"
	EnableIronicAgentAnnotation            = "infraenv." + aiv1beta1.Group + "/enable-ironic-agent"
	ironicAgentImageOverrideAnnotation     = "infraenv." + aiv1beta1.Group + "/ironic-agent-image-override"
	infraEnvIPFamilyAnnotation             = "infraenv." + aiv1beta1.Group + "/ip-family"
	propagateNodeLabelsAnnotation          = "infraenv." + aiv1beta1.Group + "/propagate-node-labels"
	inheritedNodeLabelsAnnotation          = "agent." + aiv1beta1.Group + "/inherited-node-labels"
	ipv4Family                             = "v4"
	ipv6Family                             = "v6"
)

type InfraEnvConfig struct {
	ImageType models.ImageType `envconfig:"ISO_IMAGE_TYPE" default:"minimal-iso"`
}

// InfraEnvReconciler reconciles a InfraEnv object
type InfraEnvReconciler struct {
	client.Client
	APIReader           client.Reader
	Config              InfraEnvConfig
	Log                 logrus.FieldLogger
	Installer           bminventory.InstallerInternals
	CRDEventsHandler    CRDEventsHandler
	ServiceBaseURL      string
	ImageServiceBaseURL string
	AuthType            auth.AuthType
	OsImages            versions.OSImages
	PullSecretHandler
	InsecureIPXEURLs    bool
	ImageServiceEnabled bool
}

// +kubebuilder:rbac:groups=agent-install.openshift.io,resources=nmstateconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=agent-install.openshift.io,resources=infraenvs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agent-install.openshift.io,resources=infraenvs/status,verbs=get;update;patch

func (r *InfraEnvReconciler) Reconcile(origCtx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx := addRequestIdIfNeeded(origCtx)
	log := logutil.FromContext(ctx, r.Log).WithFields(
		logrus.Fields{
			"infra_env":           req.Name,
			"infra_env_namespace": req.Namespace,
		})

	defer func() {
		log.Debug("InfraEnv Reconcile ended")
	}()

	log.Debug("InfraEnv Reconcile started")

	infraEnv := &aiv1beta1.InfraEnv{}
	if err := r.Get(ctx, req.NamespacedName, infraEnv); err != nil {
		log.WithError(err).Errorf("Failed to get InfraEnv %s", req.NamespacedName)
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !infraEnv.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.handleInfraEnvDeletion(ctx, log, infraEnv)
	}

	if err := r.ensureFinalizer(ctx, log, infraEnv); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.reconcileNodeLabelPropagation(ctx, log, infraEnv); err != nil {
		log.WithError(err).Error("failed to reconcile node label propagation, will retry")
		return ctrl.Result{RequeueAfter: defaultRequeueAfterPerRecoverableError}, nil
	}

	return r.reconcileInfraEnv(ctx, log, infraEnv)
}

// Register a finalizer if it is absent. Returns error if the finalizer cannot be added.
func (r *InfraEnvReconciler) ensureFinalizer(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) error {
	if funk.ContainsString(infraEnv.GetFinalizers(), InfraEnvFinalizerName) {
		return nil
	}
	controllerutil.AddFinalizer(infraEnv, InfraEnvFinalizerName)
	if err := r.Update(ctx, infraEnv); err != nil {
		log.WithError(err).Errorf("failed to add finalizer %s to infraEnv %s %s", InfraEnvFinalizerName, infraEnv.Name, infraEnv.Namespace)
		return err
	}
	return nil
}

func (r *InfraEnvReconciler) handleInfraEnvDeletion(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) (ctrl.Result, error) {
	if !funk.ContainsString(infraEnv.GetFinalizers(), InfraEnvFinalizerName) {
		// Stop reconciliation as the item is being deleted
		return ctrl.Result{}, nil
	}

	// deletion finalizer found, deregister the infraenv
	cleanUpErr := r.deregisterInfraEnv(ctx, log, client.ObjectKeyFromObject(infraEnv))
	if cleanUpErr != nil {
		reply := ctrl.Result{RequeueAfter: longerRequeueAfterOnError}
		log.WithError(cleanUpErr).Errorf("failed to run pre-deletion cleanup for finalizer %s on resource %s %s",
			InfraEnvFinalizerName, infraEnv.Name, infraEnv.Namespace,
		)
		return reply, cleanUpErr
	}
	// remove our finalizer from the list and update it.
	controllerutil.RemoveFinalizer(infraEnv, InfraEnvFinalizerName)
	if err := r.Update(ctx, infraEnv); err != nil {
		log.WithError(err).Errorf("failed to remove finalizer %s from infraEnv %s %s", InfraEnvFinalizerName, infraEnv.Name, infraEnv.Namespace)
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *InfraEnvReconciler) updateInfraEnv(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, internalInfraEnv *common.InfraEnv) (*common.InfraEnv, error) {
	updateParams := installer.UpdateInfraEnvParams{
		InfraEnvID:           *internalInfraEnv.ID,
		InfraEnvUpdateParams: &models.InfraEnvUpdateParams{},
	}
	if infraEnv.Spec.Proxy != nil {
		proxy := &models.Proxy{}
		if infraEnv.Spec.Proxy.NoProxy != "" {
			proxy.NoProxy = swag.String(infraEnv.Spec.Proxy.NoProxy)
		}
		if infraEnv.Spec.Proxy.HTTPProxy != "" {
			proxy.HTTPProxy = swag.String(infraEnv.Spec.Proxy.HTTPProxy)
		}
		if infraEnv.Spec.Proxy.HTTPSProxy != "" {
			proxy.HTTPSProxy = swag.String(infraEnv.Spec.Proxy.HTTPSProxy)
		}
		updateParams.InfraEnvUpdateParams.Proxy = proxy
	}
	if additionalNtpSources := strings.Join(infraEnv.Spec.AdditionalNTPSources, ","); additionalNtpSources != internalInfraEnv.AdditionalNtpSources {
		updateParams.InfraEnvUpdateParams.AdditionalNtpSources = swag.String(additionalNtpSources)
	}
	if ntpSources := strings.Join(infraEnv.Spec.NTPSources, ","); ntpSources != internalInfraEnv.NtpSources {
		updateParams.InfraEnvUpdateParams.NtpSources = swag.String(ntpSources)
	}
	imageType := infraenv.GetInfraEnvIsoImageType(log, infraEnv.Spec.CpuArchitecture, infraEnv.Spec.ImageType, r.Config.ImageType)
	if imageType != common.ImageTypeValue(internalInfraEnv.Type) {
		updateParams.InfraEnvUpdateParams.ImageType = imageType
	}
	if infraEnv.Spec.IgnitionConfigOverride != "" {
		updateParams.InfraEnvUpdateParams.IgnitionConfigOverride = infraEnv.Spec.IgnitionConfigOverride
	}
	sshAuthorizedKey, err := r.getSSHAuthorizedKey(ctx, log, infraEnv, internalInfraEnv.SSHAuthorizedKey)
	if err != nil {
		return nil, err
	}
	if sshAuthorizedKey != internalInfraEnv.SSHAuthorizedKey {
		updateParams.InfraEnvUpdateParams.SSHAuthorizedKey = &sshAuthorizedKey
	}
	if strings.TrimSpace(infraEnv.Spec.AdditionalTrustBundle) != internalInfraEnv.AdditionalTrustBundle {
		updateParams.InfraEnvUpdateParams.AdditionalTrustBundle = &infraEnv.Spec.AdditionalTrustBundle
	}
	if infraEnv.Spec.OSImageVersion != "" && infraEnv.Spec.OSImageVersion != internalInfraEnv.OpenshiftVersion {
		updateParams.InfraEnvUpdateParams.OpenshiftVersion = &infraEnv.Spec.OSImageVersion
	}
	if infraEnv.Spec.OSStream != "" && infraEnv.Spec.OSStream != internalInfraEnv.OsStream {
		updateParams.InfraEnvUpdateParams.OsStream = &infraEnv.Spec.OSStream
	}

	pullSecretKey := getPullSecretKey(infraEnv.Namespace, infraEnv.Spec.PullSecretRef)
	pullSecret, err := r.PullSecretHandler.GetValidPullSecret(ctx, pullSecretKey)
	if err != nil {
		log.WithError(err).Error("failed to get pull secret")
		return nil, err
	}
	updateParams.InfraEnvUpdateParams.PullSecret = pullSecret

	secret, err := getSecret(ctx, r.Client, r.APIReader, pullSecretKey)
	if err != nil {
		log.WithError(err).Errorf("failed to get kubeconfig secret %s", pullSecretKey)
		return nil, err
	}
	if err = ensureSecretIsLabelled(ctx, r.Client, secret, pullSecretKey); err != nil {
		r.Log.WithError(err).Errorf("failed to label kubeconfig secret %s", pullSecretKey)
		return nil, err
	}

	staticNetworkConfig, err := r.processNMStateConfig(ctx, log, infraEnv)
	if err != nil {
		return nil, err
	}
	if len(staticNetworkConfig) > 0 {
		log.Infof("the amount of nmStateConfigs included in the image is: %d", len(staticNetworkConfig))
		updateParams.InfraEnvUpdateParams.StaticNetworkConfig = staticNetworkConfig
	} else if internalInfraEnv.StaticNetworkConfig != "" {
		log.Infof("removed all nmStateConfigs from the image")
		updateParams.InfraEnvUpdateParams.StaticNetworkConfig = []*models.HostStaticNetworkConfig{}
	}

	existingKargs, err := kubeKernelArgs(internalInfraEnv)
	if err != nil {
		return nil, err
	}
	if !areKernelArgsIdentical(infraEnv.Spec.KernelArguments, existingKargs) {
		updateParams.InfraEnvUpdateParams.KernelArguments = internalKernelArgs(infraEnv.Spec.KernelArguments)
	}

	if infraEnv.Spec.NetworkDiscoveryDelaySeconds != nil {
		if internalInfraEnv.NetworkDiscoveryDelaySeconds == nil ||
			*infraEnv.Spec.NetworkDiscoveryDelaySeconds != *internalInfraEnv.NetworkDiscoveryDelaySeconds {
			updateParams.InfraEnvUpdateParams.NetworkDiscoveryDelaySeconds = infraEnv.Spec.NetworkDiscoveryDelaySeconds
		}
	}

	mirrorRegistryConfiguration, err := r.processMirrorRegistryConfig(ctx, log, infraEnv)
	if err != nil {
		return nil, err
	}

	// UpdateInfraEnvInternal will generate an ISO only if it was not generated before
	return r.Installer.UpdateInfraEnvInternal(ctx, updateParams, nil, mirrorRegistryConfiguration)
}

func areKernelArgsIdentical(k1, k2 []aiv1beta1.KernelArgument) bool {
	switch len(k1) {
	case 0:
		return len(k2) == 0
	default:
		return reflect.DeepEqual(k1, k2)
	}
}

func kubeKernelArgs(internalInfraEnv *common.InfraEnv) ([]aiv1beta1.KernelArgument, error) {
	if internalInfraEnv == nil {
		return nil, errors.New("kubeKernelArgs: nil infra-env argument received")
	}
	var args models.KernelArguments
	if internalInfraEnv.KernelArguments != nil {
		if err := json.Unmarshal([]byte(swag.StringValue(internalInfraEnv.KernelArguments)), &args); err != nil {
			return nil, errors.Wrapf(err, "failed to unmarshal discovery kernel arguments of infra-env %s", internalInfraEnv.ID.String())
		}
	}
	var ret []aiv1beta1.KernelArgument
	for _, arg := range args {
		ret = append(ret, aiv1beta1.KernelArgument{
			Operation: arg.Operation,
			Value:     arg.Value,
		})
	}
	return ret, nil
}

func internalKernelArgs(kargs []aiv1beta1.KernelArgument) models.KernelArguments {
	ret := make(models.KernelArguments, 0)
	for _, arg := range kargs {
		ret = append(ret, &models.KernelArgument{
			Operation: arg.Operation,
			Value:     arg.Value,
		})
	}
	return ret
}

func BuildMacInterfaceMap(log logrus.FieldLogger, nmStateConfig aiv1beta1.NMStateConfig) models.MacInterfaceMap {
	macInterfaceMap := make(models.MacInterfaceMap, 0, len(nmStateConfig.Spec.Interfaces))
	for _, cfg := range nmStateConfig.Spec.Interfaces {
		log.Debugf("adding MAC interface map to host static network config - Name: %s, MacAddress: %s ,",
			cfg.Name, cfg.MacAddress)
		macInterfaceMap = append(macInterfaceMap, &models.MacInterfaceMapItems0{
			MacAddress:     cfg.MacAddress,
			LogicalNicName: cfg.Name,
		})
	}
	return macInterfaceMap
}

func (r *InfraEnvReconciler) processNMStateConfig(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) ([]*models.HostStaticNetworkConfig, error) {
	var staticNetworkConfig []*models.HostStaticNetworkConfig
	var selector labels.Selector
	var err error

	//Find all NMStateConfig objects that are associated with the input infraEnv
	selector, err = metav1.LabelSelectorAsSelector(&infraEnv.Spec.NMStateConfigLabelSelector)
	if err != nil {
		return staticNetworkConfig, errors.Wrapf(err, "invalid label selector for InfraEnv %v", infraEnv)
	}

	if selector.Empty() {
		// If the user didn't specify any labels, it's probably because they don't want any NMStateConfigs,
		// not because they want *all of them*, so we return an empty slice.
		return staticNetworkConfig, nil
	}

	nmStateConfigs := &aiv1beta1.NMStateConfigList{}
	// Preserve the existing cluster-wide lookup; InfraEnv selectors can match NMStateConfigs across namespaces.
	if err = r.List(ctx, nmStateConfigs, &client.ListOptions{LabelSelector: selector}); err != nil {
		return staticNetworkConfig, errors.Wrapf(err, "failed to list nmstate configs for InfraEnv %v", infraEnv)
	}
	if len(nmStateConfigs.Items) == 0 {
		log.Warnf("no NMStateConfigs found matching selector %s for InfraEnv %s/%s", selector, infraEnv.Namespace, infraEnv.Name)
	}

	for _, nmStateConfig := range nmStateConfigs.Items {
		staticNetworkConfig = append(staticNetworkConfig, &models.HostStaticNetworkConfig{
			MacInterfaceMap: BuildMacInterfaceMap(log, nmStateConfig),
			NetworkYaml:     string(nmStateConfig.Spec.NetConfig.Raw),
		})
	}
	return staticNetworkConfig, nil
}

func (r *InfraEnvReconciler) setMissingClusterDeploymentConditionAndUpdateStatus(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, err error) {
	conditionsv1.SetStatusConditionNoHeartbeat(&infraEnv.Status.Conditions, conditionsv1.Condition{
		Type:    aiv1beta1.ImageCreatedCondition,
		Status:  corev1.ConditionUnknown,
		Reason:  aiv1beta1.MissingClusterDeploymentReason,
		Message: aiv1beta1.MissingClusterDeploymentReference + ": " + err.Error(),
	})
	if updateErr := r.Status().Update(ctx, infraEnv); updateErr != nil {
		log.WithError(updateErr).Error("failed to update infraEnv status")
	}
}

// GetsClusterDeployment
func (r *InfraEnvReconciler) getClusterDeploymentFromKube(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) (*hivev1.ClusterDeployment, bool, error) {
	var err error
	var requeue bool
	kubeKey := types.NamespacedName{
		Name:      infraEnv.Spec.ClusterRef.Name,
		Namespace: infraEnv.Spec.ClusterRef.Namespace,
	}
	clusterDeployment := &hivev1.ClusterDeployment{}

	// Retrieve clusterDeployment
	if err = r.Get(ctx, kubeKey, clusterDeployment); err == nil {
		return clusterDeployment, requeue, nil
	}
	errMsg := fmt.Sprintf("failed to get clusterDeployment with name %s in namespace %s",
		infraEnv.Spec.ClusterRef.Name, infraEnv.Spec.ClusterRef.Namespace)
	clientError := true
	if !k8serrors.IsNotFound(err) {
		requeue = true
		clientError = false
	}
	clusterDeploymentRefErr := newKubeAPIError(errors.Wrap(err, errMsg), clientError)
	return clusterDeployment, requeue, clusterDeploymentRefErr
}

func (r *InfraEnvReconciler) getClusterFromDB(ctx context.Context, log logrus.FieldLogger, clusterDeployment *hivev1.ClusterDeployment) (*common.Cluster, bool, error) {
	var err error
	var requeue bool

	cluster, err := r.Installer.GetClusterByKubeKey(types.NamespacedName{
		Name:      clusterDeployment.Name,
		Namespace: clusterDeployment.Namespace,
	})
	if err == nil {
		return cluster, requeue, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		requeue = true
		reason := "AgentClusterInstall is not defined in ClusterDeployment"
		if clusterDeployment.Spec.ClusterInstallRef != nil {
			reason = fmt.Sprintf("check AgentClusterInstall conditions: name %s in namespace %s",
				clusterDeployment.Spec.ClusterInstallRef.Name, clusterDeployment.Namespace)
		}
		msg := fmt.Sprintf("cluster does not exist: %s, %s", clusterDeployment.Name, reason)
		log.Error(msg)
		err = errors.New(msg)
		return cluster, requeue, common.NewApiError(http.StatusNotFound, err)
	}
	return cluster, requeue, common.NewApiError(http.StatusInternalServerError, err)
}

func (r *InfraEnvReconciler) getInternalInfraEnv(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, cluster *common.Cluster) (*common.InfraEnv, error) {
	var infraEnvInternal *common.InfraEnv
	var err error
	key := client.ObjectKeyFromObject(infraEnv)
	if infraEnvInternal, err = r.Installer.GetInfraEnvByKubeKey(key); errors.Is(err, gorm.ErrRecordNotFound) {
		return r.createInfraEnv(ctx, log, &key, infraEnv, cluster)
	}
	if err != nil {
		return infraEnvInternal, err
	}
	// Check for updates from user and update the infraenv
	updatedInfraEnv, err := r.updateInfraEnv(ctx, log, infraEnv, infraEnvInternal)
	if err != nil {
		log.WithError(err).Error("failed to update InfraEnv")
		return infraEnvInternal, err
	}
	return updatedInfraEnv, err
}

// reconcileInfraEnv creates the infraenv in the backend - which will generate the ISO for the cluster if needed - and will update the condition Reason and Message accordingly.
func (r *InfraEnvReconciler) reconcileInfraEnv(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) (ctrl.Result, error) {
	infraEnv.Status.AgentLabelSelector = metav1.LabelSelector{MatchLabels: map[string]string{aiv1beta1.InfraEnvNameLabel: infraEnv.Name}}
	var clusterDeployment *hivev1.ClusterDeployment
	var cluster *common.Cluster
	var requeue bool
	var err error

	if infraEnv.Spec.ClusterRef == nil {
		return r.updateInfraEnvStatus(ctx, log, infraEnv, nil)
	}

	// if clusterRef is set, fetch the cluster from DB. If it cannot be found, set the condition and return.
	clusterDeployment, requeue, err = r.getClusterDeploymentFromKube(ctx, log, infraEnv)
	if err != nil {
		// Update that we failed to retrieve the clusterDeployment
		r.setMissingClusterDeploymentConditionAndUpdateStatus(ctx, log, infraEnv, err)
		return ctrl.Result{Requeue: requeue}, nil
	}
	cluster, requeue, err = r.getClusterFromDB(ctx, log, clusterDeployment)
	if err != nil {
		r.setMissingClusterDeploymentConditionAndUpdateStatus(ctx, log, infraEnv, err)
		return ctrl.Result{Requeue: requeue}, nil
	}
	return r.updateInfraEnvStatus(ctx, log, infraEnv, cluster)
}

// reconcileNodeLabelPropagation lists all Agents belonging to this InfraEnv and
// propagates designated node labels from the InfraEnv to each Agent's spec.nodeLabels.
// This ensures that label changes on the InfraEnv are continuously reflected on all
// associated Agents, not only at Agent creation time.
func (r *InfraEnvReconciler) reconcileNodeLabelPropagation(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) error {
	agents := &aiv1beta1.AgentList{}
	if err := r.List(ctx, agents, client.InNamespace(infraEnv.Namespace),
		client.MatchingLabels{aiv1beta1.InfraEnvNameLabel: infraEnv.Name}); err != nil {
		return errors.Wrapf(err, "failed to list Agents for InfraEnv %s/%s", infraEnv.Namespace, infraEnv.Name)
	}

	var patchErrors []error
	for i := range agents.Items {
		agent := &agents.Items[i]
		patch := client.MergeFrom(agent.DeepCopy())

		// BMH controller owns nodeLabels for BMH-managed Agents — skip propagation
		// but clean up any stale inherited annotation
		if _, hasBMH := agent.ObjectMeta.Labels[AGENT_BMH_LABEL]; hasBMH {
			if clearInheritedAnnotation(agent) {
				if err := r.Patch(ctx, agent, patch); err != nil {
					log.WithError(err).Errorf("failed to clear inherited annotation on BMH-managed Agent %s/%s",
						agent.Namespace, agent.Name)
					patchErrors = append(patchErrors, err)
				}
			}
			continue
		}

		if propagateInfraEnvNodeLabels(log, infraEnv, agent) {
			if err := r.Patch(ctx, agent, patch); err != nil {
				log.WithError(err).Errorf("failed to patch Agent %s/%s with propagated node labels",
					agent.Namespace, agent.Name)
				patchErrors = append(patchErrors, err)
				continue
			}
			log.Infof("propagated node labels to Agent %s/%s", agent.Namespace, agent.Name)
		}
	}

	if len(patchErrors) > 0 {
		return errors.Errorf("failed to patch %d Agent(s) during node label propagation", len(patchErrors))
	}
	return nil
}

// getSSHAuthorizedKey returns the SSH key for the discovery image, which has currentKey now. When
// SSHAuthorizedKeySecretRef is set, the key comes from that Secret, and the result is reported in the
// SSHKeySecretAvailable condition.
func (r *InfraEnvReconciler) getSSHAuthorizedKey(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, currentKey string) (string, error) {
	if infraEnv.Spec.SSHAuthorizedKeySecretRef == nil {
		conditionsv1.RemoveStatusCondition(&infraEnv.Status.Conditions, aiv1beta1.SSHKeySecretAvailableCondition)
		return infraEnv.Spec.SSHAuthorizedKey, nil
	}

	result, err := getSSHKeyFromSecret(ctx, log, r.Client, r.APIReader, infraEnv, infraEnv.Spec.SSHAuthorizedKeySecretRef.Name, true)
	if err != nil {
		return "", errors.Wrap(err, "failed to get the SSH key from SSHAuthorizedKeySecretRef")
	}

	condition := conditionsv1.Condition{
		Type:    aiv1beta1.SSHKeySecretAvailableCondition,
		Status:  corev1.ConditionTrue,
		Reason:  aiv1beta1.SSHKeySecretFoundReason,
		Message: result.message,
	}
	if result.generated {
		condition.Reason = aiv1beta1.SSHKeySecretGeneratedReason
	}
	sshAuthorizedKey := result.publicKey
	if sshAuthorizedKey == "" {
		sshAuthorizedKey = currentKey
		condition.Status = corev1.ConditionFalse
		condition.Reason = aiv1beta1.SSHKeySecretInvalidReason
		if currentKey == "" {
			condition.Message += ". The discovery image has no SSH key"
		} else {
			condition.Message += ". The discovery image keeps its current SSH key"
		}
	}
	conditionsv1.SetStatusConditionNoHeartbeat(&infraEnv.Status.Conditions, condition)
	return sshAuthorizedKey, nil
}

func CreateInfraEnvParams(infraEnv *aiv1beta1.InfraEnv, imageType models.ImageType, pullSecret string, clusterID *strfmt.UUID, openshiftVersion, osStream string) installer.RegisterInfraEnvParams {
	createParams := installer.RegisterInfraEnvParams{
		InfraenvCreateParams: &models.InfraEnvCreateParams{
			Name:                         &infraEnv.Name,
			ImageType:                    imageType,
			IgnitionConfigOverride:       infraEnv.Spec.IgnitionConfigOverride,
			PullSecret:                   &pullSecret,
			SSHAuthorizedKey:             &infraEnv.Spec.SSHAuthorizedKey,
			CPUArchitecture:              infraEnv.Spec.CpuArchitecture,
			ClusterID:                    clusterID,
			OpenshiftVersion:             openshiftVersion,
			OsStream:                     osStream,
			AdditionalTrustBundle:        infraEnv.Spec.AdditionalTrustBundle,
			NetworkDiscoveryDelaySeconds: infraEnv.Spec.NetworkDiscoveryDelaySeconds,
		},
	}
	if infraEnv.Spec.Proxy != nil {
		proxy := &models.Proxy{
			HTTPProxy:  &infraEnv.Spec.Proxy.HTTPProxy,
			HTTPSProxy: &infraEnv.Spec.Proxy.HTTPSProxy,
			NoProxy:    &infraEnv.Spec.Proxy.NoProxy,
		}
		createParams.InfraenvCreateParams.Proxy = proxy
	}

	if len(infraEnv.Spec.AdditionalNTPSources) > 0 {
		createParams.InfraenvCreateParams.AdditionalNtpSources = swag.String(strings.Join(infraEnv.Spec.AdditionalNTPSources[:], ","))
	}
	if len(infraEnv.Spec.NTPSources) > 0 {
		createParams.InfraenvCreateParams.NtpSources = swag.String(strings.Join(infraEnv.Spec.NTPSources[:], ","))
	}

	if len(infraEnv.Spec.KernelArguments) > 0 {
		createParams.InfraenvCreateParams.KernelArguments = internalKernelArgs(infraEnv.Spec.KernelArguments)
	}

	return createParams
}

// Returns OSImageVersion according to the specified property in InfraEnv
// Priority is given to the OSImageVersion specified in the InfraEnv
// If there's a cluster reference, return cluster's OpenshiftVersion
// If OsImageVersion is specified, return value or fallback to latest if missing from ASC
func (r *InfraEnvReconciler) getOSImageVersion(log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, cluster *common.Cluster, osStream string) (string, error) {
	osImageVersion := infraEnv.Spec.OSImageVersion

	if cluster != nil && osImageVersion == "" {
		return cluster.OpenshiftVersion, nil
	}

	// Only validate OS image if image service is enabled
	if osImageVersion == "" || !r.ImageServiceEnabled {
		return "", nil
	}
	imageType := infraenv.GetInfraEnvIsoImageType(log, infraEnv.Spec.CpuArchitecture, infraEnv.Spec.ImageType, r.Config.ImageType)
	if _, err := r.OsImages.GetOsImage(osImageVersion, infraEnv.Spec.CpuArchitecture, osStream, string(imageType)); err != nil {
		msg := "Specified OSImageVersion is missing from AgentServiceConfig"
		log.WithError(err).Error(msg)
		return "", common.NewApiError(http.StatusNotFound, errors.New(msg))
	}
	return osImageVersion, nil
}

// getOSStream returns the OS stream for the InfraEnv. Priority is given to Spec.OSStream;
// if empty and a cluster is referenced, the cluster's OsStream is used.
func (r *InfraEnvReconciler) getOSStream(infraEnv *aiv1beta1.InfraEnv, cluster *common.Cluster) string {
	osStream := infraEnv.Spec.OSStream
	if cluster != nil && osStream == "" {
		osStream = cluster.OsStream
	}

	return osStream
}

func (r *InfraEnvReconciler) createInfraEnv(ctx context.Context, log logrus.FieldLogger, key *types.NamespacedName,
	infraEnv *aiv1beta1.InfraEnv, cluster *common.Cluster) (*common.InfraEnv, error) {

	osStream := r.getOSStream(infraEnv, cluster)
	osImageVersion, err := r.getOSImageVersion(log, infraEnv, cluster, osStream)
	if err != nil {
		log.WithError(err).Error("failed to get OS image version")
		return nil, err
	}

	pullSecret, err := r.PullSecretHandler.GetValidPullSecret(ctx, getPullSecretKey(infraEnv.Namespace, infraEnv.Spec.PullSecretRef))
	if err != nil {
		log.WithError(err).Error("failed to get pull secret")
		return nil, err
	}

	var clusterID *strfmt.UUID
	if cluster != nil {
		clusterID = cluster.ID
	}
	imageType := infraenv.GetInfraEnvIsoImageType(log, infraEnv.Spec.CpuArchitecture, infraEnv.Spec.ImageType, r.Config.ImageType)
	createParams := CreateInfraEnvParams(infraEnv, imageType, pullSecret, clusterID, osImageVersion, osStream)

	sshAuthorizedKey, err := r.getSSHAuthorizedKey(ctx, log, infraEnv, "")
	if err != nil {
		return nil, err
	}
	createParams.InfraenvCreateParams.SSHAuthorizedKey = &sshAuthorizedKey

	staticNetworkConfig, err := r.processNMStateConfig(ctx, log, infraEnv)
	if err != nil {
		return nil, err
	}
	if len(staticNetworkConfig) > 0 {
		log.Infof("the amount of nmStateConfigs included in the image is: %d", len(staticNetworkConfig))
		createParams.InfraenvCreateParams.StaticNetworkConfig = staticNetworkConfig
	}

	mirrorRegistryConfiguration, err := r.processMirrorRegistryConfig(ctx, log, infraEnv)
	if err != nil {
		return nil, err
	}

	return r.Installer.RegisterInfraEnvInternal(ctx, key, mirrorRegistryConfiguration, createParams)
}

func (r *InfraEnvReconciler) deregisterInfraEnv(ctx context.Context, log logrus.FieldLogger, key types.NamespacedName) error {
	infraEnv, err := r.Installer.GetInfraEnvByKubeKey(key)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// Indicates the InfraEnv is already deleted from DB or never existed
		return nil
	}
	if err != nil {
		return err
	}

	if err = r.Installer.DeregisterInfraEnvInternal(ctx, installer.DeregisterInfraEnvParams{
		InfraEnvID: *infraEnv.ID,
	}); err != nil {
		return err
	}
	log.Infof("InfraEnv deregistered: %s", infraEnv.ID)
	return nil
}

func (r *InfraEnvReconciler) populateEventsURL(log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, internalInfraEnv *common.InfraEnv) error {
	if internalInfraEnv == nil || infraEnv.Status.InfraEnvDebugInfo.EventsURL != "" {
		return nil
	}
	id := internalInfraEnv.ID.String()
	tokenGen := gencrypto.CryptoPair{JWTKeyType: gencrypto.InfraEnvKey, JWTKeyValue: id}
	eventUrl, err := generateEventsURL(r.ServiceBaseURL, r.AuthType, tokenGen, "infra_env_id", id)
	if err != nil {
		log.WithError(err).Error("failed to generate Events URL")
		return err
	}
	infraEnv.Status.InfraEnvDebugInfo.EventsURL = eventUrl
	return nil
}

func (r *InfraEnvReconciler) setSignedBootArtifactURLs(infraEnv *aiv1beta1.InfraEnv, initrdURL, infraEnvID string) error {
	signedInitrdURL, err := signURL(initrdURL, r.AuthType, infraEnvID, gencrypto.InfraEnvKey)
	if err != nil {
		return err
	}
	infraEnv.Status.BootArtifacts.InitrdURL = signedInitrdURL

	builder := &installer.V2DownloadInfraEnvFilesURL{
		InfraEnvID: strfmt.UUID(infraEnvID),
		FileName:   "ipxe-script",
	}
	if infraEnv.Spec.IPXEScriptType == aiv1beta1.BootOrderControl {
		builder.IpxeScriptType = swag.String(bminventory.BootOrderControl)
	}
	filesURL, err := builder.Build()
	if err != nil {
		return err
	}
	scriptURL, err := url.Parse(r.ServiceBaseURL)
	if err != nil {
		return err
	}
	// ASC may be configured to use http in ipxe artifact URLs so that all ipxe clients could consume those
	if r.InsecureIPXEURLs {
		scriptURL.Scheme = "http"
	}
	scriptURL.Path = path.Join(scriptURL.Path, filesURL.Path)
	scriptURL.RawQuery = filesURL.RawQuery

	infraEnv.Status.BootArtifacts.IpxeScriptURL, err = signURL(scriptURL.String(), r.AuthType, infraEnvID, gencrypto.InfraEnvKey)
	if err != nil {
		return err
	}

	builder = &installer.V2DownloadInfraEnvFilesURL{
		InfraEnvID: strfmt.UUID(infraEnvID),
		FileName:   "discovery.ign",
	}
	filesURL, err = builder.Build()
	if err != nil {
		return err
	}
	ignitionURL, err := url.Parse(r.ServiceBaseURL)
	if err != nil {
		return err
	}
	ignitionURL.Path = path.Join(ignitionURL.Path, filesURL.Path)
	ignitionURL.RawQuery = filesURL.RawQuery

	infraEnv.Status.BootArtifacts.DiscoveryIgnitionURL, err = signURL(ignitionURL.String(), r.AuthType, infraEnvID, gencrypto.InfraEnvKey)
	if err != nil {
		return err
	}

	return nil
}

func (r *InfraEnvReconciler) initrdSchemeChanged(initrdURL string) (bool, error) {
	u, err := url.Parse(initrdURL)
	if err != nil {
		return false, err
	}
	desiredScheme := "https"
	if r.InsecureIPXEURLs {
		desiredScheme = "http"
	}
	return u.Scheme != desiredScheme, nil
}

func generateStaticNetworkConfigDownloadURL(baseURL string, infraEnvId string, authType auth.AuthType) (string, error) {
	builder := &installer.V2DownloadInfraEnvFilesURL{
		InfraEnvID: strfmt.UUID(infraEnvId),
		FileName:   "static-network-config",
	}
	u, err := builder.Build()
	if err != nil {
		return "", err
	}

	downloadURL := fmt.Sprintf("%s%s", baseURL, u.RequestURI())
	if authType != auth.TypeLocal {
		return downloadURL, nil
	}

	downloadURL, err = gencrypto.SignURL(downloadURL, infraEnvId, gencrypto.InfraEnvKey)
	if err != nil {
		return "", errors.Wrapf(err, "failed to sign static network config download URL for infraenv %s", infraEnvId)
	}

	return downloadURL, nil
}

func (r *InfraEnvReconciler) setStaticNetworkDownloadURL(log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, internalInfraEnv *common.InfraEnv) {
	if infraEnv.Status.InfraEnvDebugInfo.StaticNetworkDownloadURL != "" || internalInfraEnv.StaticNetworkConfig == "" {
		return
	}
	var err error
	infraEnv.Status.InfraEnvDebugInfo.StaticNetworkDownloadURL, err = generateStaticNetworkConfigDownloadURL(r.ServiceBaseURL, internalInfraEnv.ID.String(), r.AuthType)
	if err != nil {
		r.Log.Errorf("Unable to generate static network config download URL for infraenv with ID %s", internalInfraEnv.ID.String())
	}
}

func (r *InfraEnvReconciler) updateISODownloadURL(log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, internalInfraEnv *common.InfraEnv) bool {
	if infraEnv.Status.ISODownloadURL == internalInfraEnv.DownloadURL {
		return false
	}
	log.Infof("ISODownloadURL changed from %s to %s", infraEnv.Status.ISODownloadURL, internalInfraEnv.DownloadURL)
	infraEnv.Status.ISODownloadURL = internalInfraEnv.DownloadURL
	imageCreatedAt := metav1.NewTime(time.Time(internalInfraEnv.GeneratedAt))
	infraEnv.Status.CreatedTime = &imageCreatedAt
	return true
}

// update boot artifacts URL if IPXE insecure setting was changed or if the ISO was updated (only if image service is enabled)
func (r *InfraEnvReconciler) setBootArtifactURLs(log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, internalInfraEnv *common.InfraEnv, isoUpdated bool) error {
	var bootArtifactURLs *imageservice.BootArtifactURLs
	var err error
	var osImage *models.OsImage
	if osImage, err = r.OsImages.GetOsImageOrLatest(internalInfraEnv.OpenshiftVersion, internalInfraEnv.CPUArchitecture, internalInfraEnv.OsStream, ""); err != nil {
		return err
	}
	if bootArtifactURLs, err = imageservice.GetBootArtifactURLs(r.ImageServiceBaseURL, internalInfraEnv.ID.String(), osImage, r.InsecureIPXEURLs); err != nil {
		return err
	}

	infraEnv.Status.BootArtifacts.KernelURL = bootArtifactURLs.KernelURL
	infraEnv.Status.BootArtifacts.RootfsURL = bootArtifactURLs.RootFSURL

	schemeUpdated, err := r.initrdSchemeChanged(infraEnv.Status.BootArtifacts.InitrdURL)
	if err != nil {
		return err
	}
	if schemeUpdated || isoUpdated {
		if err = r.setSignedBootArtifactURLs(infraEnv, bootArtifactURLs.InitrdURL, internalInfraEnv.ID.String()); err != nil {
			return err
		}
	}
	return nil
}

// Update status. Set URLs only if image service is enabled.
func (r *InfraEnvReconciler) updateInfraEnvStatus(
	ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, cluster *common.Cluster) (ctrl.Result, error) {
	var err error
	var isoUpdated bool
	var internalInfraEnv *common.InfraEnv

	internalInfraEnv, err = r.getInternalInfraEnv(ctx, log, infraEnv, cluster)
	if err != nil {
		return r.handleInfraEnvReconciliationError(ctx, log, infraEnv, err, internalInfraEnv)
	}

	if err = r.populateEventsURL(log, infraEnv, internalInfraEnv); err != nil {
		return ctrl.Result{Requeue: true}, nil
	}

	r.setStaticNetworkDownloadURL(log, infraEnv, internalInfraEnv)

	message := aiv1beta1.InfraEnvAvailableMessage
	if r.ImageServiceEnabled {
		isoUpdated = r.updateISODownloadURL(log, infraEnv, internalInfraEnv)

		if err = r.setBootArtifactURLs(log, infraEnv, internalInfraEnv, isoUpdated); err != nil {
			return r.handleInfraEnvReconciliationError(ctx, log, infraEnv, err, internalInfraEnv)
		}
		message = fmt.Sprintf("%s: %s", message, aiv1beta1.ImageStateCreated)
	}

	conditionsv1.SetStatusConditionNoHeartbeat(&infraEnv.Status.Conditions, conditionsv1.Condition{
		Type:    aiv1beta1.ImageCreatedCondition,
		Status:  corev1.ConditionTrue,
		Reason:  aiv1beta1.InfraEnvAvailableReason,
		Message: message,
	})

	if updateErr := r.Status().Update(ctx, infraEnv); updateErr != nil {
		log.WithError(updateErr).Error("failed to update infraEnv status")
		return ctrl.Result{Requeue: true}, nil
	}
	return ctrl.Result{Requeue: false}, nil
}

// Add conditions on ISO generation if relevant. Ignore errors if they mean it's just an image generation in progress.
// Returns requeue, requeueAfter and error to handle reconciliation accordingly
func (r *InfraEnvReconciler) setConditionsFromError(log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, err error) (bool, time.Duration, error) {
	var currentReason string
	// TODO: Checking currentCondition as a workaround until MGMT-4695 get resolved.
	// If the current condition is in an error state, avoid clearing it up.
	if currentCondition := conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition); currentCondition != nil {
		currentReason = currentCondition.Reason
	}
	if imageBeingCreated(err) {
		// Not an actual error, just an image generation in progress.
		if currentReason != aiv1beta1.ImageCreationErrorReason {
			log.Infof("Image %s being prepared", infraEnv.Name)
			conditionsv1.SetStatusConditionNoHeartbeat(&infraEnv.Status.Conditions, conditionsv1.Condition{
				Type:    aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  aiv1beta1.ImageCreatedReason,
				Message: aiv1beta1.ImageStateCreated,
			})
		}
		return true, defaultRequeueAfterPerRecoverableError, nil
	}

	// Actual errors
	log.WithError(err).Error("infraEnv reconcile failed")
	var (
		requeueAfter time.Duration = defaultRequeueAfterPerRecoverableError
		errMsg       string        = " due to an internal error: " + err.Error()
		requeue      bool          = true
	)

	if isClientError(err) { // errors it can't recover from
		requeue = false
		errMsg = ": " + err.Error()
		requeueAfter = 0
		err = nil // clear the error, to avoid requeue.
	}
	conditionsv1.SetStatusConditionNoHeartbeat(&infraEnv.Status.Conditions, conditionsv1.Condition{
		Type:    aiv1beta1.ImageCreatedCondition,
		Status:  corev1.ConditionFalse,
		Reason:  aiv1beta1.ImageCreationErrorReason,
		Message: aiv1beta1.ImageStateFailedToCreate + errMsg,
	})
	// In a case of an error, clear the download URL.
	log.Debugf("cleanup up ISODownloadURL due to %s", errMsg)
	infraEnv.Status.ISODownloadURL = ""
	infraEnv.Status.CreatedTime = nil
	return requeue, requeueAfter, err
}

func (r *InfraEnvReconciler) handleInfraEnvReconciliationError(
	ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv, err error, internalInfraEnv *common.InfraEnv) (ctrl.Result, error) {

	if r.populateEventsURL(log, infraEnv, internalInfraEnv) != nil {
		return ctrl.Result{Requeue: true}, nil
	}

	if !r.ImageServiceEnabled {
		return ctrl.Result{Requeue: false}, nil
	}

	var requeue bool
	var requeueAfter time.Duration

	requeue, requeueAfter, err = r.setConditionsFromError(log, infraEnv, err)

	if updateErr := r.Status().Update(ctx, infraEnv); updateErr != nil {
		log.WithError(updateErr).Error("failed to update infraEnv status")
	}
	return ctrl.Result{Requeue: requeue, RequeueAfter: requeueAfter}, err
}

func imageBeingCreated(err error) bool {
	return IsHTTPError(err, http.StatusConflict)
}

func (r *InfraEnvReconciler) mapNMStateConfigToInfraEnv(ctx context.Context, nmStateConfig client.Object) []reconcile.Request {
	log := logutil.FromContext(ctx, r.Log).WithFields(
		logrus.Fields{
			"nmstate_config":           nmStateConfig.GetName(),
			"nmstate_config_namespace": nmStateConfig.GetNamespace(),
		})
	infraEnvs := &aiv1beta1.InfraEnvList{}
	// Search all namespaces to match the cluster-wide NMStateConfig lookup above.
	if err := r.List(ctx, infraEnvs); err != nil {
		log.WithError(err).Debug("failed to list InfraEnvs")
		return []reconcile.Request{}
	}

	reply := make([]reconcile.Request, 0, len(infraEnvs.Items))
	nmStateConfigLabels := labels.Set(nmStateConfig.GetLabels())
	for _, infraEnv := range infraEnvs.Items {
		selector, err := metav1.LabelSelectorAsSelector(&infraEnv.Spec.NMStateConfigLabelSelector)
		if err != nil {
			log.WithError(err).Warnf("failed to parse NMStateConfig label selector for InfraEnv %s/%s", infraEnv.Namespace, infraEnv.Name)
			continue
		}
		if selector.Empty() || !selector.Matches(nmStateConfigLabels) {
			continue
		}

		log.Debugf("Detected NMState config for InfraEnv: %s in namespace: %s", infraEnv.Name, infraEnv.Namespace)
		reply = append(reply, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: infraEnv.Namespace,
			Name:      infraEnv.Name,
		}})
	}
	return reply
}

func (r *InfraEnvReconciler) SetupWithManager(mgr ctrl.Manager) error {

	mapClusterDeploymentToInfraEnv := func(ctx context.Context, clusterDeployment client.Object) []reconcile.Request {
		log := logutil.FromContext(ctx, r.Log).WithFields(
			logrus.Fields{
				"cluster_deployment":           clusterDeployment.GetName(),
				"cluster_deployment_namespace": clusterDeployment.GetNamespace(),
			})
		infraEnvs := &aiv1beta1.InfraEnvList{}
		if err := r.List(ctx, infraEnvs); err != nil {
			log.Debugf("failed to list InfraEnvs")
			return []reconcile.Request{}
		}

		reply := make([]reconcile.Request, 0, len(infraEnvs.Items))
		for _, infraEnv := range infraEnvs.Items {
			if infraEnv.Spec.ClusterRef != nil && infraEnv.Spec.ClusterRef.Name == clusterDeployment.GetName() &&
				infraEnv.Spec.ClusterRef.Namespace == clusterDeployment.GetNamespace() {
				reply = append(reply, reconcile.Request{NamespacedName: types.NamespacedName{
					Namespace: infraEnv.Namespace,
					Name:      infraEnv.Name,
				}})
			}
		}
		return reply
	}

	mapSecretToInfraEnv := func(ctx context.Context, ps client.Object) []reconcile.Request {
		log := logutil.FromContext(ctx, r.Log).WithFields(
			logrus.Fields{
				"pull_secret":           ps.GetName(),
				"pull_secret_namespace": ps.GetNamespace(),
			})
		// PullSecretRef and SSHAuthorizedKeySecretRef are LocalObjectReferences, which means they must exist in the
		// same namespace. Let's get only the InfraEnvs from the Secret's namespace.
		infraEnvs := &aiv1beta1.InfraEnvList{}
		if err := r.List(ctx, infraEnvs, &client.ListOptions{Namespace: ps.GetNamespace()}); err != nil {
			log.Debugf("failed to list InfraEnvs")
			return []reconcile.Request{}
		}
		reply := make([]reconcile.Request, 0, len(infraEnvs.Items))
		for _, infraEnv := range infraEnvs.Items {
			if (infraEnv.Spec.PullSecretRef != nil && infraEnv.Spec.PullSecretRef.Name == ps.GetName()) ||
				(infraEnv.Spec.SSHAuthorizedKeySecretRef != nil && infraEnv.Spec.SSHAuthorizedKeySecretRef.Name == ps.GetName()) {
				reply = append(reply, reconcile.Request{NamespacedName: types.NamespacedName{
					Namespace: infraEnv.Namespace,
					Name:      infraEnv.Name,
				}})
			}
		}
		return reply
	}

	infraEnvUpdates := r.CRDEventsHandler.GetInfraEnvUpdates()
	return ctrl.NewControllerManagedBy(mgr).
		For(&aiv1beta1.InfraEnv{}).
		Watches(&aiv1beta1.NMStateConfig{}, handler.EnqueueRequestsFromMapFunc(r.mapNMStateConfigToInfraEnv)).
		Watches(&hivev1.ClusterDeployment{}, handler.EnqueueRequestsFromMapFunc(mapClusterDeploymentToInfraEnv)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(mapSecretToInfraEnv)).
		WatchesRawSource(source.Channel(infraEnvUpdates, &handler.EnqueueRequestForObject{})).
		Complete(r)
}

// processMirrorRegistryConfig retrieves the mirror registry configuration from the referenced ConfigMap
func (r *InfraEnvReconciler) processMirrorRegistryConfig(ctx context.Context, log logrus.FieldLogger, infraEnv *aiv1beta1.InfraEnv) (*common.MirrorRegistryConfiguration, error) {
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
