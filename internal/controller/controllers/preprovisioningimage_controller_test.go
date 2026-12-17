package controllers

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/google/uuid"
	metal3_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/ginkgo/extensions/table"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/ignition"
	"github.com/openshift/assisted-service/internal/oc"
	"github.com/openshift/assisted-service/internal/versions"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/restapi/operations/installer"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	"github.com/pkg/errors"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newPreprovisioningImageRequest(image *metal3_v1alpha1.PreprovisioningImage) ctrl.Request {
	namespacedName := types.NamespacedName{
		Namespace: image.ObjectMeta.Namespace,
		Name:      image.ObjectMeta.Name,
	}
	return ctrl.Request{NamespacedName: namespacedName}
}

func newPreprovisioningImage(name, namespace, labelKey, labelValue, bmhName string) *metal3_v1alpha1.PreprovisioningImage {
	return &metal3_v1alpha1.PreprovisioningImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    AddLabel(nil, labelKey, labelValue),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "metal3.io/v1alpha1",
				Kind:       "BareMetalHost",
				Name:       bmhName,
				UID:        "test-bmh-uid",
			}},
			Finalizers: []string{PreprovisioningImageFinalizerName},
		},
		Spec: metal3_v1alpha1.PreprovisioningImageSpec{
			AcceptFormats: []metal3_v1alpha1.ImageFormat{
				metal3_v1alpha1.ImageFormatISO,
				metal3_v1alpha1.ImageFormatInitRD,
			},
		},
	}
}

func newInfraEnv(name, namespace string, spec aiv1beta1.InfraEnvSpec) *aiv1beta1.InfraEnv {
	return &aiv1beta1.InfraEnv{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(uuid.New().String()),
		},
		Spec: spec,
	}
}

func isRebootPatchData(obj client.Object, data []byte) bool {
	if _, ok := obj.(*metal3_v1alpha1.BareMetalHost); !ok {
		return false
	}
	md := patchDataField(data, "metadata")
	anns, _ := md["annotations"].(map[string]interface{})
	_, ok := anns[BMH_REBOOT_ANNOTATION]
	return ok
}

// conflictInjectingClient wraps another client and, on the first BMH reboot
// annotation write, applies an out-of-band change and reports a conflict. It
// counts how many reboot writes eventually reached the underlying client.
type conflictInjectingClient struct {
	client.Client
	ownershipChange        bool
	releasedClaim          bool
	injectConflict         bool
	successfulRebootWrites int
	attemptedRebootWrites  int
}

func (ci *conflictInjectingClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	if isRebootPatchData(obj, data) {
		ci.attemptedRebootWrites++
		live := &metal3_v1alpha1.BareMetalHost{}
		if getErr := ci.Client.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, live); getErr != nil {
			return getErr
		}
		md := patchDataField(data, "metadata")
		rv, _ := md["resourceVersion"].(string)
		if rv != live.ResourceVersion {
			return k8serrors.NewConflict(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName(), fmt.Errorf("reboot patch resourceVersion %q does not match live object %q", rv, live.ResourceVersion))
		}
	}
	if ci.injectConflict && isRebootPatchData(obj, data) {
		ci.injectConflict = false
		liveBMH, ok := obj.(*metal3_v1alpha1.BareMetalHost)
		if !ok {
			return k8serrors.NewConflict(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName(), fmt.Errorf("the object has been modified"))
		}
		outOfBand := liveBMH.DeepCopy()
		if ci.ownershipChange {
			outOfBand.Spec.ConsumerRef = &corev1.ObjectReference{
				APIVersion: "machine.openshift.io/v1beta1",
				Kind:       "Machine",
				Namespace:  "openshift-machine-api",
				Name:       "other-machine",
			}
			if anns := outOfBand.GetAnnotations(); anns != nil {
				delete(anns, BMH_CONSUMER_CLAIM_ANNOTATION)
			}
		}
		if ci.releasedClaim {
			outOfBand.Spec.ConsumerRef = nil
			if anns := outOfBand.GetAnnotations(); anns != nil {
				delete(anns, BMH_CONSUMER_CLAIM_ANNOTATION)
			}
		}
		if anns := outOfBand.GetAnnotations(); anns != nil {
			delete(anns, BMH_REBOOT_ANNOTATION)
		}
		setAnnotation(&outOfBand.ObjectMeta, "example.com/unrelated", "1")
		if patchErr := ci.Client.Patch(ctx, outOfBand, client.MergeFrom(liveBMH.DeepCopy())); patchErr != nil {
			return patchErr
		}
		return k8serrors.NewConflict(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName(), fmt.Errorf("the object has been modified"))
	}
	err = ci.Client.Patch(ctx, obj, patch, opts...)
	if err == nil && isRebootPatchData(obj, data) {
		ci.successfulRebootWrites++
	}
	return err
}

// staticBMHClient serves a frozen snapshot of the BMH on every Get; everything else delegates.
type staticBMHClient struct {
	client.Client
	snapshot *metal3_v1alpha1.BareMetalHost
}

