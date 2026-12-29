package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/ginkgo/extensions/table"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/api/hiveextension/v1beta1"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/gencrypto"
	"github.com/openshift/assisted-service/internal/versions"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/auth"
	"github.com/openshift/assisted-service/restapi/operations/installer"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	"github.com/pkg/errors"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func newInfraEnvRequest(image *aiv1beta1.InfraEnv) ctrl.Request {
	namespacedName := types.NamespacedName{
		Namespace: image.ObjectMeta.Namespace,
		Name:      image.ObjectMeta.Name,
	}
	return ctrl.Request{NamespacedName: namespacedName}
}

func newInfraEnvImage(name, namespace string, spec aiv1beta1.InfraEnvSpec) *aiv1beta1.InfraEnv {
	return &aiv1beta1.InfraEnv{
		TypeMeta: metav1.TypeMeta{
			Kind:       "InfraEnv",
			APIVersion: fmt.Sprintf("%s/%s", aiv1beta1.GroupVersion.Group, aiv1beta1.GroupVersion.Version),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: spec,
	}
}

func newNMStateConfig(name, namespace, NMStateLabelName, NMStateLabelValue string, spec aiv1beta1.NMStateConfigSpec) *aiv1beta1.NMStateConfig {
	return &aiv1beta1.NMStateConfig{
		TypeMeta: metav1.TypeMeta{
			Kind:       "NMStateConfig",
			APIVersion: fmt.Sprintf("%s/%s", aiv1beta1.GroupVersion.Group, aiv1beta1.GroupVersion.Version),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{NMStateLabelName: NMStateLabelValue},
		},
		Spec: spec,
	}
}

var _ = Describe("infraEnv reconcile", func() {
	var (
		c                     client.Client
		ir                    *InfraEnvReconciler
		mockCtrl              *gomock.Controller
		mockInstallerInternal *bminventory.MockInstallerInternals
		mockOSImages          *versions.MockOSImages
		ctx                   = context.Background()
		sId                   strfmt.UUID
		backEndCluster        = &common.Cluster{Cluster: models.Cluster{ID: &sId}}
		backendInfraEnv       = &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId}}
		downloadURL           = "https://downloadurl"
		eventURL              string
		infraEnvArch          = "x86_64"
		ocpVersion            = "4.10"
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).
			WithStatusSubresource(&aiv1beta1.InfraEnv{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		mockOSImages = versions.NewMockOSImages(mockCtrl)
		sId = strfmt.UUID(uuid.New().String())
		ir = &InfraEnvReconciler{
			Client:              c,
			Config:              InfraEnvConfig{ImageType: models.ImageTypeMinimalIso},
			Log:                 common.GetTestLog(),
			Installer:           mockInstallerInternal,
			APIReader:           c,
			ServiceBaseURL:      "https://www.acme.com",
			ImageServiceBaseURL: "https://images.example.com",
			OsImages:            mockOSImages,
			PullSecretHandler:   NewPullSecretHandler(c, c, mockInstallerInternal),
			AuthType:            auth.TypeNone,
			ImageServiceEnabled: true,
		}
		pullSecret := getDefaultTestPullSecret("pull-secret", testNamespace)
		eventURL = fmt.Sprintf("%s/api/assisted-install/v2/events?infra_env_id=%s", ir.ServiceBaseURL, sId)
		Expect(c.Create(ctx, pullSecret)).To(BeNil())
		mockOSImages.EXPECT().GetOpenshiftVersions().Return([]string{"4.8"}).AnyTimes()
		mockOSImages.EXPECT().GetOsImageOrLatest(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&models.OsImage{CPUArchitecture: swag.String(infraEnvArch), OpenshiftVersion: swag.String(ocpVersion)}, nil).AnyTimes()
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("Happy flow - reconciling a non-existing infraEnv should be successful", func() {
		nonexistingInfraEnv := newInfraEnvImage("nonexistingInfraEnv", "namespace", aiv1beta1.InfraEnvSpec{})
		result, err := ir.Reconcile(ctx, newInfraEnvRequest(nonexistingInfraEnv))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	Context("Mirror registry", func() {

		createUserMirrorRegistryConfigmap := func(registryToml string, certificate string) {
			registryCM := newUserProvidedRegistryCM(registryToml, certificate)
			Expect(c.Create(ctx, registryCM)).ShouldNot(HaveOccurred())
		}

		When("the user-provided valid image registry contains correct data", func() {
			It("Successfully parse and set the given user configmap", func() {
				createUserMirrorRegistryConfigmap(getSecureRegistryToml(), mirrorRegistryCertificate)

				clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
				Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
				mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
				mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
				mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, gomock.Any()).
					Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
						Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
						Expect(mirrorRegistryConfiguration).To(Not(BeNil()))
						Expect(mirrorRegistryConfiguration.RegistriesConf).To(Equal(getSecureRegistryToml()))
						Expect(mirrorRegistryConfiguration.CaBundleCrt).To(Equal(mirrorRegistryCertificate))
					}).Return(
					&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch, StaticNetworkConfig: "foobar"}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

				infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
					ClusterRef:        &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
					PullSecretRef:     &corev1.LocalObjectReference{Name: "pull-secret"},
					MirrorRegistryRef: &v1beta1.MirrorRegistryConfigMapReference{Name: providedMirrorRegistryCMName, Namespace: testNamespace},
				})
				Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

				res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
				key := types.NamespacedName{
					Namespace: testNamespace,
					Name:      "infraEnvImage",
				}

				Expect(err).To(BeNil())
				Expect(res).To(Equal(ctrl.Result{}))
				Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())

			})
		})

	})

	It("create new infraEnv minimal-iso image - success", func() {
		imageInfo := models.ImageInfo{
			DownloadURL: "https://downloadurl",
			CreatedAt:   time.Now(),
		}
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
				Expect(params.InfraEnvUpdateParams.ImageType).To(Equal(models.ImageTypeMinimalIso))
			}).Return(
			&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch, StaticNetworkConfig: "foobar"}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		Expect(infraEnvImage.Status.ISODownloadURL).To(Equal(imageInfo.DownloadURL))
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.StaticNetworkDownloadURL).To(Equal(fmt.Sprintf("https://www.acme.com/api/assisted-install/v2/infra-envs/%s/downloads/files?file_name=static-network-config", &sId)))
		Expect(infraEnvImage.Status.CreatedTime).ToNot(BeNil())
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(aiv1beta1.InfraEnvAvailableMessage + ": Image has been created"))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.InfraEnvAvailableReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(infraEnvImage.Status.AgentLabelSelector).To(Equal(metav1.LabelSelector{MatchLabels: map[string]string{aiv1beta1.InfraEnvNameLabel: "infraEnvImage"}}))

		By("validate events URL")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).NotTo(BeEmpty())
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(HavePrefix(eventURL))
	})

	It("create new infraEnv full-iso image - success", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
				Expect(params.InfraEnvUpdateParams.ImageType).To(Equal(models.ImageTypeFullIso))
			}).Return(
			&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		infraEnvImage.Spec.ImageType = models.ImageTypeFullIso
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		Expect(infraEnvImage.Status.ISODownloadURL).To(Equal(downloadURL))
		Expect(infraEnvImage.Status.CreatedTime).ToNot(BeNil())
		Expect(infraEnvImage.Spec.ImageType).To(Equal(models.ImageTypeFullIso))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(aiv1beta1.InfraEnvAvailableMessage + ": Image has been created"))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.InfraEnvAvailableReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionTrue))

		By("validate events URL")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).NotTo(BeEmpty())
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(HavePrefix(eventURL))
	})

	It("IPXE with BootOrderControl script type", func() {
		dbInfraEnv := &common.InfraEnv{
			GeneratedAt: strfmt.DateTime(time.Now()),
			InfraEnv: models.InfraEnv{
				ID:              &sId,
				CPUArchitecture: infraEnvArch,
				DownloadURL:     "https://images.example.com/images/best-image",
			},
		}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).Return(dbInfraEnv, nil).Times(1)
		kubeInfraEnv := newInfraEnvImage("myInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{
			PullSecretRef:  &corev1.LocalObjectReference{Name: "pull-secret"},
			IPXEScriptType: aiv1beta1.BootOrderControl,
		})
		Expect(c.Create(ctx, kubeInfraEnv)).To(Succeed())

		_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
		Expect(err).ToNot(HaveOccurred())

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "myInfraEnv",
		}
		Expect(c.Get(ctx, key, kubeInfraEnv)).To(BeNil())

		kernelURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.KernelURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(kernelURL.Scheme).To(Equal("https"))
		Expect(kernelURL.Host).To(Equal("images.example.com"))
		Expect(kernelURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(kernelURL.Query().Get("version")).To(Equal(ocpVersion))

		rootfsURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.RootfsURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(rootfsURL.Scheme).To(Equal("https"))
		Expect(rootfsURL.Host).To(Equal("images.example.com"))
		Expect(rootfsURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(rootfsURL.Query().Get("version")).To(Equal(ocpVersion))

		initrdURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.InitrdURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(initrdURL.Scheme).To(Equal("https"))
		Expect(initrdURL.Host).To(Equal("images.example.com"))
		Expect(initrdURL.Path).To(ContainSubstring(sId.String()))
		Expect(initrdURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(initrdURL.Query().Get("version")).To(Equal(ocpVersion))

		scriptURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.IpxeScriptURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(scriptURL.Scheme).To(Equal("https"))
		Expect(scriptURL.Host).To(Equal("www.acme.com"))
		Expect(scriptURL.Path).To(ContainSubstring(sId.String()))
		Expect(scriptURL.Query().Get("file_name")).To(Equal("ipxe-script"))
		Expect(scriptURL.Query().Get("ipxe_script_type")).To(Equal(bminventory.BootOrderControl))
	})

	It("IPXE with DiscoveryImageAlways script type", func() {
		dbInfraEnv := &common.InfraEnv{
			GeneratedAt: strfmt.DateTime(time.Now()),
			InfraEnv: models.InfraEnv{
				ID:              &sId,
				CPUArchitecture: infraEnvArch,
				DownloadURL:     "https://images.example.com/images/best-image",
			},
		}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).Return(dbInfraEnv, nil).Times(1)
		kubeInfraEnv := newInfraEnvImage("myInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{
			PullSecretRef:  &corev1.LocalObjectReference{Name: "pull-secret"},
			IPXEScriptType: aiv1beta1.DiscoveryImageAlways,
		})
		Expect(c.Create(ctx, kubeInfraEnv)).To(Succeed())

		_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
		Expect(err).ToNot(HaveOccurred())

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "myInfraEnv",
		}
		Expect(c.Get(ctx, key, kubeInfraEnv)).To(BeNil())

		kernelURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.KernelURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(kernelURL.Scheme).To(Equal("https"))
		Expect(kernelURL.Host).To(Equal("images.example.com"))
		Expect(kernelURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(kernelURL.Query().Get("version")).To(Equal(ocpVersion))

		rootfsURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.RootfsURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(rootfsURL.Scheme).To(Equal("https"))
		Expect(rootfsURL.Host).To(Equal("images.example.com"))
		Expect(rootfsURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(rootfsURL.Query().Get("version")).To(Equal(ocpVersion))

		initrdURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.InitrdURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(initrdURL.Scheme).To(Equal("https"))
		Expect(initrdURL.Host).To(Equal("images.example.com"))
		Expect(initrdURL.Path).To(ContainSubstring(sId.String()))
		Expect(initrdURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(initrdURL.Query().Get("version")).To(Equal(ocpVersion))

		scriptURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.IpxeScriptURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(scriptURL.Scheme).To(Equal("https"))
		Expect(scriptURL.Host).To(Equal("www.acme.com"))
		Expect(scriptURL.Path).To(ContainSubstring(sId.String()))
		Expect(scriptURL.Query().Get("file_name")).To(Equal("ipxe-script"))
		Expect(scriptURL.Query().Has("ipxe_script_type")).To(BeFalse())
	})

	It("sets the discovery ignition boot artifact url", func() {
		dbInfraEnv := &common.InfraEnv{
			GeneratedAt: strfmt.DateTime(time.Now()),
			InfraEnv: models.InfraEnv{
				ID:              &sId,
				CPUArchitecture: infraEnvArch,
				DownloadURL:     "https://images.example.com/images/best-image",
			},
		}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).Return(dbInfraEnv, nil).Times(1)
		kubeInfraEnv := newInfraEnvImage("myInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, kubeInfraEnv)).To(Succeed())

		_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
		Expect(err).ToNot(HaveOccurred())

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "myInfraEnv",
		}
		Expect(c.Get(ctx, key, kubeInfraEnv)).To(BeNil())

		ignitionURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.DiscoveryIgnitionURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(ignitionURL.Scheme).To(Equal("https"))
		Expect(ignitionURL.Host).To(Equal("www.acme.com"))
		Expect(ignitionURL.Path).To(Equal(fmt.Sprintf("/api/assisted-install/v2/infra-envs/%s/downloads/files", sId)))
		Expect(ignitionURL.Query().Get("file_name")).To(Equal("discovery.ign"))
	})

	Context("discovery kernel arguments", func() {
		encodeKernelArguments := func(kargs []aiv1beta1.KernelArgument) *string {
			internalKargs := internalKernelArgs(kargs)
			if len(internalKargs) == 0 {
				return nil
			}
			b, err := json.Marshal(&internalKargs)
			Expect(err).ToNot(HaveOccurred())
			return swag.String(string(b))
		}

		kargs1 := []aiv1beta1.KernelArgument{
			{
				Operation: "append",
				Value:     "p1",
			},
			{
				Operation: "append",
				Value:     "p2",
			},
		}
		kargs2 := []aiv1beta1.KernelArgument{
			{
				Operation: "append",
				Value:     "p3",
			},
			{
				Operation: "append",
				Value:     "p4",
			},
		}
		emptyKargs := []aiv1beta1.KernelArgument{}
		DescribeTable("update with kernel arguments",
			func(initialKargs, updateKargs, expectedKargs []aiv1beta1.KernelArgument) {
				dbInfraEnv := &common.InfraEnv{
					GeneratedAt: strfmt.DateTime(time.Now()),
					InfraEnv: models.InfraEnv{
						ID:              &sId,
						CPUArchitecture: infraEnvArch,
						DownloadURL:     "https://images.example.com/images/best-image",
					},
				}
				backendInfraEnv.KernelArguments = encodeKernelArguments(initialKargs)
				mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil).Times(1)
				mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
				kubeInfraEnv := newInfraEnvImage("myInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{
					PullSecretRef:   &corev1.LocalObjectReference{Name: "pull-secret"},
					KernelArguments: initialKargs,
				})
				Expect(c.Create(ctx, kubeInfraEnv)).To(Succeed())
				key := types.NamespacedName{
					Namespace: testNamespace,
					Name:      "myInfraEnv",
				}

				Expect(c.Get(ctx, key, kubeInfraEnv)).To(BeNil())
				mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).Times(1).DoAndReturn(
					func(ctx context.Context, params installer.UpdateInfraEnvParams, _ *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) (*common.InfraEnv, error) {
						Expect(internalKernelArgs(updateKargs)).To(Equal(params.InfraEnvUpdateParams.KernelArguments))
						return dbInfraEnv, nil
					})
				kubeInfraEnv.Spec.KernelArguments = updateKargs
				Expect(c.Update(ctx, kubeInfraEnv)).To(BeNil())
				_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
				Expect(err).ToNot(HaveOccurred())
				Expect(c.Get(ctx, key, kubeInfraEnv)).To(BeNil())
				Expect(kubeInfraEnv.Spec.KernelArguments).To(Equal(expectedKargs))
			},
			Entry("update non existant kargs", nil, kargs1, kargs1),
			Entry("update existing kargs", kargs1, kargs2, kargs2),
			Entry("delete existing kargs with empty kargs", kargs2, emptyKargs, nil),
			Entry("delete existing kargs with nil args", kargs2, nil, nil),
		)
	})

	It("sets boot artifact URLs correctly", func() {
		dbInfraEnv := &common.InfraEnv{
			GeneratedAt: strfmt.DateTime(time.Now()),
			InfraEnv: models.InfraEnv{
				ID:              &sId,
				CPUArchitecture: infraEnvArch,
				DownloadURL:     "https://images.example.com/images/best-image",
			},
		}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).Return(dbInfraEnv, nil).Times(1)
		kubeInfraEnv := newInfraEnvImage("myInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, kubeInfraEnv)).To(Succeed())

		_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
		Expect(err).ToNot(HaveOccurred())

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "myInfraEnv",
		}
		Expect(c.Get(ctx, key, kubeInfraEnv)).To(BeNil())

		kernelURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.KernelURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(kernelURL.Scheme).To(Equal("https"))
		Expect(kernelURL.Host).To(Equal("images.example.com"))
		Expect(kernelURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(kernelURL.Query().Get("version")).To(Equal(ocpVersion))

		rootfsURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.RootfsURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(rootfsURL.Scheme).To(Equal("https"))
		Expect(rootfsURL.Host).To(Equal("images.example.com"))
		Expect(rootfsURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(rootfsURL.Query().Get("version")).To(Equal(ocpVersion))

		initrdURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.InitrdURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(initrdURL.Scheme).To(Equal("https"))
		Expect(initrdURL.Host).To(Equal("images.example.com"))
		Expect(initrdURL.Path).To(ContainSubstring(sId.String()))
		Expect(initrdURL.Query().Get("arch")).To(Equal(infraEnvArch))
		Expect(initrdURL.Query().Get("version")).To(Equal(ocpVersion))

		scriptURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.IpxeScriptURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(scriptURL.Scheme).To(Equal("https"))
		Expect(scriptURL.Host).To(Equal("www.acme.com"))
		Expect(scriptURL.Path).To(ContainSubstring(sId.String()))
		Expect(scriptURL.Query().Get("file_name")).To(Equal("ipxe-script"))
		Expect(scriptURL.Query().Has("ipxe_script_type")).To(BeFalse())
	})

	Context("with local auth", func() {
		BeforeEach(func() {
			_, priv, err := gencrypto.ECDSAKeyPairPEM()
			Expect(err).NotTo(HaveOccurred())
			os.Setenv("EC_PRIVATE_KEY_PEM", priv)
			ir.AuthType = auth.TypeLocal
		})

		AfterEach(func() {
			os.Unsetenv("EC_PRIVATE_KEY_PEM")
		})

		It("signs the initrd and script download URLs", func() {
			dbInfraEnv := &common.InfraEnv{
				GeneratedAt: strfmt.DateTime(time.Now()),
				InfraEnv: models.InfraEnv{
					ID:              &sId,
					CPUArchitecture: infraEnvArch,
					DownloadURL:     "https://images.example.com/images/best-image",
				},
			}
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil).AnyTimes()
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).Return(dbInfraEnv, nil).Times(2)

			kubeInfraEnv := newInfraEnvImage("myInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{
				PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
			})
			Expect(c.Create(ctx, kubeInfraEnv)).To(Succeed())

			_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
			Expect(err).ToNot(HaveOccurred())

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "myInfraEnv",
			}
			Expect(c.Get(ctx, key, kubeInfraEnv)).To(Succeed())
			initrdURLString := kubeInfraEnv.Status.BootArtifacts.InitrdURL
			initrdURL, err := url.Parse(initrdURLString)
			Expect(err).ToNot(HaveOccurred())
			Expect(initrdURL.Query().Get("api_key")).ToNot(BeEmpty())

			scriptURL, err := url.Parse(kubeInfraEnv.Status.BootArtifacts.IpxeScriptURL)
			Expect(err).ToNot(HaveOccurred())
			Expect(scriptURL.Query().Get("api_key")).ToNot(BeEmpty())

			By("initrd URL should change when infraenv ISO URL changes")
			dbInfraEnv.DownloadURL = dbInfraEnv.DownloadURL + "?api_key=asdf"
			_, err = ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
			Expect(err).ToNot(HaveOccurred())

			Expect(c.Get(ctx, key, kubeInfraEnv)).To(Succeed())
			Expect(kubeInfraEnv.Status.BootArtifacts.InitrdURL).ToNot(Equal(initrdURLString))
		})
	})

	It("create new infraEnv image - backend failure", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		expectedError := common.NewApiError(http.StatusInternalServerError, errors.New("server error"))
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
			}).Return(nil, expectedError).Times(1)

		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).ToNot(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: true, RequeueAfter: defaultRequeueAfterPerRecoverableError}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		expectedState := fmt.Sprintf("%s due to an internal error: server error", aiv1beta1.ImageStateFailedToCreate)
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.ImageCreationErrorReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionFalse))

		By("validate events URL")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).NotTo(BeEmpty())
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(HavePrefix(eventURL))
	})

	It("create new infraEnv image - cluster not retrieved from database", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		expectedError := common.NewApiError(http.StatusInternalServerError, errors.New("server error"))
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(nil, expectedError)
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef: &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: false}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		expectedState := fmt.Sprintf("%s: server error", aiv1beta1.MissingClusterDeploymentReference)
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.MissingClusterDeploymentReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionUnknown))

		By("validate events URL")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(BeEmpty())
	})

	It("create new infraEnv image - cluster not found in database", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef: &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: true}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		expectedState := fmt.Sprintf("%s: cluster does not exist: clusterDeployment, check AgentClusterInstall conditions: name %s in namespace %s",
			aiv1beta1.MissingClusterDeploymentReference, clusterDeployment.Spec.ClusterInstallRef.Name, clusterDeployment.Namespace)
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.MissingClusterDeploymentReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionUnknown))

		By("validate events URL")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(BeEmpty())
	})

	It("create new infraEnv image - while image is being created", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		expectedError := common.NewApiError(http.StatusConflict, errors.New("Another request to generate an image has been recently submitted. Please wait a few seconds and try again."))
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
			}).Return(nil, expectedError).Times(1)

		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: true, RequeueAfter: defaultRequeueAfterPerRecoverableError}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(aiv1beta1.ImageStateCreated))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.ImageCreatedReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionTrue))

		By("validate events URL")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).NotTo(BeEmpty())
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(HavePrefix(eventURL))
	})

	It("create new image - client failure and retry immediately that results HTTP 409 StatusConflict", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		expectedClientError := common.NewApiError(http.StatusBadRequest, errors.New("client error"))
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(2)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil).Times(2)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
			}).Return(nil, expectedClientError).Times(1)
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: false}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}

		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.ImageCreationErrorReason))

		// retry immediately

		expectedConflictError := common.NewApiError(http.StatusConflict, errors.New("Another request to generate an image has been recently submitted. Please wait a few seconds and try again."))
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
			}).Return(nil, expectedConflictError).Times(1)
		res, err = ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))

		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: true, RequeueAfter: defaultRequeueAfterPerRecoverableError}))
	})

	It("create new image - client failure", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		expectedError := common.NewApiError(http.StatusBadRequest, errors.New("client error"))
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
			}).Return(nil, expectedError).Times(1)
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: false}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())

		expectedState := fmt.Sprintf("%s: %s", aiv1beta1.ImageStateFailedToCreate, expectedError.Error())
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.ImageCreationErrorReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionFalse))

		By("validate events URL")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).NotTo(BeEmpty())
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(HavePrefix(eventURL))
	})

	It("create and update infraenv image type", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		backendInfraEnv.Type = common.ImageTypePtr(models.ImageTypeMinimalIso)

		mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
				Expect(params.InfraenvCreateParams.ImageType).To(Equal(models.ImageTypeMinimalIso))
			}).Return(backendInfraEnv, nil)

		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))

		key := types.NamespacedName{
			Namespace: infraEnvImage.Namespace,
			Name:      infraEnvImage.Name,
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())

		//Reconcile and make sure the image type was updated in spec
		infraEnvImage.Spec.ImageType = models.ImageTypeFullIso
		Expect(c.Update(ctx, infraEnvImage)).To(BeNil())

		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetInfraEnvHostsInternal(gomock.Any(), gomock.Any()).Return([]*common.Host{}, nil).AnyTimes()
		mockInstallerInternal.EXPECT().DeregisterInfraEnvInternal(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
				Expect(params.InfraEnvUpdateParams.ImageType).To(Equal(models.ImageTypeFullIso))
			}).Return(
			&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

		// Make sure the image type was updated in spec
		res, err = ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))

		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		Expect(infraEnvImage.Spec.ImageType).To(Equal(models.ImageTypeFullIso))
	})

	It("create new image - clusterDeployment not exists", func() {
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: false}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())

		expectedState := fmt.Sprintf(
			"%s: failed to get clusterDeployment with name clusterDeployment in namespace %s: "+
				"clusterdeployments.hive.openshift.io \"clusterDeployment\" not found",
			aiv1beta1.MissingClusterDeploymentReference, testNamespace)
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.MissingClusterDeploymentReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionUnknown))

		By("validate events URL")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(BeEmpty())
	})

	It("create image with proxy configuration and ntp sources", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace,
			aiv1beta1.InfraEnvSpec{
				Proxy:                &aiv1beta1.Proxy{HTTPProxy: "http://192.168.1.2"},
				AdditionalNTPSources: []string{"foo.com", "bar.com"},
				ClusterRef:           &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef: &corev1.LocalObjectReference{
					Name: "pull-secret",
				},
			})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
				Expect(swag.StringValue(params.InfraEnvUpdateParams.Proxy.HTTPProxy)).To(Equal("http://192.168.1.2"))
				Expect(swag.StringValue(params.InfraEnvUpdateParams.AdditionalNtpSources)).To(Equal("foo.com,bar.com"))
			}).Return(&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}}, nil).Times(1)

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: false}))
	})

	It("create image with exclusive ntpSources", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace,
			aiv1beta1.InfraEnvSpec{
				NTPSources: []string{"ntp1.example.com", "ntp2.example.com"},
				ClusterRef: &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef: &corev1.LocalObjectReference{
					Name: "pull-secret",
				},
			})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
				Expect(swag.StringValue(params.InfraEnvUpdateParams.NtpSources)).To(Equal("ntp1.example.com,ntp2.example.com"))
			}).Return(&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}}, nil).Times(1)

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: false}))
	})

	Context("update NTP sources", func() {
		var notSent *string
		DescribeTable("sends only the NTP fields that differ from the DB",
			func(dbAdditional, dbExclusive string, specAdditional, specExclusive []string, expectedAdditional, expectedExclusive *string) {
				dbInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{
					ID:                   &sId,
					AdditionalNtpSources: dbAdditional,
					NtpSources:           dbExclusive,
				}}
				mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(dbInfraEnv, nil)
				mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).DoAndReturn(
					func(ctx context.Context, params installer.UpdateInfraEnvParams, _ *string, _ *common.MirrorRegistryConfiguration) (*common.InfraEnv, error) {
						Expect(params.InfraEnvUpdateParams.AdditionalNtpSources).To(Equal(expectedAdditional))
						Expect(params.InfraEnvUpdateParams.NtpSources).To(Equal(expectedExclusive))
						return &common.InfraEnv{InfraEnv: models.InfraEnv{ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}}, nil
					})
				kubeInfraEnv := newInfraEnvImage("myInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{
					PullSecretRef:        &corev1.LocalObjectReference{Name: "pull-secret"},
					AdditionalNTPSources: specAdditional,
					NTPSources:           specExclusive,
				})
				Expect(c.Create(ctx, kubeInfraEnv)).To(Succeed())

				_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
				Expect(err).ToNot(HaveOccurred())
			},
			Entry("switch from additionalNTPSources to ntpSources", "foo.com", "", nil, []string{"bar.com"}, swag.String(""), swag.String("bar.com")),
			Entry("switch from ntpSources to additionalNTPSources", "", "bar.com", []string{"foo.com"}, nil, swag.String("foo.com"), swag.String("")),
			Entry("unchanged ntpSources", "", "bar.com", nil, []string{"bar.com"}, notSent, notSent),
		)
	})

	Context("SSH key Secret", func() {
		const sshKeySecretName = "discovery-ssh-key"
		var kubeInfraEnv *aiv1beta1.InfraEnv

		BeforeEach(func() {
			kubeInfraEnv = newInfraEnvImage("myInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{
				PullSecretRef:             &corev1.LocalObjectReference{Name: "pull-secret"},
				SSHAuthorizedKeySecretRef: &corev1.LocalObjectReference{Name: sshKeySecretName},
			})
			Expect(c.Create(ctx, kubeInfraEnv)).To(Succeed())
		})

		getSSHKeyCondition := func() *conditionsv1.Condition {
			infraEnv := &aiv1beta1.InfraEnv{}
			Expect(c.Get(ctx, client.ObjectKeyFromObject(kubeInfraEnv), infraEnv)).To(Succeed())
			return conditionsv1.FindStatusCondition(infraEnv.Status.Conditions, aiv1beta1.SSHKeySecretAvailableCondition)
		}

		getSSHKeySecret := func() *corev1.Secret {
			secret := &corev1.Secret{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: sshKeySecretName}, secret)).To(Succeed())
			return secret
		}

		expectUpdate := func(dbInfraEnv *common.InfraEnv, check func(params installer.UpdateInfraEnvParams)) {
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(dbInfraEnv, nil)
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).DoAndReturn(
				func(ctx context.Context, params installer.UpdateInfraEnvParams, _ *string, _ *common.MirrorRegistryConfiguration) (*common.InfraEnv, error) {
					check(params)
					return &common.InfraEnv{InfraEnv: models.InfraEnv{ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}}, nil
				})
		}

		It("generates a keypair when the Secret does not exist and registers the InfraEnv with its public key", func() {
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			var registeredKey string
			mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
					registeredKey = swag.StringValue(params.InfraenvCreateParams.SSHAuthorizedKey)
				}).Return(backendInfraEnv, nil)

			_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
			Expect(err).ToNot(HaveOccurred())

			Expect(registeredKey).ToNot(BeEmpty())
			Expect(registeredKey).To(Equal(string(getSSHKeySecret().Data[sshPublicKeySecretKey])))
			condition := getSSHKeyCondition()
			Expect(condition).ToNot(BeNil())
			Expect(condition.Status).To(Equal(corev1.ConditionTrue))
			Expect(condition.Reason).To(Equal(aiv1beta1.SSHKeySecretGeneratedReason))
		})

		It("updates the discovery image key when the Secret changes", func() {
			newKey, _, err := gencrypto.SSHKeyPair()
			Expect(err).ToNot(HaveOccurred())
			Expect(c.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: sshKeySecretName, Namespace: testNamespace},
				Data:       map[string][]byte{sshPublicKeySecretKey: []byte(newKey)},
			})).To(Succeed())
			expectUpdate(&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &sId, SSHAuthorizedKey: "ssh-rsa old"}}, func(params installer.UpdateInfraEnvParams) {
				Expect(swag.StringValue(params.InfraEnvUpdateParams.SSHAuthorizedKey)).To(Equal(newKey))
			})

			_, err = ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
			Expect(err).ToNot(HaveOccurred())

			condition := getSSHKeyCondition()
			Expect(condition).ToNot(BeNil())
			Expect(condition.Status).To(Equal(corev1.ConditionTrue))
			Expect(condition.Reason).To(Equal(aiv1beta1.SSHKeySecretFoundReason))
		})

		It("keeps the current key and reports an invalid Secret", func() {
			Expect(c.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: sshKeySecretName, Namespace: testNamespace},
				Data:       map[string][]byte{corev1.SSHAuthPrivateKey: []byte("private")},
			})).To(Succeed())
			expectUpdate(&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &sId, SSHAuthorizedKey: "ssh-rsa current"}}, func(params installer.UpdateInfraEnvParams) {
				Expect(params.InfraEnvUpdateParams.SSHAuthorizedKey).To(BeNil())
			})

			_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
			Expect(err).ToNot(HaveOccurred())

			condition := getSSHKeyCondition()
			Expect(condition).ToNot(BeNil())
			Expect(condition.Status).To(Equal(corev1.ConditionFalse))
			Expect(condition.Reason).To(Equal(aiv1beta1.SSHKeySecretInvalidReason))
			Expect(condition.Message).To(ContainSubstring("keeps its current SSH key"))
		})

		It("removes the condition when the Secret reference is removed", func() {
			conditionsv1.SetStatusConditionNoHeartbeat(&kubeInfraEnv.Status.Conditions, conditionsv1.Condition{
				Type:   aiv1beta1.SSHKeySecretAvailableCondition,
				Status: corev1.ConditionTrue,
				Reason: aiv1beta1.SSHKeySecretFoundReason,
			})
			Expect(c.Status().Update(ctx, kubeInfraEnv)).To(Succeed())
			kubeInfraEnv.Spec.SSHAuthorizedKeySecretRef = nil
			kubeInfraEnv.Spec.SSHAuthorizedKey = "ssh-rsa spec"
			Expect(c.Update(ctx, kubeInfraEnv)).To(Succeed())
			expectUpdate(&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &sId, SSHAuthorizedKey: "ssh-rsa old"}}, func(params installer.UpdateInfraEnvParams) {
				Expect(swag.StringValue(params.InfraEnvUpdateParams.SSHAuthorizedKey)).To(Equal("ssh-rsa spec"))
			})

			_, err := ir.Reconcile(ctx, newInfraEnvRequest(kubeInfraEnv))
			Expect(err).ToNot(HaveOccurred())

			Expect(getSSHKeyCondition()).To(BeNil())
		})
	})

	It("register new infraEnv with exclusive ntpSources", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

		mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
				Expect(swag.StringValue(params.InfraenvCreateParams.NtpSources)).To(Equal("ntp1.example.com,ntp2.example.com"))
			}).Return(backendInfraEnv, nil)

		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			NTPSources: []string{"ntp1.example.com", "ntp2.example.com"},
			ClusterRef: &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{
				Name: "pull-secret",
			},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))
	})

	It("create image with ignition config override", func() {
		ignitionConfigOverride := `{"ignition": {"version": "3.1.0"}, "storage": {"files": [{"path": "/tmp/example", "contents": {"source": "data:text/plain;base64,aGVscGltdHJhcHBlZGluYXN3YWdnZXJzcGVj"}}]}}`
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace,
			aiv1beta1.InfraEnvSpec{
				ClusterRef:             &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				IgnitionConfigOverride: ignitionConfigOverride,
				PullSecretRef: &corev1.LocalObjectReference{
					Name: "pull-secret",
				},
			})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
				Expect(params.InfraEnvUpdateParams.IgnitionConfigOverride).To(Equal(ignitionConfigOverride))
			}).Return(&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}}, nil).Times(1)

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: false}))
	})

	It("create image with an invalid ignition config override", func() {
		ignitionConfigOverride := `bad ignition config`
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace,
			aiv1beta1.InfraEnvSpec{
				ClusterRef:             &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				IgnitionConfigOverride: ignitionConfigOverride,
				PullSecretRef: &corev1.LocalObjectReference{
					Name: "pull-secret",
				},
			})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
				Expect(params.InfraEnvUpdateParams.IgnitionConfigOverride).To(Equal(ignitionConfigOverride))
			}).Return(nil, errors.Errorf("error")).Times(1)

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).ToNot(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: true, RequeueAfter: defaultRequeueAfterPerRecoverableError}))
	})

	It("failed to update infraenv with proxy", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace,
			aiv1beta1.InfraEnvSpec{
				Proxy:      &aiv1beta1.Proxy{HTTPProxy: "http://192.168.1.2"},
				ClusterRef: &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef: &corev1.LocalObjectReference{
					Name: "pull-secret",
				},
			})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).Return(nil, errors.Errorf("failure")).Times(1)

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).ToNot(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: true, RequeueAfter: defaultRequeueAfterPerRecoverableError}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.ImageCreationErrorReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionFalse))
	})

	Context("Deleting an InfraEnv", func() {
		It("with no hosts should remove finalizers and return success", func() {
			clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(string(params.InfraEnvUpdateParams.ImageType)).To(Equal(""))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
				ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
			})
			Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

			res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "infraEnvImage",
			}
			// Verify finalizer was added
			Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
			Expect(infraEnvImage.Finalizers).ToNot(BeNil())
			Expect(infraEnvImage.Finalizers[0]).To(Equal(InfraEnvFinalizerName))

			// Delete InfraEnv, finalizer still exists
			Expect(c.Delete(ctx, infraEnvImage)).To(BeNil())
			Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
			Expect(infraEnvImage.ObjectMeta.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(infraEnvImage.Finalizers).ToNot(BeNil())

			// Reconcile and verify CR is deleted
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockInstallerInternal.EXPECT().DeregisterInfraEnvInternal(gomock.Any(), gomock.Any()).Return(nil)
			res, err = ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			Expect(apierrors.IsNotFound(c.Get(ctx, key, infraEnvImage))).To(BeTrue())
		})

		It("with bound and unbound hosts should still allow InfraEnv deletion even if the Agents still exist", func() {
			clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(string(params.InfraEnvUpdateParams.ImageType)).To(Equal(""))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)
			infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
				ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
			})
			Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

			res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "infraEnvImage",
			}
			// Delete InfraEnv, finalizer still exists
			Expect(c.Delete(ctx, infraEnvImage)).To(BeNil())
			Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
			Expect(infraEnvImage.ObjectMeta.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(infraEnvImage.Finalizers).ToNot(BeNil())
			mockInstallerInternal.EXPECT().DeregisterInfraEnvInternal(gomock.Any(), gomock.Any()).Return(nil)

			// Create hosts and agents
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			hostUnboundId := strfmt.UUID(uuid.New().String())
			hostBoundId := strfmt.UUID(uuid.New().String())

			boundAgent := newAgent(hostBoundId.String(), testNamespace, aiv1beta1.AgentSpec{Approved: true, ClusterDeploymentName: &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
			boundAgent.Finalizers = []string{}
			boundAgent.Labels = map[string]string{aiv1beta1.InfraEnvNameLabel: infraEnvImage.Name}
			boundAgent.OwnerReferences = []metav1.OwnerReference{
				{
					APIVersion: infraEnvImage.APIVersion,
					Kind:       infraEnvImage.Kind,
					Name:       infraEnvImage.Name,
					UID:        infraEnvImage.UID,
				},
			}
			Expect(c.Create(ctx, boundAgent)).To(BeNil())
			unboundAgent := newAgent(hostUnboundId.String(), testNamespace, aiv1beta1.AgentSpec{Approved: true})
			unboundAgent.Finalizers = []string{}
			unboundAgent.Labels = map[string]string{aiv1beta1.InfraEnvNameLabel: infraEnvImage.Name}
			unboundAgent.OwnerReferences = []metav1.OwnerReference{
				{
					APIVersion: infraEnvImage.APIVersion,
					Kind:       infraEnvImage.Kind,
					Name:       infraEnvImage.Name,
					UID:        infraEnvImage.UID,
				},
			}
			Expect(c.Create(ctx, unboundAgent)).To(BeNil())
			_, err = ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())

			// Verify that the InfraEnv CR is deleted
			Expect(apierrors.IsNotFound(c.Get(ctx, key, infraEnvImage))).To(BeTrue())

			// Verify that the agents still exist
			Expect(apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: unboundAgent.Name, Namespace: testNamespace}, unboundAgent))).To(BeFalse())
			Expect(apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: boundAgent.Name, Namespace: testNamespace}, boundAgent))).To(BeFalse())
		})
	})

	It("InfraEnv is created when doesn't exist in DB - custom OSImageVersion, no cluster ref", func() {
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		osImageVersion := "4.13"
		infraEnvImage := newInfraEnvImage(key.Name, testNamespace, aiv1beta1.InfraEnvSpec{
			OSImageVersion: osImageVersion,
			PullSecretRef:  &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
		mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
				Expect(params.InfraenvCreateParams.OpenshiftVersion).To(Equal(osImageVersion))
			}).Return(backendInfraEnv, nil)
		mockOSImages.EXPECT().GetOsImage(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&models.OsImage{CPUArchitecture: swag.String(infraEnvArch), OpenshiftVersion: swag.String(osImageVersion)}, nil).AnyTimes()

		result, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("failed to create InfraEnv - missing OSImageVersion from AgentServiceConfig", func() {
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		osImageVersion := "4.13"
		infraEnvImage := newInfraEnvImage(key.Name, testNamespace, aiv1beta1.InfraEnvSpec{
			OSImageVersion: osImageVersion,
			PullSecretRef:  &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockOSImages.EXPECT().GetOsImage(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, gorm.ErrRecordNotFound).AnyTimes()

		result, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(ContainSubstring(aiv1beta1.ImageStateFailedToCreate))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.ImageCreationErrorReason))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionFalse))
	})

	It("InfraEnv is created when doesn't exist in DB - OSImageVersion and OsStream not specified", func() {
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		infraEnvImage := newInfraEnvImage(key.Name, testNamespace, aiv1beta1.InfraEnvSpec{
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
		mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
				Expect(params.InfraenvCreateParams.OpenshiftVersion).To(Equal(""))
				Expect(params.InfraenvCreateParams.OsStream).To(Equal(""))
			}).Return(backendInfraEnv, nil)

		result, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("InfraEnv is created when doesn't exist in DB - ClusterRef is specified", func() {
		sId = strfmt.UUID(uuid.New().String())
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID:               &sId,
			OpenshiftVersion: ocpVersion,
		}}
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		infraEnvImage := newInfraEnvImage(key.Name, testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
		mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
				Expect(params.InfraenvCreateParams.OpenshiftVersion).To(Equal(ocpVersion))
			}).Return(backendInfraEnv, nil)

		result, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("InfraEnv is created with OS stream from spec", func() {
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		infraEnvImage := newInfraEnvImage(key.Name, testNamespace, aiv1beta1.InfraEnvSpec{
			OSStream:      "rhel-10",
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
		mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
				Expect(params.InfraenvCreateParams.OsStream).To(Equal("rhel-10"))
			}).Return(backendInfraEnv, nil)

		result, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("InfraEnv is created with OS stream inherited from cluster", func() {
		sId = strfmt.UUID(uuid.New().String())
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID:               &sId,
			OpenshiftVersion: ocpVersion,
			OsStream:         "rhel-9",
		}}
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		infraEnvImage := newInfraEnvImage(key.Name, testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
		mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
				Expect(params.InfraenvCreateParams.OpenshiftVersion).To(Equal(ocpVersion))
				Expect(params.InfraenvCreateParams.OsStream).To(Equal("rhel-9"))
			}).Return(backendInfraEnv, nil)

		result, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("validates OS image version against the selected OS stream", func() {
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		osImageVersion := "4.13"
		infraEnvImage := newInfraEnvImage(key.Name, testNamespace, aiv1beta1.InfraEnvSpec{
			OSImageVersion: osImageVersion,
			OSStream:       "rhel-9",
			PullSecretRef:  &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
		mockInstallerInternal.EXPECT().RegisterInfraEnvInternal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Do(func(ctx context.Context, kubeKey *types.NamespacedName, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration, params installer.RegisterInfraEnvParams) {
				Expect(params.InfraenvCreateParams.OpenshiftVersion).To(Equal(osImageVersion))
				Expect(params.InfraenvCreateParams.OsStream).To(Equal("rhel-9"))
			}).Return(backendInfraEnv, nil)
		mockOSImages.EXPECT().GetOsImage(osImageVersion, gomock.Any(), "rhel-9", gomock.Any()).Return(&models.OsImage{
			CPUArchitecture:  swag.String(infraEnvArch),
			OpenshiftVersion: swag.String(osImageVersion),
		}, nil).Times(1)

		result, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	Context("with ipxe http route", func() {
		BeforeEach(func() {
			ir.InsecureIPXEURLs = false
		})

		AfterEach(func() {
			ir.InsecureIPXEURLs = false
		})

		It("Update infraenv status on IPXEHTTPRoute change", func() {
			clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(2)
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil).Times(2)
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(2)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(string(params.InfraEnvUpdateParams.ImageType)).To(Equal(""))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(2)
			infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
				ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
			})
			Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

			res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "infraEnvImage",
			}
			Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
			Expect(infraEnvImage.Status.BootArtifacts.KernelURL).To(ContainSubstring("https://"))
			Expect(infraEnvImage.Status.ISODownloadURL).To(ContainSubstring("https://"))

			ir.InsecureIPXEURLs = true
			res, err = ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))
			Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
			Expect(infraEnvImage.Status.BootArtifacts.KernelURL).To(ContainSubstring("http://"))
			Expect(infraEnvImage.Status.BootArtifacts.InitrdURL).To(ContainSubstring("http://"))
			Expect(infraEnvImage.Status.BootArtifacts.RootfsURL).To(ContainSubstring("http://"))
			Expect(infraEnvImage.Status.BootArtifacts.IpxeScriptURL).To(ContainSubstring("http://"))
			Expect(infraEnvImage.Status.ISODownloadURL).To(ContainSubstring("https://"))
		})
	})

	Context("CreateInfraEnvParams", func() {
		var (
			clusterName      = "test-cluster"
			pullSecretName   = "pull-secret"
			pullSecretString = "pull-secret-string"
			cpuArch          = "x86_64"
			openshiftVersion = "4.10.0-rc1"
			osStream         = "rhel-10"
			imageType        = "full-iso"
		)
		It("create new param - success", func() {
			cluster := &common.Cluster{Cluster: models.Cluster{ID: &sId, CPUArchitecture: cpuArch, OpenshiftVersion: openshiftVersion, OsStream: osStream}}

			infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
				ClusterRef:    &aiv1beta1.ClusterReference{Name: clusterName, Namespace: testNamespace},
				PullSecretRef: &corev1.LocalObjectReference{Name: pullSecretName},
				KernelArguments: []aiv1beta1.KernelArgument{
					{
						Operation: "append",
						Value:     "p1",
					},
					{
						Operation: "append",
						Value:     "p2",
					},
				},
				AdditionalTrustBundle: "AdditionalTrustBundle",
			})
			params := CreateInfraEnvParams(infraEnvImage, models.ImageType(imageType), pullSecretString, cluster.ID, cluster.OpenshiftVersion, cluster.OsStream)

			Expect(params).ToNot(BeNil())
			Expect(params.InfraenvCreateParams.ClusterID).To(Equal(cluster.ID))
			Expect(params.InfraenvCreateParams.PullSecret).To(Equal(&pullSecretString))
			Expect(params.InfraenvCreateParams.OpenshiftVersion).To(Equal(cluster.OpenshiftVersion))
			Expect(params.InfraenvCreateParams.OsStream).To(Equal(osStream))
			Expect(params.InfraenvCreateParams.CPUArchitecture).To(Equal(infraEnvImage.Spec.CpuArchitecture))
			Expect(params.InfraenvCreateParams.IgnitionConfigOverride).To(Equal(infraEnvImage.Spec.IgnitionConfigOverride))
			Expect(params.InfraenvCreateParams.SSHAuthorizedKey).To(Equal(&infraEnvImage.Spec.SSHAuthorizedKey))
			Expect(params.InfraenvCreateParams.KernelArguments).To(Equal(internalKernelArgs(infraEnvImage.Spec.KernelArguments)))
			Expect(params.InfraenvCreateParams.AdditionalTrustBundle).To(Equal("AdditionalTrustBundle"))
		})
	})

	Context("nmstate config", func() {

		var (
			NMStateLabelName        = "someName"
			NMStateLabelValue       = "someValue"
			nicPrimary              = "eth0"
			nicSecondary            = "eth1"
			macPrimary              = "09:23:0f:d8:92:AA"
			macSecondary            = "09:23:0f:d8:92:AB"
			ip4Primary              = "192.168.126.30"
			ip4Secondary            = "192.168.140.30"
			dnsGW                   = "192.168.126.1"
			hostStaticNetworkConfig *models.HostStaticNetworkConfig
		)
		BeforeEach(func() {
			hostStaticNetworkConfig = common.FormatStaticConfigHostYAML(
				nicPrimary, nicSecondary, ip4Primary, ip4Secondary, dnsGW,
				models.MacInterfaceMap{
					&models.MacInterfaceMapItems0{MacAddress: macPrimary, LogicalNicName: nicPrimary},
					&models.MacInterfaceMapItems0{MacAddress: macSecondary, LogicalNicName: nicSecondary},
				})
		})

		It("create new infraEnv image with nmstate config - success", func() {
			backendInfraEnvForTest := *backendInfraEnv
			backendInfraEnvForTest.Type = common.ImageTypePtr(models.ImageTypeMinimalIso)

			nmstateConfig := newNMStateConfig("NMStateConfig", testNamespace, NMStateLabelName, NMStateLabelValue,
				aiv1beta1.NMStateConfigSpec{
					Interfaces: []*aiv1beta1.Interface{
						{Name: nicPrimary, MacAddress: macPrimary},
						{Name: nicSecondary, MacAddress: macSecondary},
					},
					NetConfig: aiv1beta1.NetConfig{Raw: []byte(hostStaticNetworkConfig.NetworkYaml)},
				})
			Expect(c.Create(ctx, nmstateConfig)).To(BeNil())
			crossNamespaceNMStateConfig := newNMStateConfig("cross-namespace-NMStateConfig", "another-namespace", NMStateLabelName, NMStateLabelValue,
				aiv1beta1.NMStateConfigSpec{
					Interfaces: []*aiv1beta1.Interface{{Name: "eth2", MacAddress: "09:23:0f:d8:92:AC"}},
					NetConfig:  aiv1beta1.NetConfig{Raw: []byte("cross-namespace-config")},
				})
			Expect(c.Create(ctx, crossNamespaceNMStateConfig)).To(BeNil())
			clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(&backendInfraEnvForTest, nil)
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(string(params.InfraEnvUpdateParams.ImageType)).To(Equal(""))
					Expect(params.InfraEnvUpdateParams.StaticNetworkConfig).To(ConsistOf(
						hostStaticNetworkConfig,
						&models.HostStaticNetworkConfig{
							MacInterfaceMap: models.MacInterfaceMap{
								&models.MacInterfaceMapItems0{MacAddress: "09:23:0f:d8:92:AC", LogicalNicName: "eth2"},
							},
							NetworkYaml: "cross-namespace-config\n",
						},
					))
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}}, nil).Times(1)

			infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
				NMStateConfigLabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{NMStateLabelName: NMStateLabelValue}},
				ClusterRef:                 &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef:              &corev1.LocalObjectReference{Name: "pull-secret"},
			})
			Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
			res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "infraEnvImage",
			}
			Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
			Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.InfraEnvAvailableReason))
			Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionTrue))

			// Remove the NMStateConfig selector from InfraEnv and reconcile again;
			// the StaticNetworkConfig should then be empty.
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(&backendInfraEnvForTest, nil)
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(string(params.InfraEnvUpdateParams.ImageType)).To(Equal(""))
					Expect(params.InfraEnvUpdateParams.StaticNetworkConfig).To(BeEmpty())
				}).Return(
				&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}}, nil).Times(1)

			infraEnvImage.Spec.NMStateConfigLabelSelector = metav1.LabelSelector{}
			Expect(c.Update(ctx, infraEnvImage)).To(BeNil())
			res, err = ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{}))

			Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
			Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(HavePrefix(aiv1beta1.InfraEnvAvailableMessage))
			Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.InfraEnvAvailableReason))
			Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionTrue))
		})

		It("enqueues matching InfraEnvs across namespaces using the full label selector", func() {
			nmstateConfig := newNMStateConfig("nmstate", testNamespace, NMStateLabelName, NMStateLabelValue, aiv1beta1.NMStateConfigSpec{})
			nmstateConfig.Labels["role"] = "worker"

			matchingInfraEnv := newInfraEnvImage("matching", testNamespace, aiv1beta1.InfraEnvSpec{
				NMStateConfigLabelSelector: metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{{
						Key:      "role",
						Operator: metav1.LabelSelectorOpIn,
						Values:   []string{"worker"},
					}},
				},
			})
			unmatchedInfraEnv := newInfraEnvImage("unmatched", testNamespace, aiv1beta1.InfraEnvSpec{
				NMStateConfigLabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{
					NMStateLabelName: NMStateLabelValue,
					"role":           "control-plane",
				}},
			})
			crossNamespaceInfraEnv := newInfraEnvImage("cross-namespace", "another-namespace", aiv1beta1.InfraEnvSpec{
				NMStateConfigLabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{
					NMStateLabelName: NMStateLabelValue,
					"role":           "worker",
				}},
			})
			for _, infraEnv := range []*aiv1beta1.InfraEnv{matchingInfraEnv, unmatchedInfraEnv, crossNamespaceInfraEnv} {
				Expect(c.Create(ctx, infraEnv)).To(Succeed())
			}

			requests := ir.mapNMStateConfigToInfraEnv(ctx, nmstateConfig)
			Expect(requests).To(ConsistOf(
				reconcile.Request{NamespacedName: types.NamespacedName{
					Namespace: testNamespace,
					Name:      matchingInfraEnv.Name,
				}},
				reconcile.Request{NamespacedName: types.NamespacedName{
					Namespace: "another-namespace",
					Name:      crossNamespaceInfraEnv.Name,
				}},
			))
		})

		It("create new infraEnv image with an invalid nmstate config - fail", func() {
			hostStaticNetworkConfig.NetworkYaml = "interfaces:\n    - foo: badConfig"
			nmstateConfig := newNMStateConfig("NMStateConfig", testNamespace, NMStateLabelName, NMStateLabelValue,
				aiv1beta1.NMStateConfigSpec{
					Interfaces: []*aiv1beta1.Interface{
						{Name: nicPrimary, MacAddress: macPrimary},
						{Name: nicSecondary, MacAddress: macSecondary},
					},
					NetConfig: aiv1beta1.NetConfig{Raw: []byte(hostStaticNetworkConfig.NetworkYaml)},
				})
			Expect(c.Create(ctx, nmstateConfig)).To(BeNil())
			clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
			expectedError := common.NewApiError(http.StatusBadRequest, errors.New("internal error"))
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
			mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
				Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
					Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
					Expect(string(params.InfraEnvUpdateParams.ImageType)).To(Equal(""))
				}).Return(nil, expectedError).Times(1)

			infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
				NMStateConfigLabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{NMStateLabelName: NMStateLabelValue}},
				ClusterRef:                 &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef:              &corev1.LocalObjectReference{Name: "pull-secret"},
			})
			Expect(c.Create(ctx, infraEnvImage)).To(BeNil())
			res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
			Expect(err).To(BeNil())
			Expect(res).To(Equal(ctrl.Result{Requeue: false, RequeueAfter: 0}))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "infraEnvImage",
			}
			Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())
			expectedState := fmt.Sprintf("%s: internal error", aiv1beta1.ImageStateFailedToCreate)
			Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Message).To(Equal(expectedState))
			Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.ImageCreationErrorReason))
			Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionFalse))
		})
	})
})