func (s *staticBMHClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if bh, ok := obj.(*metal3_v1alpha1.BareMetalHost); ok && key.Name == s.snapshot.Name && key.Namespace == s.snapshot.Namespace {
		*bh = *s.snapshot
		return nil
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

var _ = Describe("PreprovisioningImage reconcile", func() {
	var (
		c                     client.Client
		pr                    *PreprovisioningImageReconciler
		mockCtrl              *gomock.Controller
		mockInstallerInternal *bminventory.MockInstallerInternals
		mockCRDEventsHandler  *MockCRDEventsHandler
		mockVersionHandler    *versions.MockHandler
		mockOcRelease         *oc.MockRelease
		mockBMOUtils          *MockBMOUtils
		ctx                   = context.Background()
		infraEnvID, clusterID strfmt.UUID
		backendInfraEnv       *common.InfraEnv
		backendCluster        *common.Cluster
		downloadURL           = "https://downloadurl"
		rootfsURL             = "https://rootfs.example.com"
		kernelURL             = "https://kernel.example.com"
		initrdURL             = "https://initrd.example.com"
		infraEnvArch          = "x86_64"
		infraEnv              *aiv1beta1.InfraEnv
		ppi                   *metal3_v1alpha1.PreprovisioningImage
		bmh                   *metal3_v1alpha1.BareMetalHost
		hubReleaseImage       = "quay.io/openshift-release-dev/ocp-release@sha256:5fdcafc349e184af11f71fe78c0c87531b9df123c664ff1ac82711dc15fa1532"
		clusterVersion        *configv1.ClusterVersion
		defaultIronicImage    = "ironic-agent-image:latest"
		ironicServiceIPs      = []string{"198.51.100.1", "2001:db8::dead:beee"}
		ironicInspectorIPs    = []string{"198.51.100.2", "2001:db8::dead:beef"}
	)

	BeforeEach(func() {
		schemes := runtime.NewScheme()
		Expect(configv1.AddToScheme(schemes)).To(Succeed())
		Expect(metal3_v1alpha1.AddToScheme(schemes)).To(Succeed())
		Expect(aiv1beta1.AddToScheme(schemes)).To(Succeed())
		c = fakeclient.NewClientBuilder().WithScheme(schemes).
			WithStatusSubresource(&metal3_v1alpha1.PreprovisioningImage{}, &aiv1beta1.InfraEnv{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		mockCRDEventsHandler = NewMockCRDEventsHandler(mockCtrl)
		mockVersionHandler = versions.NewMockHandler(mockCtrl)
		mockOcRelease = oc.NewMockRelease(mockCtrl)
		mockBMOUtils = NewMockBMOUtils(mockCtrl)
		infraEnvID = strfmt.UUID(uuid.New().String())
		clusterID = strfmt.UUID(uuid.New().String())
		backendInfraEnv = &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID}}
		backendCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &clusterID,
			MachineNetworks: []*models.MachineNetwork{
				{Cidr: "198.51.100.1/24"},
			},
		}}
		mockInstallerInternal.EXPECT().GetClusterInternal(gomock.Any(), installer.V2GetClusterParams{ClusterID: clusterID}).Return(backendCluster, nil).AnyTimes()

		bmh = &metal3_v1alpha1.BareMetalHost{ObjectMeta: metav1.ObjectMeta{Name: "testBMH", Namespace: testNamespace, UID: "test-bmh-uid"}}
		Expect(c.Create(ctx, bmh)).To(BeNil())
		pr = &PreprovisioningImageReconciler{
			Client:           c,
			Log:              common.GetTestLog(),
			Installer:        mockInstallerInternal,
			CRDEventsHandler: mockCRDEventsHandler,
			VersionsHandler:  mockVersionHandler,
			OcRelease:        mockOcRelease,
			Config: PreprovisioningImageControllerConfig{
				BaremetalIronicAgentImage:       defaultIronicImage,
				BaremetalIronicAgentImageForArm: "ironic-agent-arm64:latest",
			},
			BMOUtils: mockBMOUtils,
		}
		clusterVersion = &configv1.ClusterVersion{
			ObjectMeta: metav1.ObjectMeta{Name: "version"},
			Spec:       configv1.ClusterVersionSpec{ClusterID: configv1.ClusterID(uuid.New().String())},
			Status: configv1.ClusterVersionStatus{
				Desired: configv1.Release{Image: hubReleaseImage, Version: "4.12.0-rc.3"},
			},
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	// seedPositiveClaim marks the test BMH as reserved by the agent
	// controller for the given InfraEnv, so the PPI controller may treat
	// the host as BMAC-owned.
	seedPositiveClaim := func(env *aiv1beta1.InfraEnv) {
		bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}
		live := &metal3_v1alpha1.BareMetalHost{}
		Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "unexpected result")
		if live.Labels == nil {
			live.Labels = map[string]string{}
		}
		live.Labels[BMH_INFRA_ENV_LABEL] = env.Name
		live.Spec.ConsumerRef = &corev1.ObjectReference{
			APIVersion: aiv1beta1.GroupVersion.String(),
			Kind:       "InfraEnv",
			Namespace:  env.Namespace,
			Name:       env.Name,
			UID:        env.UID,
		}
		if live.Annotations == nil {
			live.Annotations = map[string]string{}
		}
		live.Annotations[BMH_CONSUMER_CLAIM_ANNOTATION] = recordedBMHClaimReceipt(&corev1.ObjectReference{Namespace: env.Namespace, Name: env.Name, UID: env.UID})
		Expect(c.Update(ctx, live)).To(Succeed(), "unexpected result")
	}

	setInfraEnvIronicConfig := func() {
		conf, err := ignition.GenerateIronicConfig(getUrlFromIP(ironicServiceIPs[0]), getUrlFromIP(ironicInspectorIPs[0]), *backendInfraEnv, defaultIronicImage)
		Expect(err).NotTo(HaveOccurred(), "unexpected result")
		backendInfraEnv.InternalIgnitionConfigOverride = string(conf)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil).AnyTimes()
	}

	Context("reconcile new PreprovisioningImage - success", func() {
		BeforeEach(func() {
			infraEnv = newInfraEnv("testInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{})
			infraEnv.Status.ISODownloadURL = downloadURL
			infraEnv.Status.BootArtifacts.RootfsURL = rootfsURL
			infraEnv.Status.BootArtifacts.KernelURL = kernelURL
			infraEnv.Status.BootArtifacts.InitrdURL = initrdURL
			createdAt := metav1.Now().Add(-InfraEnvImageCooldownPeriod)
			infraEnv.Status.CreatedTime = &metav1.Time{Time: createdAt}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			ppi = newPreprovisioningImage("testPPI", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
			Expect(c.Create(ctx, ppi)).To(BeNil())
			mockBMOUtils.EXPECT().GetIronicIPs().AnyTimes().Return(ironicServiceIPs, ironicInspectorIPs, nil)
		})
		AfterEach(func() {
			mockCtrl.Finish()
		})

		It("Adds the default ironic Ignition to the infraEnv when no clusterID is set", func() {
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			backendInfraEnv.ClusterID = ""
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(params.InfraEnvUpdateParams.IgnitionConfigOverride).To(Equal(""))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(defaultIronicImage))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(ironicServiceIPs[0]))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(ironicInspectorIPs[0]))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testInfraEnv",
			}
			Expect(c.Get(ctx, key, infraEnv)).To(BeNil())
			Expect(infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation]).To(Equal("true"))
		})
		It("Adds the ironic IPv6 address to the ignition when the spoke cluster is IPv6 only", func() {
			backendCluster.ClusterNetworks = []*models.ClusterNetwork{
				{Cidr: "2001:db8::/32"},
			}
			backendCluster.MachineNetworks = nil
			backendCluster.ServiceNetworks = nil
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(url.QueryEscape(ironicServiceIPs[1])))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(url.QueryEscape(ironicInspectorIPs[1])))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testInfraEnv",
			}
			Expect(c.Get(ctx, key, infraEnv)).To(BeNil())
			Expect(infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation]).To(Equal("true"))
		})
		It("Adds the ironic IPv6 address to the ignition when the infraEnv has no cluster and is annotated for IPv6", func() {
			metav1.SetMetaDataAnnotation(&infraEnv.ObjectMeta, infraEnvIPFamilyAnnotation, ipv6Family)
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			backendInfraEnv.ClusterID = ""
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(url.QueryEscape(ironicServiceIPs[1])))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(url.QueryEscape(ironicInspectorIPs[1])))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testInfraEnv",
			}
			Expect(c.Get(ctx, key, infraEnv)).To(BeNil())
			Expect(infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation]).To(Equal("true"))
		})

		It("uses ICC config URLs when ICC contains URLs and user override annotation", func() {
			overrideAgentImage := "ironic-agent-override:latest"
			iccConfig := &ICCConfig{
				IronicAgentImage: "ironic-agent-image",
				IronicBaseURL:    "ironic-base-url",
			}
			setAnnotation(&infraEnv.ObjectMeta, ironicAgentImageOverrideAnnotation, overrideAgentImage)
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			backendInfraEnv.CPUArchitecture = "x86_64"
			backendInfraEnv.PullSecret = "secret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(iccConfig, nil)

			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, _ *common.MirrorRegistryConfiguration) {
					Expect(*internalIgnitionConfig).To(ContainSubstring(iccConfig.IronicBaseURL))
					Expect(*internalIgnitionConfig).To(ContainSubstring(overrideAgentImage))
					Expect(url.QueryUnescape(*internalIgnitionConfig)).To(MatchRegexp(`(?m)^inspection_callback_url\s=\s$`)) // matches inspection_callback_url = <empty>
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvID, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("sets ironic URLs from cluster when ICC config is unavailable and ironic image annotation override is set", func() {
			overrideAgentImage := "ironic-agent-override:latest"
			setAnnotation(&infraEnv.ObjectMeta, ironicAgentImageOverrideAnnotation, overrideAgentImage)
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			backendInfraEnv.CPUArchitecture = "x86_64"
			backendInfraEnv.PullSecret = "secret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, _ *common.MirrorRegistryConfiguration) {
					Expect(*internalIgnitionConfig).To(ContainSubstring(url.QueryEscape(ironicServiceIPs[0])))
					Expect(*internalIgnitionConfig).To(ContainSubstring(url.QueryEscape(ironicInspectorIPs[0])))
					Expect(*internalIgnitionConfig).To(ContainSubstring(overrideAgentImage))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvID, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("preserves ironic urls from ICC config with user override regardless of architecture mismatch", func() {
			overrideAgentImage := "ironic-agent-override:latest"
			iccConfig := &ICCConfig{
				IronicAgentImage:       "ironic-agent-image",
				IronicBaseURL:          "ironic-base-url",
				IronicInspectorBaseUrl: "",
			}
			setAnnotation(&infraEnv.ObjectMeta, ironicAgentImageOverrideAnnotation, overrideAgentImage)
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			backendInfraEnv.CPUArchitecture = "aarch64" // spoke is ARM64
			backendInfraEnv.PullSecret = "secret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(iccConfig, nil)

			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, _ *common.MirrorRegistryConfiguration) {
					Expect(*internalIgnitionConfig).To(ContainSubstring(url.QueryEscape(iccConfig.IronicBaseURL)))
					Expect(*internalIgnitionConfig).To(ContainSubstring(overrideAgentImage))
					Expect(url.QueryUnescape(*internalIgnitionConfig)).To(MatchRegexp(`(?m)^inspection_callback_url\s=\s$`)) // matches inspection_callback_url = <empty>
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvID, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("preserves ironic urls from ICC config regardless of architecture mismatch", func() {
			Expect(c.Create(ctx, clusterVersion)).To(Succeed())
			iccConfig := &ICCConfig{
				IronicAgentImage:       "ironic-agent-image",
				IronicBaseURL:          "ironic-base-url",
				IronicInspectorBaseUrl: "",
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			backendInfraEnv.CPUArchitecture = "aarch64"
			backendInfraEnv.PullSecret = "secret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(iccConfig, nil)
			mockOcRelease.EXPECT().GetImageArchitecture(gomock.Any(), iccConfig.IronicAgentImage, backendInfraEnv.PullSecret).Return([]string{"x86_64"}, nil)
			mockOcRelease.EXPECT().GetReleaseArchitecture(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return([]string{"aarch64"}, nil)
			mockOcRelease.EXPECT().GetIronicAgentImage(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return("hub-ironic-aarch64-image", nil)

			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, _ *common.MirrorRegistryConfiguration) {
					Expect(*internalIgnitionConfig).To(ContainSubstring(url.QueryEscape(iccConfig.IronicBaseURL)))
					Expect(*internalIgnitionConfig).To(ContainSubstring("hub-ironic-aarch64-image"))
					Expect(url.QueryUnescape(*internalIgnitionConfig)).To(MatchRegexp(`(?m)^inspection_callback_url\s=\s$`))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvID, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("Wait for InfraEnv cool down", func() {
			infraEnv.Status.ISODownloadURL = downloadURL
			infraEnv.Status.CreatedTime = &metav1.Time{Time: time.Now()}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res.Requeue).To(Equal(true)) //nolint:staticcheck // Deprecated but require more changes
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus("",
				&conditionsv1.Condition{
					Reason:  "WaitingForInfraEnvImageToCoolDown",
					Message: "Waiting for InfraEnv image to cool down",
					Status:  corev1.ConditionFalse},
				ppi,
			)
		})

		It("Should update the status after cool down and not reboot the host if the image didn't change", func() {
			ppi.Status.ImageUrl = downloadURL
			Expect(c.Status().Update(ctx, ppi)).To(BeNil())

			infraEnv.Status.ISODownloadURL = downloadURL
			infraEnv.Status.CreatedTime = &metav1.Time{Time: time.Now()}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(2).Return(nil, errors.Errorf("ICC configuration is not available"))

			By("initially reconciling the preprovisioningimage during cooldown")
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res.Requeue).To(Equal(true)) //nolint:staticcheck // Deprecated but require more changes

			By("verifying the preprovisioningimage has wait for cooldown status")
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus("",
				&conditionsv1.Condition{
					Reason:  "WaitingForInfraEnvImageToCoolDown",
					Message: "Waiting for InfraEnv image to cool down",
					Status:  corev1.ConditionFalse},
				ppi,
			)

			By("modifying the infraenv creation time to make it seem like it's after the cooldown period")
			Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, infraEnv)).To(BeNil())
			infraEnv.Status.CreatedTime = &metav1.Time{Time: metav1.Now().Add(-InfraEnvImageCooldownPeriod)}
			Expect(c.Status().Update(ctx, infraEnv)).To(BeNil())
			setInfraEnvIronicConfig()

			By("reconciling the preprovisioningimage after the cooldown period")
			res, err = pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			By("verifying the preprovisioningimage status has updated")
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus(downloadURL, conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition), ppi)

			By("verifying the BMH does not have the reboot annotation")
			bmhKey := types.NamespacedName{
				Namespace: bmh.Namespace,
				Name:      bmh.Name,
			}
			Expect(c.Get(ctx, bmhKey, bmh)).To(BeNil())
			Expect(bmh.Annotations).ToNot(HaveKey(BMH_REBOOT_ANNOTATION))
		})

		It("sets the image on the PPI to the ISO URL and doesn't force a reboot", func() {
			createdAt := metav1.Now().Add(-InfraEnvImageCooldownPeriod)
			infraEnv.Status.CreatedTime = &metav1.Time{Time: createdAt}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus(infraEnv.Status.ISODownloadURL, conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition), ppi)

			bmhKey := types.NamespacedName{
				Namespace: bmh.Namespace,
				Name:      bmh.Name,
			}
			Expect(c.Get(ctx, bmhKey, bmh)).To(BeNil())
			Expect(bmh.Annotations).ToNot(HaveKey(BMH_REBOOT_ANNOTATION))
		})

		It("sets the velero exclude label on PreprovisioningImage", func() {
			createdAt := metav1.Now().Add(-InfraEnvImageCooldownPeriod)
			infraEnv.Status.CreatedTime = &metav1.Time{Time: createdAt}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			// Verify the label is not set initially
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			Expect(ppi.Labels).ToNot(HaveKey(VeleroExcludeBackupLabel))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			// Verify the label is set after reconcile
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			Expect(ppi.Labels).To(HaveKey(VeleroExcludeBackupLabel))
			Expect(ppi.Labels[VeleroExcludeBackupLabel]).To(Equal("true"))
		})

		It("reboots the host when the image is updated", func() {
			oldURL := "https://example.com/images/4b495e3f-6a3d-4742-aedd-7db57912c819?api_key=myotherkey&arch=x86_64&type=minimal-iso&version=4.13"
			infraEnv.Status.ISODownloadURL = oldURL
			infraEnv.Status.CreatedTime = &metav1.Time{Time: metav1.Now().Add(-InfraEnvImageCooldownPeriod)}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			SetImageUrl(ppi, *infraEnv)
			Expect(c.Status().Update(ctx, ppi)).To(BeNil())

			newURL := "https://example.com/images/4b495e3f-6a3d-4742-aedd-7db57912c819?api_key=mykey&arch=x86_64&type=minimal-iso&version=4.13"
			infraEnv.Status.ISODownloadURL = newURL
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			setInfraEnvIronicConfig()
			seedPositiveClaim(infraEnv)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus(newURL, conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition), ppi)
			bmhKey := types.NamespacedName{
				Namespace: bmh.Namespace,
				Name:      bmh.Name,
			}
			Expect(c.Get(ctx, bmhKey, bmh)).To(BeNil())
			Expect(bmh.Annotations).To(HaveKey(BMH_REBOOT_ANNOTATION))
		})

		It("doesn't reboot and sets a condition when an image is updated for a provisioned BMH", func() {
			bmh.Status.Provisioning.State = metal3_v1alpha1.StateProvisioned
			Expect(c.Update(ctx, bmh)).To(Succeed())

			oldURL := "https://example.com/images/4b495e3f-6a3d-4742-aedd-7db57912c819?api_key=myotherkey&arch=x86_64&type=minimal-iso&version=4.13"
			infraEnv.Status.ISODownloadURL = oldURL
			infraEnv.Status.CreatedTime = &metav1.Time{Time: metav1.Now().Add(-InfraEnvImageCooldownPeriod)}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			SetImageUrl(ppi, *infraEnv)
			Expect(c.Status().Update(ctx, ppi)).To(BeNil())

			newURL := "https://example.com/images/4b495e3f-6a3d-4742-aedd-7db57912c819?api_key=mykey&arch=x86_64&type=minimal-iso&version=4.13"
			infraEnv.Status.ISODownloadURL = newURL
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())

			Expect(ppi.Status.ImageUrl).To(Equal(newURL))
			bmhKey := types.NamespacedName{
				Namespace: bmh.Namespace,
				Name:      bmh.Name,
			}
			Expect(c.Get(ctx, bmhKey, bmh)).To(BeNil())
			Expect(bmh.Annotations).ToNot(HaveKey(BMH_REBOOT_ANNOTATION))
		})

		It("sets the image on the PPI to the initrd when the PPI doesn't accept ISO format", func() {
			ppi.Spec.AcceptFormats = []metal3_v1alpha1.ImageFormat{metal3_v1alpha1.ImageFormatInitRD}
			Expect(c.Update(ctx, ppi)).To(BeNil())

			createdAt := metav1.Now().Add(-InfraEnvImageCooldownPeriod)
			infraEnv.Status.CreatedTime = &metav1.Time{Time: createdAt}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus(initrdURL, conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition), ppi)
			Expect(ppi.Status.KernelUrl).To(Equal(kernelURL))
			Expect(ppi.Status.ExtraKernelParams).To(Equal(fmt.Sprintf("coreos.live.rootfs_url=%s rd.bootif=0", rootfsURL)))
		})

		It("sets the extra kernel params on the PPI based on the infraenv when the PPI doesn't accept ISO format", func() {
			ppi.Spec.AcceptFormats = []metal3_v1alpha1.ImageFormat{metal3_v1alpha1.ImageFormatInitRD}
			Expect(c.Update(ctx, ppi)).To(BeNil())

			createdAt := metav1.Now().Add(-InfraEnvImageCooldownPeriod)
			infraEnv.Status.CreatedTime = &metav1.Time{Time: createdAt}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			infraEnv.Spec.KernelArguments = []aiv1beta1.KernelArgument{
				{Operation: models.KernelArgumentOperationAppend, Value: "arg=thing"},
				{Operation: models.KernelArgumentOperationAppend, Value: "other.arg"},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus(initrdURL, conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition), ppi)
			Expect(ppi.Status.KernelUrl).To(Equal(kernelURL))
			Expect(ppi.Status.ExtraKernelParams).To(Equal(fmt.Sprintf("coreos.live.rootfs_url=%s rd.bootif=0 arg=thing other.arg", rootfsURL)))
		})

		It("doesn't reboot the host when initrd PreprovisioningImage ImageUrl is up to date", func() {
			ppi.Spec.AcceptFormats = []metal3_v1alpha1.ImageFormat{metal3_v1alpha1.ImageFormatInitRD}
			Expect(c.Update(ctx, ppi)).To(BeNil())

			infraEnv.Status.ISODownloadURL = downloadURL
			infraEnv.Status.BootArtifacts.InitrdURL = initrdURL
			infraEnv.Status.BootArtifacts.KernelURL = kernelURL
			infraEnv.Status.BootArtifacts.RootfsURL = rootfsURL
			createdAt := metav1.Now().Add(-InfraEnvImageCooldownPeriod)
			infraEnv.Status.CreatedTime = &metav1.Time{Time: createdAt}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			ppi.Status.ImageUrl = initrdURL
			ppi.Status.Format = metal3_v1alpha1.ImageFormatInitRD
			ppi.Status.KernelUrl = kernelURL
			ppi.Status.Conditions = []metav1.Condition{
				{Type: string(metal3_v1alpha1.ConditionImageReady),
					Reason:  "some reason",
					Message: "Some message",
					Status:  metav1.ConditionTrue},
				{Type: string(metal3_v1alpha1.ConditionImageError),
					Reason:  "some reason",
					Message: "Some message",
					Status:  metav1.ConditionFalse},
			}
			Expect(c.Status().Update(ctx, ppi)).To(BeNil())

			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus(initrdURL, conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition), ppi)
			bmhKey := types.NamespacedName{
				Namespace: bmh.Namespace,
				Name:      bmh.Name,
			}
			Expect(c.Get(ctx, bmhKey, bmh)).To(BeNil())
			Expect(bmh.Annotations).NotTo(HaveKey(BMH_REBOOT_ANNOTATION))
		})

		It("reboots the host when the initrd image is updated", func() {
			ppi.Spec.AcceptFormats = []metal3_v1alpha1.ImageFormat{metal3_v1alpha1.ImageFormatInitRD}
			Expect(c.Update(ctx, ppi)).To(BeNil())

			oldInitrdURL := "https://old-initrd.example.com"
			infraEnv.Status.ISODownloadURL = downloadURL
			infraEnv.Status.BootArtifacts.InitrdURL = oldInitrdURL
			infraEnv.Status.BootArtifacts.KernelURL = kernelURL
			infraEnv.Status.BootArtifacts.RootfsURL = rootfsURL
			infraEnv.Status.CreatedTime = &metav1.Time{Time: metav1.Now().Add(-InfraEnvImageCooldownPeriod)}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}

			ppi.Status.ImageUrl = oldInitrdURL
			ppi.Status.Format = metal3_v1alpha1.ImageFormatInitRD
			ppi.Status.KernelUrl = kernelURL
			ppi.Status.Conditions = []metav1.Condition{
				{Type: string(metal3_v1alpha1.ConditionImageReady),
					Reason:  "some reason",
					Message: "Some message",
					Status:  metav1.ConditionTrue},
				{Type: string(metal3_v1alpha1.ConditionImageError),
					Reason:  "some reason",
					Message: "Some message",
					Status:  metav1.ConditionFalse},
			}
			Expect(c.Status().Update(ctx, ppi)).To(BeNil())

			infraEnv.Status.BootArtifacts.InitrdURL = initrdURL
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			seedPositiveClaim(infraEnv)

			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus(initrdURL, conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition), ppi)
			bmhKey := types.NamespacedName{
				Namespace: bmh.Namespace,
				Name:      bmh.Name,
			}
			Expect(c.Get(ctx, bmhKey, bmh)).To(BeNil())
			Expect(bmh.Annotations).To(HaveKey(BMH_REBOOT_ANNOTATION))
		})

		It("doesn't reboot the host when PreprovisioningImage ImageUrl is up to date", func() {
			infraEnv.Status.ISODownloadURL = downloadURL
			createdAt := metav1.Now().Add(-InfraEnvImageCooldownPeriod)
			infraEnv.Status.CreatedTime = &metav1.Time{Time: createdAt}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			SetImageUrl(ppi, *infraEnv)
			Expect(c.Update(ctx, ppi)).To(BeNil())
			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testPPI",
			}
			Expect(c.Get(ctx, key, ppi)).To(BeNil())
			validateStatus(infraEnv.Status.ISODownloadURL, conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.ImageCreatedCondition), ppi)
			bmhKey := types.NamespacedName{
				Namespace: bmh.Namespace,
				Name:      bmh.Name,
			}
			Expect(c.Get(ctx, bmhKey, bmh)).To(BeNil())
			Expect(bmh.Annotations).NotTo(HaveKey(BMH_REBOOT_ANNOTATION))
		})
		It("Add the ironic Ignition to the infraEnv using the ironic agent image from the ICC configuration", func() {
			Expect(c.Create(ctx, clusterVersion)).To(Succeed())
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			iccConfig := ICCConfig{
				IronicAgentImage:       "ironic-image:4.12.0",
				IronicBaseURL:          "https://10.0.0.1:6534,https://[2001::1]:6534",
				IronicInspectorBaseUrl: "https://10.0.0.2:6534/v1/continue,https://[2001::2]:6534/v1/continue",
			}
			backendInfraEnv.CPUArchitecture = "x86_64"
			backendInfraEnv.PullSecret = "mypullsecret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)

			mockOcRelease.EXPECT().GetImageArchitecture(gomock.Any(), iccConfig.IronicAgentImage, backendInfraEnv.PullSecret).Return([]string{"x86_64"}, nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(params.InfraEnvUpdateParams.IgnitionConfigOverride).To(Equal(""))
					Expect(*internalIgnitionConfig).Should(ContainSubstring("ironic"))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(iccConfig.IronicAgentImage))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(url.QueryEscape(iccConfig.IronicBaseURL)))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(url.QueryEscape(iccConfig.IronicInspectorBaseUrl)))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(&iccConfig, nil)
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testInfraEnv",
			}
			Expect(c.Get(ctx, key, infraEnv)).To(BeNil())
			Expect(infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation]).To(Equal("true"))
		})
		It("uses the default ironic agent image when the infraenv arch isn't supported by the agent image in the ICC config", func() {
			Expect(c.Create(ctx, clusterVersion)).To(Succeed())
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			iccConfig := ICCConfig{
				IronicAgentImage:       "ironic-image:4.12.0",
				IronicBaseURL:          "https://10.0.0.1:6534,https://[2001::1]:6534",
				IronicInspectorBaseUrl: "https://10.0.0.2:6534/v1/continue,https://[2001::2]:6534/v1/continue",
			}
			backendInfraEnv.CPUArchitecture = "x86_64"
			backendInfraEnv.PullSecret = "mypullsecret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)

			mockOcRelease.EXPECT().GetImageArchitecture(gomock.Any(), iccConfig.IronicAgentImage, backendInfraEnv.PullSecret).Times(1).Return([]string{"arm64"}, nil)
			mockOcRelease.EXPECT().GetReleaseArchitecture(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Times(1).Return([]string{"arm64"}, nil)
			mockOcRelease.EXPECT().GetIronicAgentImage(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return("ironic-image:4.12.0", nil)
			mockVersionHandler.EXPECT().GetReleaseImage(gomock.Any(), "4.12.0-rc.3", "x86_64", backendInfraEnv.PullSecret).Return(nil, errors.Errorf("no release found"))
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(params.InfraEnvUpdateParams.IgnitionConfigOverride).To(Equal(""))
					Expect(*internalIgnitionConfig).Should(ContainSubstring("ironic"))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(defaultIronicImage))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(&iccConfig, nil)
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testInfraEnv",
			}
			Expect(c.Get(ctx, key, infraEnv)).To(BeNil())
			Expect(infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation]).To(Equal("true"))
		})
		It("Add the ironic Ignition to the infraEnv using the ironic agent image from the hub release", func() {
			Expect(c.Create(ctx, clusterVersion)).To(Succeed())
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			ironicAgentImage := "ironic-image:4.12.0"
			backendInfraEnv.CPUArchitecture = "x86_64"
			backendInfraEnv.PullSecret = "mypullsecret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)

			mockOcRelease.EXPECT().GetReleaseArchitecture(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return([]string{"x86_64"}, nil)
			mockOcRelease.EXPECT().GetIronicAgentImage(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return(ironicAgentImage, nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(params.InfraEnvUpdateParams.IgnitionConfigOverride).To(Equal(""))
					Expect(*internalIgnitionConfig).Should(ContainSubstring("ironic"))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(ironicAgentImage))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testInfraEnv",
			}
			Expect(c.Get(ctx, key, infraEnv)).To(BeNil())
			Expect(infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation]).To(Equal("true"))
		})
		It("uses the default ironic agent image when the infraenv arch isn't supported by the hub release image", func() {
			Expect(c.Create(ctx, clusterVersion)).To(Succeed())
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			backendInfraEnv.CPUArchitecture = "x86_64"
			backendInfraEnv.PullSecret = "mypullsecret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)

			mockOcRelease.EXPECT().GetReleaseArchitecture(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return([]string{"arm64"}, nil)
			mockOcRelease.EXPECT().GetIronicAgentImage(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return("ironic-image:4.12.0", nil)
			mockVersionHandler.EXPECT().GetReleaseImage(gomock.Any(), "4.12.0-rc.3", "x86_64", backendInfraEnv.PullSecret).Return(nil, errors.Errorf("no release found"))
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(params.InfraEnvUpdateParams.IgnitionConfigOverride).To(Equal(""))
					Expect(*internalIgnitionConfig).Should(ContainSubstring("ironic"))
					Expect(*internalIgnitionConfig).Should(ContainSubstring("ironic-agent-image:latest"))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testInfraEnv",
			}
			Expect(c.Get(ctx, key, infraEnv)).To(BeNil())
			Expect(infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation]).To(Equal("true"))
		})

		It("caches the hub cluster image and architecture", func() {
			Expect(c.Create(ctx, clusterVersion)).To(Succeed())
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			ironicAgentImage := "ironic-image:4.12.0"
			backendInfraEnv.PullSecret = "mypullsecret"
			backendInfraEnv.CPUArchitecture = "x86_64"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil).AnyTimes()

			// These should only be called once if the cache is working
			mockOcRelease.EXPECT().GetReleaseArchitecture(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return([]string{"x86_64"}, nil).Times(1)
			mockOcRelease.EXPECT().GetIronicAgentImage(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return(ironicAgentImage, nil).Times(1)

			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(ironicAgentImage))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(2)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(2)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(2).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "testInfraEnv",
			}
			Expect(c.Get(ctx, key, infraEnv)).To(BeNil())
			delete(infraEnv.Annotations, EnableIronicAgentAnnotation)
			Expect(c.Update(ctx, infraEnv)).To(BeNil())

			res, err = pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("uses the override ironic image when supplied", func() {
			overrideAgentImage := "ironic-agent-override:latest"
			setAnnotation(&infraEnv.ObjectMeta, ironicAgentImageOverrideAnnotation, overrideAgentImage)
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			backendInfraEnv.CPUArchitecture = "x86_64"
			backendInfraEnv.PullSecret = "mypullsecret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(internalIgnitionConfig).Should(HaveValue(ContainSubstring(overrideAgentImage)))
				})
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("uses ironic agent from ClusterImageSet when found for spoke architecture", func() {
			Expect(c.Create(ctx, clusterVersion)).To(Succeed())
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			backendInfraEnv.CPUArchitecture = "arm64"
			backendInfraEnv.PullSecret = "mypullsecret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			mockOcRelease.EXPECT().GetReleaseArchitecture(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return([]string{"x86_64"}, nil)
			mockOcRelease.EXPECT().GetIronicAgentImage(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return("hub-ironic-x86-image", nil)

			armReleaseURL := "quay.io/openshift-release-dev/ocp-release:4.12.0-arm64"
			armCPUArch := "arm64"
			armVersion := "4.12.0"
			armReleaseImage := &models.ReleaseImage{
				CPUArchitecture:  &armCPUArch,
				OpenshiftVersion: &armVersion,
				URL:              &armReleaseURL,
				Version:          &armVersion,
			}
			mockVersionHandler.EXPECT().GetReleaseImage(gomock.Any(), "4.12.0-rc.3", "arm64", backendInfraEnv.PullSecret).Return(armReleaseImage, nil)

			armIronicImage := "ironic-agent-arm64:4.12.0"
			mockOcRelease.EXPECT().GetIronicAgentImage(gomock.Any(), armReleaseURL, "", backendInfraEnv.PullSecret).Return(armIronicImage, nil)

			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(*internalIgnitionConfig).Should(ContainSubstring(armIronicImage))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("handles multi-arch hub release image containing spoke architecture", func() {
			Expect(c.Create(ctx, clusterVersion)).To(Succeed())
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			backendInfraEnv.CPUArchitecture = "arm64"
			backendInfraEnv.PullSecret = "mypullsecret"
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			mockOcRelease.EXPECT().GetReleaseArchitecture(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return([]string{"x86_64", "arm64"}, nil)
			mockOcRelease.EXPECT().GetIronicAgentImage(gomock.Any(), hubReleaseImage, "", backendInfraEnv.PullSecret).Return("multi-arch-ironic-image:4.12.0", nil)

			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(*internalIgnitionConfig).Should(ContainSubstring("multi-arch-ironic-image:4.12.0"))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterID, ID: &infraEnvID, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			mockCRDEventsHandler.EXPECT().NotifyInfraEnvUpdates(infraEnv.Name, infraEnv.Namespace).Times(1)

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("sets a failure condition when the infraEnv arch doesn't match the preprovisioningimage", func() {
			infraEnv.Spec.CpuArchitecture = "aarch64"
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			checkImageConditionFailed(c, ppi, archMismatchReason, "does not match InfraEnv CPU architecture")
		})

		It("doesn't fail when the normalized preprovisioning architecture matches the infraenv architecture", func() {
			infraEnv.Spec.CpuArchitecture = "arm64"
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			ppi.Spec.Architecture = "aarch64"
			Expect(c.Update(ctx, ppi)).To(Succeed())

			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			ppiKey := types.NamespacedName{Namespace: ppi.Namespace, Name: ppi.Name}
			Expect(c.Get(ctx, ppiKey, ppi)).To(Succeed())
			readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
			Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
			errorCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageError))
			Expect(errorCondition.Status).To(Equal(metav1.ConditionFalse))
		})

		It("doesn't fail when the normalized infraenv architecture matches the preprovisioning architecture", func() {
			infraEnv.Spec.CpuArchitecture = "aarch64"
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			ppi.Spec.Architecture = "arm64"
			Expect(c.Update(ctx, ppi)).To(Succeed())

			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			ppiKey := types.NamespacedName{Namespace: ppi.Namespace, Name: ppi.Name}
			Expect(c.Get(ctx, ppiKey, ppi)).To(Succeed())
			readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
			Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
			errorCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageError))
			Expect(errorCondition.Status).To(Equal(metav1.ConditionFalse))
		})

		It("doesn't fail when the infraEnv image has not been created yet", func() {
			infraEnv.Status = aiv1beta1.InfraEnvStatus{}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("infraEnv not found", func() {
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			ppiKey := types.NamespacedName{Namespace: ppi.Namespace, Name: ppi.Name}
			Expect(c.Get(ctx, ppiKey, ppi)).To(Succeed())
			readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
			Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCondition.Message).To(ContainSubstring(fmt.Sprintf("InfraEnv %s/%s is not found or is being deleted", ppi.Labels[InfraEnvLabel], ppi.Namespace)))
			errorCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageError))
			Expect(errorCondition.Status).To(Equal(metav1.ConditionFalse))
			Expect(errorCondition.Message).To(ContainSubstring(fmt.Sprintf("InfraEnv %s/%s is not found or is being deleted", ppi.Labels[InfraEnvLabel], ppi.Namespace)))
			Expect(ppi.Status.ImageUrl).To(BeEmpty())
			Expect(ppi.Status.KernelUrl).To(BeEmpty())
			Expect(ppi.Status.ExtraKernelParams).To(BeEmpty())
			Expect(ppi.Status.Format).To(BeEmpty())
			Expect(ppi.Status.Architecture).To(BeEmpty())
		})

		It("sets the not found condition when an existing infraEnv gets removed", func() {
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
			setInfraEnvIronicConfig()

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			// Check that the conditions are set to reflect an existing InfraEnv
			ppiKey := types.NamespacedName{Namespace: ppi.Namespace, Name: ppi.Name}
			Expect(c.Get(ctx, ppiKey, ppi)).To(Succeed())
			readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
			Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
			errorCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageError))
			Expect(errorCondition.Status).To(Equal(metav1.ConditionFalse))

			// Set PreprovisioningImage to a non-existing InfraEnv
			ppi.Labels[InfraEnvLabel] = "non-existing-infraenv"
			Expect(c.Update(ctx, ppi)).To(Succeed())

			res, err = pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			// Check that the conditions are updated to reflect a non-existing InfraEnv
			ppiKey = types.NamespacedName{Namespace: ppi.Namespace, Name: ppi.Name}
			Expect(c.Get(ctx, ppiKey, ppi)).To(Succeed())
			readyCondition = meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
			Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCondition.Message).To(ContainSubstring(fmt.Sprintf("InfraEnv %s/%s is not found or is being deleted", ppi.Labels[InfraEnvLabel], ppi.Namespace)))
			errorCondition = meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageError))
			Expect(errorCondition.Status).To(Equal(metav1.ConditionFalse))
			Expect(errorCondition.Message).To(ContainSubstring(fmt.Sprintf("InfraEnv %s/%s is not found or is being deleted", ppi.Labels[InfraEnvLabel], ppi.Namespace)))
			Expect(ppi.Status.ImageUrl).To(BeEmpty())
			Expect(ppi.Status.KernelUrl).To(BeEmpty())
			Expect(ppi.Status.ExtraKernelParams).To(BeEmpty())
			Expect(ppi.Status.Format).To(BeEmpty())
			Expect(ppi.Status.Architecture).To(BeEmpty())
		})
	})
	It("PreprovisioningImage not found", func() {
		res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))
	})
	It("PreprovisioningImage doesn't accept ISO format", func() {
		ppi = newPreprovisioningImage("testPPI", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
		ppi.Spec.AcceptFormats = []metal3_v1alpha1.ImageFormat{"some random format"}
		Expect(c.Create(ctx, ppi)).To(BeNil())

		res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))
		checkImageConditionFailed(c, ppi, "UnsupportedImageFormat", "Unsupported image format")
	})
	It("internalInfraEnv not found", func() {
		ppi = newPreprovisioningImage("testPPI", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
		Expect(c.Create(ctx, ppi)).To(BeNil())
		infraEnv = newInfraEnv("testInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{})
		Expect(c.Create(ctx, infraEnv)).To(BeNil())
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, errors.New("Failed to get internal infra env"))

		res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("Failed to get internal infra env"))
		Expect(res).To(Equal(ctrl.Result{}))
		checkImageConditionFailed(c, ppi, "IronicAgentIgnitionUpdateFailure", "Could not add ironic agent to image:")
	})

	It("returns an error when the ironic urls can't be found", func() {
		ppi = newPreprovisioningImage("testPPI", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
		Expect(c.Create(ctx, ppi)).To(BeNil())

		infraEnv = newInfraEnv("testInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{})
		infraEnv.ObjectMeta.Annotations = make(map[string]string)
		infraEnv.ObjectMeta.Annotations[EnableIronicAgentAnnotation] = "invalid value"
		Expect(c.Create(ctx, infraEnv)).To(BeNil())

		backendInfraEnv.ClusterID = ""
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)

		mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
		mockBMOUtils.EXPECT().GetIronicIPs().Return(nil, nil, fmt.Errorf("failed to get urls"))
		res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("failed to get urls"))
		Expect(res).To(Equal(ctrl.Result{}))
		checkImageConditionFailed(c, ppi, "IronicAgentIgnitionUpdateFailure", "Could not add ironic agent to image:")
	})
	It("Failed to UpdateInfraEnvInternal", func() {
		ppi = newPreprovisioningImage("testPPI", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
		Expect(c.Create(ctx, ppi)).To(BeNil())
		infraEnv = newInfraEnv("testInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{})
		backendInfraEnv.ClusterID = ""
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		Expect(c.Create(ctx, infraEnv)).To(BeNil())
		mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).Times(1).Return(nil, errors.Errorf("ICC configuration is not available"))
		mockBMOUtils.EXPECT().GetIronicIPs().AnyTimes().Return(ironicServiceIPs, ironicInspectorIPs, nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("Failed to update infraEnvInternal"))

		res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("Failed to update infraEnvInternal"))
		Expect(res).To(Equal(ctrl.Result{}))
		checkImageConditionFailed(c, ppi, "IronicAgentIgnitionUpdateFailure", "Could not add ironic agent to image:")
	})
	Context("map InfraEnv to PPI", func() {
		BeforeEach(func() {
			infraEnv = newInfraEnv("testInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{})
			ppi = newPreprovisioningImage("testPPI", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
		})
		AfterEach(func() {
			mockCtrl.Finish()
		})
		It("Single PreprovisioningImage for infraEnv", func() {
			infraEnv.Status.ISODownloadURL = downloadURL
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			Expect(c.Create(ctx, ppi)).To(BeNil())

			requests := pr.mapInfraEnvPPI(ctx, infraEnv)

			Expect(len(requests)).To(Equal(1))
		})
		It("Multiple PreprovisioningImage for infraEnv", func() {
			infraEnv.Status.ISODownloadURL = downloadURL
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			Expect(c.Create(ctx, ppi)).To(BeNil())
			ppi2 := newPreprovisioningImage("testPPI2", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
			Expect(c.Create(ctx, ppi2)).To(BeNil())

			requests := pr.mapInfraEnvPPI(ctx, infraEnv)

			Expect(len(requests)).To(Equal(2))
		})
		It("Multiple PreprovisioningImage for diffrent infraEnv label", func() {
			infraEnv.Status.ISODownloadURL = downloadURL
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			Expect(c.Create(ctx, ppi)).To(BeNil())
			ppi2 := newPreprovisioningImage("testPPI2", testNamespace, InfraEnvLabel, "someOtherInfraEnv", bmh.Name)
			Expect(c.Create(ctx, ppi2)).To(BeNil())

			requests := pr.mapInfraEnvPPI(ctx, infraEnv)

			Expect(len(requests)).To(Equal(1))
		})

		It("No PreprovisioningImage for infraEnv", func() {
			infraEnv.Status.ISODownloadURL = downloadURL
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			requests := pr.mapInfraEnvPPI(ctx, infraEnv)

			Expect(len(requests)).To(Equal(0))
		})
	})

	Context("consumer claim reboot", func() {
		var (
			newURL string
			oldURL string
		)

		oldURL = "https://example.com/old.iso"
		newURL = "https://example.com/new.iso"

		setupChangedImage := func() {
			infraEnv = newInfraEnv("testInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{})
			createdAt := metav1.Now().Add(-InfraEnvImageCooldownPeriod)
			infraEnv.Status.ISODownloadURL = oldURL
			infraEnv.Status.CreatedTime = &metav1.Time{Time: createdAt}
			infraEnv.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}

			ppi = newPreprovisioningImage("testPPI", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
			Expect(c.Create(ctx, ppi)).To(Succeed(), "No PreprovisioningImage for infraEnv")
			mockBMOUtils.EXPECT().GetIronicIPs().AnyTimes().Return(ironicServiceIPs, ironicInspectorIPs, nil)
			SetImageUrl(ppi, *infraEnv)
			Expect(c.Status().Update(ctx, ppi)).To(BeNil(), "No PreprovisioningImage for infraEnv")

			// the image changes in place
			infraEnv.Status.ISODownloadURL = newURL
			Expect(c.Create(ctx, infraEnv)).To(Succeed(), "No PreprovisioningImage for infraEnv")

			setInfraEnvIronicConfig()
			mockBMOUtils.EXPECT().getICCConfig(gomock.Any()).AnyTimes().Return(nil, errors.Errorf("ICC configuration is not available"))
		}

		BeforeEach(func() {
			setupChangedImage()
		})

		It("reboots the host reserved for this assistant on an image change", func() {
			seedPositiveClaim(infraEnv)
			hostKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "reboots the host reserved for this assistant on an image change")
			Expect(res).To(Equal(ctrl.Result{}), "reboots the host reserved for this assistant on an image change")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "reboots the host reserved for this assistant on an image change")
			Expect(ppi.Status.ImageUrl).To(Equal(newURL), "reboots the host reserved for this assistant on an image change")

			updated := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, hostKey, updated)).To(Succeed(), "reboots the host reserved for this assistant on an image change")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_REBOOT_ANNOTATION, BMH_REBOOT_FORCE_VALUE), "reboots the host reserved for this assistant on an image change")
		})

		It("waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims", func() {
			// BMH is selectable (label) and otherwise claimable, but not reserved yet.
			bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}
			live := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			live.Labels = map[string]string{BMH_INFRA_ENV_LABEL: infraEnv.Name}
			Expect(c.Update(ctx, live)).To(Succeed(), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(res).To(Equal(ctrl.Result{}), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")

			// The image change must not be consumed while waiting: no status update, but a durable reboot intent is recorded.
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(ppi.Status.ImageUrl).To(Equal(oldURL), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			pending := meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition))
			Expect(pending).ToNot(BeNil(), "the controller must record a durable reboot intent while waiting for the claim")
			Expect(pending.Status).To(Equal(metav1.ConditionTrue), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(pending.Message).To(Equal(newURL), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(live.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")

			// BMAC claims the host (as it would from its own reconcile)
			seedPositiveClaim(infraEnv)
			res, err = pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(res).To(Equal(ctrl.Result{}), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(ppi.Status.ImageUrl).To(Equal(newURL), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(live.GetAnnotations()).To(HaveKeyWithValue(BMH_REBOOT_ANNOTATION, BMH_REBOOT_FORCE_VALUE), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
			Expect(meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition)).Status).To(Equal(metav1.ConditionFalse), "waits for the BMH claim instead of consuming the image change on a claimable but unclaimed host, then applies it after BMAC claims")
		})

		It("publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim", func() {
			bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}

			live := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			live.Labels = map[string]string{BMH_INFRA_ENV_LABEL: infraEnv.Name}
			Expect(c.Update(ctx, live)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")

			// First reconcile on the unclaimed host records its reboot intent
			// for the pending image change.
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			Expect(res).To(Equal(ctrl.Result{}), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")

			// A newer InfraEnv image appears with a recent CreatedTime; the
			// controller goes through its cooldown branch and clears ImageUrl.
			// The reboot intent must survive that wipe.
			Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, infraEnv)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			thirdURL := "https://example.com/third.iso"
			infraEnv.Status.ISODownloadURL = thirdURL
			infraEnv.Status.CreatedTime = &metav1.Time{Time: time.Now()}
			Expect(c.Status().Update(ctx, infraEnv)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")

			res, err = pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			Expect(res.RequeueAfter).To(BeNumerically(">", 0), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			Expect(ppi.Status.ImageUrl).To(BeEmpty(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			pending := meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition))
			Expect(pending).ToNot(BeNil(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")

			// Age the image past cooldown, then claim the host and reconcile.
			Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, infraEnv)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			infraEnv.Status.CreatedTime = &metav1.Time{Time: metav1.Now().Add(-InfraEnvImageCooldownPeriod)}
			Expect(c.Status().Update(ctx, infraEnv)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")

			seedPositiveClaim(infraEnv)
			res, err = pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			Expect(res).To(Equal(ctrl.Result{}), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			Expect(ppi.Status.ImageUrl).To(Equal(thirdURL), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
			Expect(live.GetAnnotations()).To(HaveKeyWithValue(BMH_REBOOT_ANNOTATION, BMH_REBOOT_FORCE_VALUE), "publishes and reboots the newest image once claimed, even across cooldown while waiting for the claim")
		})

		It("publishes the image status but never writes to a BMH with a foreign consumer", func() {
			bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}
			foreign := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, foreign)).To(Succeed(), "publishes the image status but never writes to a BMH with a foreign consumer")
			foreign.Labels = map[string]string{BMH_INFRA_ENV_LABEL: infraEnv.Name}
			foreign.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "test-machine"}
			Expect(c.Update(ctx, foreign)).To(Succeed(), "publishes the image status but never writes to a BMH with a foreign consumer")

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "publishes the image status but never writes to a BMH with a foreign consumer")
			Expect(res).To(Equal(ctrl.Result{}), "publishes the image status but never writes to a BMH with a foreign consumer")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "publishes the image status but never writes to a BMH with a foreign consumer")
			Expect(ppi.Status.ImageUrl).To(Equal(newURL), "image status is published but the foreign BMH is never touched")

			updated := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, updated)).To(Succeed(), "publishes the image status but never writes to a BMH with a foreign consumer")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "publishes the image status but never writes to a BMH with a foreign consumer")
			Expect(updated.Spec.ConsumerRef).To(Equal(foreign.Spec.ConsumerRef), "publishes the image status but never writes to a BMH with a foreign consumer")
		})

		It("does not reboot when the host is relabelled to another InfraEnv", func() {
			seedPositiveClaim(infraEnv)

			otherEnv := newInfraEnv("testInfraEnvOther", testNamespace, aiv1beta1.InfraEnvSpec{})
			otherEnv.Status.ISODownloadURL = "https://example.com/other.iso"
			otherEnv.Status.CreatedTime = &metav1.Time{Time: metav1.Now().Add(-InfraEnvImageCooldownPeriod)}
			Expect(c.Create(ctx, otherEnv)).To(Succeed(), "does not reboot when the host is relabelled to another InfraEnv")

			bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}
			live := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "does not reboot when the host is relabelled to another InfraEnv")
			live.Labels[BMH_INFRA_ENV_LABEL] = otherEnv.Name
			Expect(c.Update(ctx, live)).To(Succeed(), "does not reboot when the host is relabelled to another InfraEnv")

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "does not reboot when the host is relabelled to another InfraEnv")
			Expect(res).To(Equal(ctrl.Result{}), "does not reboot when the host is relabelled to another InfraEnv")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "does not reboot when the host is relabelled to another InfraEnv")
			Expect(ppi.Status.ImageUrl).To(Equal(newURL), "does not reboot when the host is relabelled to another InfraEnv")
			updated := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, updated)).To(Succeed(), "does not reboot when the host is relabelled to another InfraEnv")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "does not reboot when the host is relabelled to another InfraEnv")
		})

		It("keeps the reboot intent when the InfraEnv vanishes mid-reconcile", func() {
			// Label the host for the environment (as BMO would) but do not
			// reserve it yet; publish an updated image on an unclaimed host.
			live := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, live)).To(Succeed(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			live.Labels = map[string]string{BMH_INFRA_ENV_LABEL: infraEnv.Name}
			Expect(c.Update(ctx, live)).To(Succeed(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(res).To(Equal(ctrl.Result{}), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(ppi.Status.ImageUrl).To(Equal(oldURL), "the image change is not consumed while the claim is pending")
			pending := meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition))
			Expect(pending).ToNot(BeNil(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(pending.Status).To(Equal(metav1.ConditionTrue), "the reboot intent is durable")
			Expect(pending.Message).To(Equal(newURL), "the intent names the image URL to apply later")

			b1 := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, b1)).To(Succeed(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(b1.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")

			ghost := &flakyInfraEnvGetNotFound{Reader: c, calls: new(int), fail: map[int]bool{1: true}}
			pr2 := &PreprovisioningImageReconciler{
				Client:           c,
				APIReader:        ghost,
				Log:              common.GetTestLog(),
				Installer:        mockInstallerInternal,
				CRDEventsHandler: mockCRDEventsHandler,
				VersionsHandler:  mockVersionHandler,
				OcRelease:        mockOcRelease,
				Config: PreprovisioningImageControllerConfig{
					BaremetalIronicAgentImage:       defaultIronicImage,
					BaremetalIronicAgentImageForArm: "ironic-agent-arm64:latest",
				},
				BMOUtils: mockBMOUtils,
			}

			_, err = pr2.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			pending = meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition))
			Expect(pending).ToNot(BeNil(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(pending.Status).To(Equal(metav1.ConditionTrue), "the reboot intent must survive a mid-reconcile InfraEnv disappearance")
			Expect(pending.Message).To(Equal(newURL), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")

			b2 := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, b2)).To(Succeed(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(b2.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")

			// Once the environment reappears and BMAC holds the reservation,
			// the durable intent is honored.
			seedPositiveClaim(infraEnv)
			res, err = pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(res).To(Equal(ctrl.Result{}), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")

			b3 := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, b3)).To(Succeed(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(b3.GetAnnotations()).To(HaveKeyWithValue(BMH_REBOOT_ANNOTATION, BMH_REBOOT_FORCE_VALUE), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			pending = meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition))
			Expect(pending).ToNot(BeNil(), "keeps the reboot intent when the InfraEnv vanishes mid-reconcile")
			Expect(pending.Status).To(Equal(metav1.ConditionFalse), "the reboot intent completes and is cleared")
		})

		It("does not write for a PreprovisioningImage that was deleted mid-reconcile", func() {
			seedPositiveClaim(infraEnv)

			ghost := &flakyPPIGetNotFound{Reader: c, calls: new(int), fail: map[int]bool{1: true}}
			pr3 := &PreprovisioningImageReconciler{
				Client:           c,
				APIReader:        ghost,
				Log:              common.GetTestLog(),
				Installer:        mockInstallerInternal,
				CRDEventsHandler: mockCRDEventsHandler,
				VersionsHandler:  mockVersionHandler,
				OcRelease:        mockOcRelease,
				Config: PreprovisioningImageControllerConfig{
					BaremetalIronicAgentImage:       defaultIronicImage,
					BaremetalIronicAgentImageForArm: "ironic-agent-arm64:latest",
				},
				BMOUtils: mockBMOUtils,
			}

			res, err := pr3.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "a deleted PPI is not an error")

			bmh2 := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, bmh2)).To(Succeed(), "does not write for a PreprovisioningImage that was deleted mid-reconcile")
			Expect(bmh2.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "does not write for a PreprovisioningImage that was deleted mid-reconcile")
			Expect(res.RequeueAfter).To(BeNumerically(">", 0), "requeues with a short backoff and lets the replacement image reconcile decide")
		})

		It("waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots", func() {
			seedPositiveClaim(infraEnv)
			Expect(c.Delete(ctx, infraEnv)).To(Succeed(), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")

			restored := newInfraEnv("testInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{})
			restored.Status.ISODownloadURL = newURL
			restored.Status.CreatedTime = &metav1.Time{Time: metav1.Now().Add(-InfraEnvImageCooldownPeriod)}
			restored.Status.Conditions = []conditionsv1.Condition{{Type: aiv1beta1.ImageCreatedCondition,
				Status:  corev1.ConditionTrue,
				Reason:  "some reason",
				Message: "Some message",
			}}
			Expect(c.Create(ctx, restored)).To(Succeed(), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")

			bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}

			// The stale claim names a different InfraEnv incarnation: the PPI
			// controller must not consume the image change yet.
			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")
			Expect(res).To(Equal(ctrl.Result{}), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")
			Expect(ppi.Status.ImageUrl).To(Equal(oldURL), "image change must not be consumed while the claim is stale")
			updated := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, updated)).To(Succeed(), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")

			// BMAC releases the stale claim and re-claims the restored InfraEnv
			// (simulated here by seeding the re-claim); the BMH watch wakes the
			// PPI controller, which now publishes and reboots.
			seedPositiveClaim(restored)
			res, err = pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")
			Expect(res).To(Equal(ctrl.Result{}), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")
			Expect(ppi.Status.ImageUrl).To(Equal(newURL), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")
			Expect(c.Get(ctx, bmhKey, updated)).To(Succeed(), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_REBOOT_ANNOTATION, BMH_REBOOT_FORCE_VALUE), "waits for BMAC to re-claim a restored InfraEnv (stale claim), then publishes and reboots")
		})

		It("does not reboot when the PreprovisioningImage owner UID does not match the live BMH", func() {
			seedPositiveClaim(infraEnv)

			bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}
			ppiKey := types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}
			updatedPPI := &metal3_v1alpha1.PreprovisioningImage{}
			Expect(c.Get(ctx, ppiKey, updatedPPI)).To(Succeed(), "does not reboot when the PreprovisioningImage owner UID does not match the live BMH")
			updatedPPI.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "metal3.io/v1alpha1",
				Kind:       "BareMetalHost",
				Name:       bmh.Name,
				UID:        "some-other-bmh-uid",
			}}
			Expect(c.Update(ctx, updatedPPI)).To(Succeed(), "does not reboot when the PreprovisioningImage owner UID does not match the live BMH")

			live := &metal3_v1alpha1.BareMetalHost{}

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "does not reboot when the PreprovisioningImage owner UID does not match the live BMH")
			Expect(res).To(Equal(ctrl.Result{}), "does not reboot when the PreprovisioningImage owner UID does not match the live BMH")

			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "does not reboot when the PreprovisioningImage owner UID does not match the live BMH")
			Expect(live.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "does not reboot when the PreprovisioningImage owner UID does not match the live BMH")
		})

		It("publishes the image status for a BMH that is being deleted", func() {
			seedPositiveClaim(infraEnv)

			bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}
			live := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "publishes the image status for a BMH that is being deleted")
			live.Finalizers = []string{"example.com/keep"}
			Expect(c.Update(ctx, live)).To(Succeed(), "publishes the image status for a BMH that is being deleted")
			Expect(c.Delete(ctx, live)).To(Succeed(), "publishes the image status for a BMH that is being deleted")

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "publishes the image status for a BMH that is being deleted")
			Expect(res).To(Equal(ctrl.Result{}), "publishes the image status for a BMH that is being deleted")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "publishes the image status for a BMH that is being deleted")
			Expect(ppi.Status.ImageUrl).To(Equal(newURL), "publishes the image status for a BMH that is being deleted")
		})

		It("does not request a reboot for a BMH that is being deleted", func() {
			seedPositiveClaim(infraEnv)

			bmhKey := types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}
			live := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, live)).To(Succeed(), "does not request a reboot for a BMH that is being deleted")
			live.Finalizers = []string{"example.com/keep"}
			Expect(c.Update(ctx, live)).To(Succeed(), "does not request a reboot for a BMH that is being deleted")
			Expect(c.Delete(ctx, live)).To(Succeed(), "does not request a reboot for a BMH that is being deleted")

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "does not request a reboot for a BMH that is being deleted")
			Expect(res).To(Equal(ctrl.Result{}), "does not request a reboot for a BMH that is being deleted")

			terminating := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, bmhKey, terminating)).To(Succeed(), "does not request a reboot for a BMH that is being deleted")
			Expect(terminating.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "does not request a reboot for a BMH that is being deleted")
		})

		It("does not reboot an initial image publication (no previous image)", func() {
			Expect(c.Delete(ctx, ppi)).To(Succeed(), "does not reboot an initial image publication (no previous image)")

			freshPPI := newPreprovisioningImage("testPPIInitial", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
			Expect(c.Create(ctx, freshPPI)).To(Succeed(), "does not reboot an initial image publication (no previous image)")
			seedPositiveClaim(infraEnv)

			res, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(freshPPI))
			Expect(err).ToNot(HaveOccurred(), "does not reboot an initial image publication (no previous image)")
			Expect(res).To(Equal(ctrl.Result{}), "does not reboot an initial image publication (no previous image)")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: freshPPI.Name}, freshPPI)).To(Succeed(), "does not reboot an initial image publication (no previous image)")
			Expect(freshPPI.Status.ImageUrl).To(Equal(newURL), "does not reboot an initial image publication (no previous image)")

			live := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, live)).To(Succeed(), "does not reboot an initial image publication (no previous image)")
			Expect(live.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "does not reboot an initial image publication (no previous image)")
		})

		conflictReconciler := func(conflicting *conflictInjectingClient) *PreprovisioningImageReconciler {
			return &PreprovisioningImageReconciler{
				Client:           conflicting,
				APIReader:        c,
				Log:              common.GetTestLog(),
				Installer:        mockInstallerInternal,
				CRDEventsHandler: mockCRDEventsHandler,
				VersionsHandler:  mockVersionHandler,
				OcRelease:        mockOcRelease,
				Config: PreprovisioningImageControllerConfig{
					BaremetalIronicAgentImage:       defaultIronicImage,
					BaremetalIronicAgentImageForArm: "ironic-agent-arm64:latest",
				},
				BMOUtils: mockBMOUtils,
			}
		}

		It("does not attempt a reboot when a stale cached claim disagrees with the uncached read", func() {
			seedPositiveClaim(infraEnv)

			stale := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, stale)).To(Succeed(), "does not attempt a reboot when a stale cached claim disagrees with the uncached read")

			// The fresh store has moved on to a foreign consumer; only the
			// stale snapshot still shows our claim.
			live := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, live)).To(Succeed(), "does not attempt a reboot when a stale cached claim disagrees with the uncached read")
			live.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "other-machine"}
			delete(live.Annotations, BMH_CONSUMER_CLAIM_ANNOTATION)
			Expect(c.Update(ctx, live)).To(Succeed(), "does not attempt a reboot when a stale cached claim disagrees with the uncached read")

			flaky := &conflictInjectingClient{Client: &staticBMHClient{Client: c, snapshot: stale}, injectConflict: false}
			res, err := conflictReconciler(flaky).Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "does not attempt a reboot when a stale cached claim disagrees with the uncached read")
			Expect(res).To(Equal(ctrl.Result{}), "does not attempt a reboot when a stale cached claim disagrees with the uncached read")
			Expect(flaky.attemptedRebootWrites).To(Equal(0), "the reboot writer must reject readiness before producing any patch")
			Expect(flaky.successfulRebootWrites).To(Equal(0), "the reboot writer must reject readiness before producing any patch")
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "does not attempt a reboot when a stale cached claim disagrees with the uncached read")
			pending := meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition))
			Expect(pending == nil || pending.Status == metav1.ConditionFalse).To(BeTrue(), "RebootPending must never become True when readiness rejects the stale claim before the writer runs")
			Expect(live.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "does not attempt a reboot when a stale cached claim disagrees with the uncached read")
		})
		It("reboots exactly once after an unrelated conflict (fresh read still shows our claim)", func() {
			seedPositiveClaim(infraEnv)
			flaky := &conflictInjectingClient{Client: c, injectConflict: true}

			res, err := conflictReconciler(flaky).Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "reboots exactly once after an unrelated conflict (fresh read still shows our claim)")
			Expect(res).To(Equal(ctrl.Result{}), "reboots exactly once after an unrelated conflict (fresh read still shows our claim)")
			Expect(flaky.successfulRebootWrites).To(Equal(1), "reboots exactly once after an unrelated conflict (fresh read still shows our claim)")

			expect := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, expect)).To(Succeed(), "reboots exactly once after an unrelated conflict (fresh read still shows our claim)")
			Expect(expect.GetAnnotations()).To(HaveKeyWithValue(BMH_REBOOT_ANNOTATION, BMH_REBOOT_FORCE_VALUE), "reboots exactly once after an unrelated conflict (fresh read still shows our claim)")
			Expect(expect.Spec.ConsumerRef).ToNot(BeNil(), "reboots exactly once after an unrelated conflict (fresh read still shows our claim)")
			Expect(expect.Spec.ConsumerRef.Kind).To(Equal("InfraEnv"), "reboots exactly once after an unrelated conflict (fresh read still shows our claim)")
		})

		It("does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)", func() {
			seedPositiveClaim(infraEnv)
			flaky := &conflictInjectingClient{Client: c, injectConflict: true, ownershipChange: true}

			res, err := conflictReconciler(flaky).Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			Expect(res).To(Equal(ctrl.Result{}), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			Expect(flaky.successfulRebootWrites).To(Equal(0), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			Expect(ppi.Status.ImageUrl).To(Equal(newURL), "the image change is consumed by the status publish; the lost reboot is the accepted narrow-window trade-off of publish-before-reboot")

			updated := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, updated)).To(Succeed(), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			Expect(updated.Spec.ConsumerRef.Kind).To(Equal("Machine"), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")

			// A foreign takeover is terminal ineligibility: intent dropped.
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			pending := meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition))
			Expect(pending).ToNot(BeNil(), "does not reboot when the reservation is lost before the reboot lands (conflict with ownership change)")
			Expect(pending.Status).To(Equal(metav1.ConditionFalse), "a foreign takeover terminates the reboot intent")
		})

		It("keeps the reboot intent when the reservation is lost mid-write but the host stays claimable", func() {
			seedPositiveClaim(infraEnv)
			flaky := &conflictInjectingClient{Client: c, injectConflict: true, releasedClaim: true}

			res, err := conflictReconciler(flaky).Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).ToNot(HaveOccurred(), "keeps the reboot intent when the reservation is lost mid-write but the host stays claimable")
			Expect(res).To(Equal(ctrl.Result{}), "keeps the reboot intent when the reservation is lost mid-write but the host stays claimable")
			Expect(flaky.successfulRebootWrites).To(Equal(0), "keeps the reboot intent when the reservation is lost mid-write but the host stays claimable")

			updated := &metal3_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: bmh.Name}, updated)).To(Succeed(), "keeps the reboot intent when the reservation is lost mid-write but the host stays claimable")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "the reservation must be released by the out-of-band change")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_REBOOT_ANNOTATION), "keeps the reboot intent when the reservation is lost mid-write but the host stays claimable")

			// A durable intent is kept so the reboot can be requested once BMAC re-claims.
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: ppi.Name}, ppi)).To(Succeed(), "keeps the reboot intent when the reservation is lost mid-write but the host stays claimable")
			pending := meta.FindStatusCondition(ppi.Status.Conditions, string(rebootPendingCondition))
			Expect(pending).ToNot(BeNil(), "the reboot intent must survive losing the reservation mid-write")
			Expect(pending.Status).To(Equal(metav1.ConditionTrue), "keeps the reboot intent when the reservation is lost mid-write but the host stays claimable")
		})
	})
})