var _ = Describe("infraEnv reconcile with image service disabled", func() {
	var (
		c                     client.Client
		ir                    *InfraEnvReconciler
		mockCtrl              *gomock.Controller
		mockInstallerInternal *bminventory.MockInstallerInternals
		mockOSImages          *versions.MockOSImages
		ctx                   = context.Background()
		sId                   strfmt.UUID
		backEndCluster        = &common.Cluster{Cluster: models.Cluster{ID: &sId}}
		backendInfraEnv       = &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId}}
		downloadURL           = "https://downloadurl"
		eventURL              string
		infraEnvArch          = "x86_64"
		ocpVersion            = "4.10"
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).
			WithStatusSubresource(&aiv1beta1.InfraEnv{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		mockOSImages = versions.NewMockOSImages(mockCtrl)
		sId = strfmt.UUID(uuid.New().String())
		ir = &InfraEnvReconciler{
			Client:              c,
			Config:              InfraEnvConfig{ImageType: models.ImageTypeMinimalIso},
			Log:                 common.GetTestLog(),
			Installer:           mockInstallerInternal,
			APIReader:           c,
			ServiceBaseURL:      "https://www.acme.com",
			ImageServiceBaseURL: "https://images.example.com",
			OsImages:            mockOSImages,
			PullSecretHandler:   NewPullSecretHandler(c, c, mockInstallerInternal),
			AuthType:            auth.TypeNone,
			ImageServiceEnabled: false,
		}
		pullSecret := getDefaultTestPullSecret("pull-secret", testNamespace)
		eventURL = fmt.Sprintf("%s/api/assisted-install/v2/events?infra_env_id=%s", ir.ServiceBaseURL, sId)
		Expect(c.Create(ctx, pullSecret)).To(BeNil())
		mockOSImages.EXPECT().GetOpenshiftVersions().Return([]string{"4.8"}).AnyTimes()
		mockOSImages.EXPECT().GetOsImageOrLatest(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&models.OsImage{CPUArchitecture: swag.String(infraEnvArch), OpenshiftVersion: swag.String(ocpVersion)}, nil).AnyTimes()
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("create new infraEnv - no URLs generated", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
			}).Return(
			&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			ClusterRef:    &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())

		// Verify that no boot artifact URLs are set when image service is disabled
		Expect(infraEnvImage.Status.BootArtifacts.KernelURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.RootfsURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.InitrdURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.IpxeScriptURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.DiscoveryIgnitionURL).To(BeEmpty())

		// Verify that ISO download URL is not set when image service is disabled
		Expect(infraEnvImage.Status.ISODownloadURL).To(BeEmpty())

		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition)).NotTo(BeNil())

		By("validate events URL is still populated")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).NotTo(BeEmpty())
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(HavePrefix(eventURL))
	})

	It("create new infraEnv without cluster ref - no URLs generated", func() {
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace, aiv1beta1.InfraEnvSpec{
			PullSecretRef: &corev1.LocalObjectReference{Name: "pull-secret"},
		})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
			}).Return(
			&common.InfraEnv{InfraEnv: models.InfraEnv{ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())

		// Verify that no boot artifact URLs are set when image service is disabled
		Expect(infraEnvImage.Status.BootArtifacts.KernelURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.RootfsURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.InitrdURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.IpxeScriptURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.DiscoveryIgnitionURL).To(BeEmpty())

		// Verify that ISO download URL is not set when image service is disabled
		Expect(infraEnvImage.Status.ISODownloadURL).To(BeEmpty())

		// Verify condition is still set to success
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Reason).To(Equal(aiv1beta1.InfraEnvAvailableReason))

		By("validate events URL is still populated")
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).NotTo(BeEmpty())
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).To(HavePrefix(eventURL))
	})

	It("create new infraEnv with proxy and NTP sources - no URLs generated", func() {
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		infraEnvImage := newInfraEnvImage("infraEnvImage", testNamespace,
			aiv1beta1.InfraEnvSpec{
				Proxy:                &aiv1beta1.Proxy{HTTPProxy: "http://192.168.1.2"},
				AdditionalNTPSources: []string{"foo.com", "bar.com"},
				ClusterRef:           &aiv1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
				PullSecretRef: &corev1.LocalObjectReference{
					Name: "pull-secret",
				},
			})
		Expect(c.Create(ctx, infraEnvImage)).To(BeNil())

		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(gomock.Any()).Return(backendInfraEnv, nil)
		mockInstallerInternal.EXPECT().ValidatePullSecret(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockInstallerInternal.EXPECT().UpdateInfraEnvInternal(gomock.Any(), gomock.Any(), nil, nil).
			Do(func(ctx context.Context, params installer.UpdateInfraEnvParams, internalIgnitionConfig *string, mirrorRegistryConfiguration *common.MirrorRegistryConfiguration) {
				Expect(params.InfraEnvID).To(Equal(*backendInfraEnv.ID))
				Expect(swag.StringValue(params.InfraEnvUpdateParams.Proxy.HTTPProxy)).To(Equal("http://192.168.1.2"))
				Expect(swag.StringValue(params.InfraEnvUpdateParams.AdditionalNtpSources)).To(Equal("foo.com,bar.com"))
			}).Return(&common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: sId, ID: &sId, DownloadURL: downloadURL, CPUArchitecture: infraEnvArch}, GeneratedAt: strfmt.DateTime(time.Now())}, nil).Times(1)

		res, err := ir.Reconcile(ctx, newInfraEnvRequest(infraEnvImage))
		Expect(err).To(BeNil())
		Expect(res).To(Equal(ctrl.Result{Requeue: false}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvImage",
		}
		Expect(c.Get(ctx, key, infraEnvImage)).To(BeNil())

		Expect(conditionsv1.FindStatusCondition(infraEnvImage.Status.Conditions, aiv1beta1.ImageCreatedCondition).Status).To(Equal(corev1.ConditionTrue))

		// Verify that no boot artifact URLs are set when image service is disabled
		Expect(infraEnvImage.Status.BootArtifacts.KernelURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.RootfsURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.InitrdURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.IpxeScriptURL).To(BeEmpty())
		Expect(infraEnvImage.Status.BootArtifacts.DiscoveryIgnitionURL).To(BeEmpty())

		// Verify that ISO download URL is not set when image service is disabled
		Expect(infraEnvImage.Status.ISODownloadURL).To(BeEmpty())

		// Verify that eventsURL is generated
		Expect(infraEnvImage.Status.InfraEnvDebugInfo.EventsURL).NotTo(BeEmpty())
	})
})