var _ = Describe("mapBMHtoPPI", func() {
	It("returns a request for the matching object", func() {
		bmh := &metal3_v1alpha1.BareMetalHost{ObjectMeta: metav1.ObjectMeta{Name: "testBMH", Namespace: testNamespace}}
		requests := mapBMHtoPPI(context.Background(), bmh)
		Expect(len(requests)).To(Equal(1))
		Expect(requests[0].Namespace).To(Equal(bmh.Namespace))
		Expect(requests[0].Name).To(Equal(bmh.Name))
	})
})

func checkImageConditionFailed(c client.Client, ppi *metal3_v1alpha1.PreprovisioningImage, reason string, messageSubstring string) {
	ppiKey := types.NamespacedName{Namespace: ppi.Namespace, Name: ppi.Name}
	Expect(c.Get(context.TODO(), ppiKey, ppi)).To(Succeed())
	fmt.Printf("%+v\n", ppi.Status.Conditions)
	readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
	Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
	errorCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageError))
	Expect(errorCondition.Status).To(Equal(metav1.ConditionTrue))
	for _, condition := range []metav1.Condition{*readyCondition, *errorCondition} {
		Expect(condition.Message).To(ContainSubstring(messageSubstring))
		Expect(condition.Reason).To(Equal(reason))
	}
}

func SetImageUrl(ppi *metal3_v1alpha1.PreprovisioningImage, infraEnv aiv1beta1.InfraEnv) {
	ppi.Status.ImageUrl = infraEnv.Status.ISODownloadURL
	ppi.Status.Conditions = []metav1.Condition{
		{Type: string(metal3_v1alpha1.ConditionImageReady),
			Reason:  infraEnv.Status.Conditions[0].Reason,
			Message: infraEnv.Status.Conditions[0].Message,
			Status:  metav1.ConditionStatus(infraEnv.Status.Conditions[0].Status)},
		{Type: string(metal3_v1alpha1.ConditionImageError),
			Reason:  infraEnv.Status.Conditions[0].Reason,
			Message: infraEnv.Status.Conditions[0].Message,
			Status:  metav1.ConditionFalse},
	}
}

func validateStatus(imageURL string, ExpectedImageReadyCondition *conditionsv1.Condition, ppi *metal3_v1alpha1.PreprovisioningImage) {
	Expect(imageURL).To(Equal(ppi.Status.ImageUrl))
	readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
	Expect(metav1.ConditionStatus(ExpectedImageReadyCondition.Status)).To(Equal(readyCondition.Status))
	Expect(ExpectedImageReadyCondition.Message).To(Equal(readyCondition.Message))
	Expect(ExpectedImageReadyCondition.Reason).To(Equal(readyCondition.Reason))
	Expect(corev1.ConditionFalse).To(Not(Equal(
		meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageError)).Status)))

}

var _ = Describe("PreprovisioningImage deletion protection", func() {
	var (
		c                     client.Client
		pr                    *PreprovisioningImageReconciler
		mockCtrl              *gomock.Controller
		mockInstallerInternal *bminventory.MockInstallerInternals
		mockCRDEventsHandler  *MockCRDEventsHandler
		mockVersionHandler    *versions.MockHandler
		mockOcRelease         *oc.MockRelease
		mockBMOUtils          *MockBMOUtils
		ctx                   = context.Background()
		ppi                   *metal3_v1alpha1.PreprovisioningImage
		bmh                   *metal3_v1alpha1.BareMetalHost
	)

	BeforeEach(func() {
		schemes := runtime.NewScheme()
		Expect(configv1.AddToScheme(schemes)).To(Succeed())
		Expect(metal3_v1alpha1.AddToScheme(schemes)).To(Succeed())
		Expect(aiv1beta1.AddToScheme(schemes)).To(Succeed())
		c = fakeclient.NewClientBuilder().WithScheme(schemes).
			WithStatusSubresource(&metal3_v1alpha1.PreprovisioningImage{}, &metal3_v1alpha1.BareMetalHost{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		mockCRDEventsHandler = NewMockCRDEventsHandler(mockCtrl)
		mockVersionHandler = versions.NewMockHandler(mockCtrl)
		mockOcRelease = oc.NewMockRelease(mockCtrl)
		mockBMOUtils = NewMockBMOUtils(mockCtrl)

		pr = &PreprovisioningImageReconciler{
			Client:           c,
			Log:              common.GetTestLog(),
			Installer:        mockInstallerInternal,
			CRDEventsHandler: mockCRDEventsHandler,
			VersionsHandler:  mockVersionHandler,
			OcRelease:        mockOcRelease,
			BMOUtils:         mockBMOUtils,
		}

		bmh = &metal3_v1alpha1.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "testBMH",
				Namespace: testNamespace,
			},
			Spec: metal3_v1alpha1.BareMetalHostSpec{
				AutomatedCleaningMode: metal3_v1alpha1.CleaningModeMetadata,
			},
		}
		Expect(c.Create(ctx, bmh)).To(Succeed())

		ppi = newPreprovisioningImage("testPPI", testNamespace, InfraEnvLabel, "testInfraEnv", bmh.Name)
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Context("ensurePreprovisioningImageFinalizer", func() {
		It("adds finalizer when not present on PreprovisioningImage", func() {
			ppi.Finalizers = []string{}
			Expect(c.Create(ctx, ppi)).To(Succeed())

			// Reconcile and verify finalizer was added
			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{Requeue: true}))

			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(c.Get(ctx, key, ppi)).To(Succeed())
			Expect(ppi.GetFinalizers()).To(ContainElement(PreprovisioningImageFinalizerName))
		})

		It("does nothing when finalizer is already present on PreprovisioningImage", func() {
			Expect(c.Create(ctx, ppi)).To(Succeed())

			// Reconcile and verify finalizer was not added again
			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(c.Get(ctx, key, ppi)).To(Succeed())
			Expect(ppi.GetFinalizers()).To(HaveLen(1))
			Expect(ppi.GetFinalizers()).To(ContainElement(PreprovisioningImageFinalizerName))
		})
	})

	Context("handlePreprovisioningImageDeletion", func() {
		It("allows deletion when finalizer is not present", func() {
			ppi.OwnerReferences = []metav1.OwnerReference{}
			Expect(c.Create(ctx, ppi)).To(Succeed())
			// Delete ppi
			Expect(c.Delete(ctx, ppi)).To(Succeed())

			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify ppi was deleted
			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(k8serrors.IsNotFound(c.Get(ctx, key, ppi))).To(BeTrue())
		})

		It("removes finalizer and allows deletion when BMH not found", func() {
			// Set owner reference to a non-existent BMH
			ppi.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "metal3.io/v1alpha1",
				Kind:       "BareMetalHost",
				Name:       "nonExistentBMH",
			}}
			Expect(c.Create(ctx, ppi)).To(Succeed())
			// Delete ppi
			Expect(c.Delete(ctx, ppi)).To(Succeed())
			// Reconcile and verify ppi was deleted
			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify ppi was deleted
			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(k8serrors.IsNotFound(c.Get(ctx, key, ppi))).To(BeTrue())
		})

		It("blocks deletion when BMH has metadata cleaning enabled and is being deleted", func() {
			Expect(c.Create(ctx, ppi)).To(Succeed())
			// Delete ppi
			Expect(c.Delete(ctx, ppi)).To(Succeed())

			// UpdateBMH to set metadata cleaning enabled
			bmh.Spec.AutomatedCleaningMode = metal3_v1alpha1.CleaningModeMetadata
			bmh.Status.Provisioning.State = metal3_v1alpha1.StateDeprovisioning
			bmh.Finalizers = []string{"arbitraryfinalizer"}
			Expect(c.Update(ctx, bmh)).To(Succeed())
			// Set BMH to be deleting
			Expect(c.Delete(ctx, bmh)).To(Succeed())

			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))

			Expect(err).To(BeNil())
			Expect(result.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes

			// Verify finalizer was NOT removed
			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(c.Get(ctx, key, ppi)).To(Succeed())
			Expect(ppi.GetFinalizers()).To(ContainElement(PreprovisioningImageFinalizerName))
		})

		It("allows deletion when BMH has cleaning disabled", func() {
			Expect(c.Create(ctx, ppi)).To(Succeed())
			// Delete ppi
			Expect(c.Delete(ctx, ppi)).To(Succeed())
			// Set BMH cleaning to disabled
			bmh.Spec.AutomatedCleaningMode = metal3_v1alpha1.CleaningModeDisabled
			Expect(c.Update(ctx, bmh)).To(Succeed())
			Expect(c.Delete(ctx, bmh)).To(Succeed())

			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))

			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify ppi was deleted
			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(k8serrors.IsNotFound(c.Get(ctx, key, ppi))).To(BeTrue())
		})

		It("allows deletion when BMH finished deprovisioning with state deleting", func() {
			Expect(c.Create(ctx, ppi)).To(Succeed())
			// Delete ppi
			Expect(c.Delete(ctx, ppi)).To(Succeed())
			// Set BMH to be deleting
			bmh.Spec.AutomatedCleaningMode = metal3_v1alpha1.CleaningModeMetadata
			bmh.Status.Provisioning.State = metal3_v1alpha1.StateDeleting
			Expect(c.Update(ctx, bmh)).To(Succeed())
			Expect(c.Delete(ctx, bmh)).To(Succeed())

			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))

			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify ppi was deleted
			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(k8serrors.IsNotFound(c.Get(ctx, key, ppi))).To(BeTrue())
		})

		It("allows deletion when BMH finished deprovisioning with state powering off before delete", func() {
			Expect(c.Create(ctx, ppi)).To(Succeed())
			// Delete ppi
			Expect(c.Delete(ctx, ppi)).To(Succeed())
			// Set BMH to be deleting
			bmh.Spec.AutomatedCleaningMode = metal3_v1alpha1.CleaningModeMetadata
			bmh.Status.Provisioning.State = metal3_v1alpha1.StatePoweringOffBeforeDelete
			Expect(c.Update(ctx, bmh)).To(Succeed())
			Expect(c.Delete(ctx, bmh)).To(Succeed())

			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))

			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify ppi was deleted
			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(k8serrors.IsNotFound(c.Get(ctx, key, ppi))).To(BeTrue())
		})

		It("blocks deletion when BMH has metadata cleaning enabled but is NOT being deleted", func() {
			Expect(c.Create(ctx, ppi)).To(Succeed())
			// Delete ppi
			Expect(c.Delete(ctx, ppi)).To(Succeed())
			// BMH is not being deleted (no DeletionTimestamp)
			result, err := pr.Reconcile(ctx, newPreprovisioningImageRequest(ppi))

			Expect(err).To(BeNil())
			Expect(result.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes

			// Verify ppi finalizer was not removed
			key := types.NamespacedName{Name: ppi.Name, Namespace: ppi.Namespace}
			Expect(c.Get(ctx, key, ppi)).To(Succeed())
			Expect(ppi.GetFinalizers()).To(ContainElement(PreprovisioningImageFinalizerName))
		})
	})
})

var _ = Describe("classifyBMHReboot", func() {
	baseHost := func() *metal3_v1alpha1.BareMetalHost {
		host := &metal3_v1alpha1.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "h",
				Namespace: "ns",
				UID:       "host-uid",
				Labels:    map[string]string{BMH_INFRA_ENV_LABEL: "env"},
				Annotations: map[string]string{
					BMH_CONSUMER_CLAIM_ANNOTATION: "ns/env@env-uid",
				},
			},
			Spec: metal3_v1alpha1.BareMetalHostSpec{
				ConsumerRef: &corev1.ObjectReference{
					APIVersion: aiv1beta1.GroupVersion.String(),
					Kind:       "InfraEnv",
					Namespace:  "ns",
					Name:       "env",
					UID:        "env-uid",
				},
			},
			Status: metal3_v1alpha1.BareMetalHostStatus{
				Provisioning: metal3_v1alpha1.ProvisionStatus{State: metal3_v1alpha1.StateReady},
			},
		}
		return host
	}
	baseEnv := func() *aiv1beta1.InfraEnv {
		return &aiv1beta1.InfraEnv{ObjectMeta: metav1.ObjectMeta{Name: "env", Namespace: "ns", UID: "env-uid"}}
	}
	basePPI := func() *metal3_v1alpha1.PreprovisioningImage {
		return &metal3_v1alpha1.PreprovisioningImage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "h",
				Namespace: "ns",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "metal3.io/v1alpha1",
					Kind:       "BareMetalHost",
					Name:       "h",
					UID:        "host-uid",
				}},
			},
		}
	}

	DescribeTable("classifies BMH reboot eligibility",
		func(mutateHost func(*metal3_v1alpha1.BareMetalHost), mutateEnv func(*aiv1beta1.InfraEnv), mutatePPI func(*metal3_v1alpha1.PreprovisioningImage), want bmhRebootEligibility) {
			host, env, ppi := baseHost(), baseEnv(), basePPI()
			mutateHost(host)
			mutateEnv(env)
			mutatePPI(ppi)
			Expect(classifyBMHReboot(host, ppi, env)).To(Equal(want), "classifies BMH reboot eligibility the same for equivalent inputs")
		},
		Entry("live claim, matching live env, correct PPI owner",
			func(*metal3_v1alpha1.BareMetalHost) {}, func(*aiv1beta1.InfraEnv) {}, func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootEligible),
		Entry("host is being deleted",
			func(h *metal3_v1alpha1.BareMetalHost) { t := metav1.Now(); h.DeletionTimestamp = &t },
			func(*aiv1beta1.InfraEnv) {}, func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootIneligible),
		Entry("host is provisioned",
			func(h *metal3_v1alpha1.BareMetalHost) { h.Status.Provisioning.State = metal3_v1alpha1.StateProvisioned },
			func(*aiv1beta1.InfraEnv) {}, func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootIneligible),
		Entry("terminating InfraEnv waits when the host selects it and carries a recorded claim for it",
			func(*metal3_v1alpha1.BareMetalHost) {},
			func(e *aiv1beta1.InfraEnv) { t := metav1.Now(); e.DeletionTimestamp = &t },
			func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootWaitForClaim),
		Entry("terminating InfraEnv is ineligible when the host's claim points at a different InfraEnv",
			func(h *metal3_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: aiv1beta1.GroupVersion.String(), Kind: "InfraEnv", Namespace: "ns", Name: "other", UID: "other-uid"}
				h.Annotations[BMH_CONSUMER_CLAIM_ANNOTATION] = "ns/other@other-uid"
			},
			func(e *aiv1beta1.InfraEnv) { t := metav1.Now(); e.DeletionTimestamp = &t },
			func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootIneligible),
		Entry("terminating InfraEnv waits when the host is unclaimed",
			func(h *metal3_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = nil
				h.Annotations = map[string]string{}
			},
			func(e *aiv1beta1.InfraEnv) { t := metav1.Now(); e.DeletionTimestamp = &t },
			func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootWaitForClaim),
		Entry("terminating InfraEnv is ineligible when the host selects another InfraEnv",
			func(h *metal3_v1alpha1.BareMetalHost) { h.Labels[BMH_INFRA_ENV_LABEL] = "other" },
			func(e *aiv1beta1.InfraEnv) { t := metav1.Now(); e.DeletionTimestamp = &t },
			func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootIneligible),
		Entry("InfraEnv lives in a different namespace",
			func(*metal3_v1alpha1.BareMetalHost) {},
			func(e *aiv1beta1.InfraEnv) { e.Namespace = "other" },
			func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootIneligible),
		Entry("the label selects another InfraEnv",
			func(h *metal3_v1alpha1.BareMetalHost) { h.Labels[BMH_INFRA_ENV_LABEL] = "other" },
			func(*aiv1beta1.InfraEnv) {}, func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootIneligible),
		Entry("the PreprovisioningImage is missing a BareMetalHost owner reference",
			func(*metal3_v1alpha1.BareMetalHost) {},
			func(*aiv1beta1.InfraEnv) {}, func(p *metal3_v1alpha1.PreprovisioningImage) { p.OwnerReferences = nil },
			bmhRebootIneligible),
		Entry("the PreprovisioningImage owner UID does not match the host",
			func(*metal3_v1alpha1.BareMetalHost) {},
			func(*aiv1beta1.InfraEnv) {},
			func(p *metal3_v1alpha1.PreprovisioningImage) { p.OwnerReferences[0].UID = "other" },
			bmhRebootIneligible),
		Entry("the host carries a foreign consumerRef",
			func(h *metal3_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "other", Name: "m"}
				delete(h.Annotations, BMH_CONSUMER_CLAIM_ANNOTATION)
			},
			func(*aiv1beta1.InfraEnv) {}, func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootIneligible),
		Entry("claimable but unclaimed: wait for the BMAC claim",
			func(h *metal3_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = nil
				delete(h.Annotations, BMH_CONSUMER_CLAIM_ANNOTATION)
			},
			func(*aiv1beta1.InfraEnv) {}, func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootWaitForClaim),
		Entry("recorded claim for a previous InfraEnv incarnation: wait for BMAC to re-claim",
			func(*metal3_v1alpha1.BareMetalHost) {},
			func(e *aiv1beta1.InfraEnv) { e.UID = "env-uid-2" },
			func(*metal3_v1alpha1.PreprovisioningImage) {}, bmhRebootWaitForClaim),
	)
})
