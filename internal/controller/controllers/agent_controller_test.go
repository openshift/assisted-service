package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	authzv1 "github.com/openshift/api/authorization/v1"
	configv1 "github.com/openshift/api/config/v1"
	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	common_api "github.com/openshift/assisted-service/api/common"
	hiveext "github.com/openshift/assisted-service/api/hiveextension/v1beta1"
	"github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/gencrypto"
	"github.com/openshift/assisted-service/internal/installcfg"
	"github.com/openshift/assisted-service/internal/spoke_k8s_client"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/auth"
	"github.com/openshift/assisted-service/restapi/operations/installer"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/pkg/errors"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
	appsv1 "k8s.io/api/apps/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newHostRequest(host *v1beta1.Agent) ctrl.Request {
	namespacedName := types.NamespacedName{
		Namespace: host.ObjectMeta.Namespace,
		Name:      host.ObjectMeta.Name,
	}
	return ctrl.Request{NamespacedName: namespacedName}
}

func newAgent(name, namespace string, spec v1beta1.AgentSpec) *v1beta1.Agent {
	return &v1beta1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			Finalizers: []string{AgentFinalizerName}, // adding finalizer to avoid reconciling twice in the unit tests
		},
		Spec: spec,
	}
}

func allowGetInfraEnvInternal(mock *bminventory.MockInstallerInternals, infraEnvID strfmt.UUID, infraEnvName string) {
	ie := &common.InfraEnv{
		InfraEnv: models.InfraEnv{
			Name: &infraEnvName,
			ID:   &infraEnvID,
		},
	}

	mock.EXPECT().GetInfraEnvInternal(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, params installer.GetInfraEnvParams) (*common.InfraEnv, error) {
			Expect(params.InfraEnvID).To(Equal(infraEnvID))
			return ie, nil
		},
	).AnyTimes()
}

var _ = Describe("agent reconcile", func() {
	var (
		c                               client.Client
		hr                              *AgentReconciler
		ctx                             = context.Background()
		mockCtrl                        *gomock.Controller
		mockInstallerInternal           *bminventory.MockInstallerInternals
		sId                             strfmt.UUID
		backEndCluster                  *common.Cluster
		ignitionEndpointTokenSecretName = "ignition-endpoint-secret"
		mockClientFactory               *spoke_k8s_client.MockSpokeK8sClientFactory
		agentImage                      = "registry.example.com/assisted-installer/agent:latest"
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).
			WithStatusSubresource(&v1beta1.Agent{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		mockClientFactory = spoke_k8s_client.NewMockSpokeK8sClientFactory(mockCtrl)

		hr = &AgentReconciler{
			Client:                c,
			ImageServiceEnabled:   true,
			EnableMetal3:          true,
			APIReader:             c,
			Scheme:                scheme.Scheme,
			Log:                   common.GetTestLog(),
			Installer:             mockInstallerInternal,
			SpokeK8sClientFactory: mockClientFactory,
			AgentContainerImage:   agentImage,
		}
		sId = strfmt.UUID(uuid.New().String())
		backEndCluster = &common.Cluster{Cluster: models.Cluster{ID: &sId}}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("none existing agent", func() {
		host := newAgent("host", testNamespace, v1beta1.AgentSpec{})
		Expect(c.Create(ctx, host)).To(BeNil())

		noneExistingHost := newAgent("host2", testNamespace, v1beta1.AgentSpec{})

		result, err := hr.Reconcile(ctx, newHostRequest(noneExistingHost))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("no other updates after finalizer was added", func() {
		host := newAgent("host", testNamespace, v1beta1.AgentSpec{})
		host.ObjectMeta.Finalizers = nil
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{Requeue: true}))

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "host",
		}
		Expect(c.Get(ctx, key, host)).To(BeNil())
		Expect(len(host.Status.Conditions)).To(Equal(0))
	})

	It("cluster deployment not set", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())

		host := newAgent("host", testNamespace, v1beta1.AgentSpec{})
		Expect(c.Create(ctx, host)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(&common.Host{Host: models.Host{ID: &hostId, InfraEnvID: infraEnvId}}, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "host",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.GetLabels()[BaseLabelPrefix+"clusterdeployment-namespace"]).To(Equal(""))
	})

	It("cluster deployment not found", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())

		host := newAgent("host", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		Expect(c.Create(ctx, host)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(&common.Host{Host: models.Host{ID: &hostId, InfraEnvID: infraEnvId}}, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "host",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.BackendErrorReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionFalse))
		Expect(agent.GetLabels()[BaseLabelPrefix+"clusterdeployment-namespace"]).To(Equal(""))
	})

	It("cluster not found in database", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())

		host := newAgent("host", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		Expect(c.Create(ctx, host)).To(BeNil())
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(&common.Host{Host: models.Host{ID: &hostId, InfraEnvID: infraEnvId}}, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "host",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		expectedState := fmt.Sprintf("%s %s", v1beta1.BackendErrorMsg, gorm.ErrRecordNotFound)
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.BackendErrorReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionFalse))
	})

	It("error getting cluster from database", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())

		host := newAgent("host", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		Expect(c.Create(ctx, host)).To(BeNil())
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		errString := "Error getting Cluster"
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(&common.Host{Host: models.Host{ID: &hostId, InfraEnvID: infraEnvId}}, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(nil, common.NewApiError(http.StatusInternalServerError,
			errors.New(errString))).Times(1)

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "host",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		expectedState := fmt.Sprintf("%s %s", v1beta1.BackendErrorMsg, errString)
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.BackendErrorReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionFalse))
	})

	It("Agent ValidationInfo update", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())

		validationInfoKey := "some-check"
		var validationInfoId = "checking1"

		validationInfo := common_api.ValidationsStatus{
			validationInfoKey: common_api.ValidationResults{
				{
					ID:      validationInfoId,
					Status:  "success",
					Message: "check1 is okay",
				},
			},
		}
		var bytesValidationInfo []byte
		var err error
		bytesValidationInfo, err = json.Marshal(validationInfo)
		Expect(err).To(BeNil())
		stringifiedValidationInfo := string(bytesValidationInfo)

		commonHost := &common.Host{
			Host: models.Host{
				ID:              &hostId,
				ClusterID:       &sId,
				Inventory:       common.GenerateTestDefaultInventory(),
				Status:          swag.String(models.HostStatusKnown),
				StatusInfo:      swag.String("Some status info"),
				InfraEnvID:      infraEnvId,
				ValidationsInfo: stringifiedValidationInfo,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}

		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		Expect(c.Create(ctx, host)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		Expect(agent.Status.ValidationsInfo[validationInfoKey]).ToNot(BeNil())
		Expect(len(agent.Status.ValidationsInfo[validationInfoKey])).To(Equal(1))
		Expect(agent.Status.ValidationsInfo[validationInfoKey][0].ID).To(Equal(validationInfoId))
	})

	It("Agent update", func() {
		mockClient := NewMockK8sClient(mockCtrl)
		mockSubResourceWriter := NewMockSubResourceWriter(mockCtrl)
		hr.Client = mockClient
		newHostName := "hostname123"
		newRole := "worker"
		newInstallDiskPath := "/dev/disk/by-id/test-disk-id-2"
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		beforeUpdateHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				Inventory:  common.GenerateTestInventoryWithExtraDisks(),
				Status:     swag.String(models.HostStatusInsufficient),
				StatusInfo: swag.String("I am insufficient"),
				InfraEnvID: infraEnvId,
			},
		}
		afterUpdateHost := &common.Host{
			Host: models.Host{
				ID:                 &hostId,
				ClusterID:          &sId,
				Inventory:          common.GenerateTestInventoryWithExtraDisks(),
				Status:             swag.String(models.HostStatusKnown),
				StatusInfo:         swag.String("I am known"),
				InfraEnvID:         infraEnvId,
				InstallationDiskID: newInstallDiskPath,
				RequestedHostname:  newHostName,
				Role:               models.HostRole(newRole),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&beforeUpdateHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.Hostname = newHostName
		host.Spec.Role = models.HostRole(newRole)
		host.Spec.InstallationDiskID = newInstallDiskPath
		if host.GetLabels() == nil {
			host.ObjectMeta.Labels = make(map[string]string)
		}
		host.ObjectMeta.Labels[v1beta1.InfraEnvNameLabel] = "infraEnvName"
		infraEnv := &v1beta1.InfraEnv{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "infraEnvName",
				Namespace: testNamespace,
			},
		}
		Expect(c.Create(ctx, infraEnv)).To(BeNil())
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		getHostBeforeUpdate := mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(beforeUpdateHost, nil).Times(1)
		getHostAfterUpdate := mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(afterUpdateHost, nil).AnyTimes()
		gomock.InOrder(getHostBeforeUpdate, getHostAfterUpdate)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).AnyTimes()
		mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).
			Do(func(ctx context.Context, param installer.V2UpdateHostParams, interactive bminventory.Interactivity) {
				Expect(swag.StringValue(param.HostUpdateParams.HostName)).To(Equal(newHostName))
				Expect(param.HostID).To(Equal(hostId))
				Expect(param.InfraEnvID).To(Equal(infraEnvId))
				Expect(param.HostUpdateParams.HostRole).To(Equal(&newRole))
			}).Return(afterUpdateHost, nil).Times(1)
		Expect(c.Create(ctx, host)).To(BeNil())
		mockClient.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(types.NamespacedName{}), gomock.AssignableToTypeOf(&v1beta1.Agent{})).DoAndReturn(
			func(ctx context.Context, name types.NamespacedName, agent *v1beta1.Agent, opts ...client.GetOption) error {
				return c.Get(ctx, name, agent, opts...)
			},
		).AnyTimes()
		mockClient.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(types.NamespacedName{}), gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).DoAndReturn(
			func(ctx context.Context, name types.NamespacedName, cd *hivev1.ClusterDeployment, opts ...client.GetOption) error {
				return c.Get(ctx, name, cd, opts...)
			},
		).AnyTimes()
		mockClient.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(types.NamespacedName{}), gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).DoAndReturn(
			func(ctx context.Context, name types.NamespacedName, infraEnv *v1beta1.InfraEnv, opts ...client.GetOption) error {
				return c.Get(ctx, name, infraEnv, opts...)
			},
		).AnyTimes()
		mockClient.EXPECT().Update(gomock.Any(), gomock.AssignableToTypeOf(&v1beta1.Agent{})).DoAndReturn(
			func(ctx context.Context, agent *v1beta1.Agent, opts ...client.UpdateOption) error {
				return c.Update(ctx, agent)
			},
		).AnyTimes()
		mockClient.EXPECT().Status().Return(mockSubResourceWriter).AnyTimes()
		mockSubResourceWriter.EXPECT().Patch(gomock.Any(), gomock.AssignableToTypeOf(&v1beta1.Agent{}), gomock.Any()).DoAndReturn(
			func(ctx context.Context, agent *v1beta1.Agent, patch client.Patch, opts ...client.PatchOptions) error {
				return c.Status().Patch(ctx, agent, patch)
			},
		).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		// We test 4 times to verify that agent is only updated twice
		// This happens because the agent labels are updated then the agent is requeried
		// This process overwrites changes to the status because status is only updateable with the status client
		for i := 0; i != 4; i++ {
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			agent := &v1beta1.Agent{}

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      hostId.String(),
			}
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
			Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
			Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
			Expect(agent.Status.DebugInfo.State).To(Equal(models.HostStatusKnown))
			Expect(agent.Status.DebugInfo.StateInfo).To(Equal("I am known"))
			Expect(agent.GetLabels()[BaseLabelPrefix+"clusterdeployment-namespace"]).To(Equal("test-namespace"))
			Expect(agent.Status.InstallationDiskID).To(Equal(newInstallDiskPath))
			Expect(agent.Spec.InstallationDiskID).To(Equal(newInstallDiskPath))
		}
	})

	It("Ignition endpoint is parsed correctly", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
				InfraEnvID: infraEnvId,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}

		host := newAgent("host", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		ignitionEndpointTokenSecret := newSecret(ignitionEndpointTokenSecretName, host.Namespace, map[string][]byte{
			common.IgnitionTokenKeyInSecret: []byte("token"),
		})
		Expect(c.Create(ctx, ignitionEndpointTokenSecret)).To(BeNil())
		host.Spec.IgnitionEndpointTokenReference = &v1beta1.IgnitionEndpointTokenReference{
			Namespace: host.Namespace,
			Name:      ignitionEndpointTokenSecret.Name,
		}
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Return(commonHost, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "host",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
	})

	Context("node labels", func() {
		var (
			hostId, infraEnvId strfmt.UUID
			commonHost         *common.Host
			host               *v1beta1.Agent
			clusterDeployment  *hivev1.ClusterDeployment
		)
		BeforeEach(func() {
			hostId = strfmt.UUID(uuid.New().String())
			infraEnvId = strfmt.UUID(uuid.New().String())
			commonHost = &common.Host{
				Host: models.Host{
					ID:         &hostId,
					ClusterID:  &sId,
					Inventory:  common.GenerateTestDefaultInventory(),
					Status:     swag.String(models.HostStatusKnown),
					StatusInfo: swag.String("Some status info"),
					InfraEnvID: infraEnvId,
				},
			}
			backEndCluster = &common.Cluster{Cluster: models.Cluster{
				ID: &sId,
				Hosts: []*models.Host{
					&commonHost.Host,
				}}}

			host = newAgent("host", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
			host.Spec.NodeLabels = map[string]string{
				"first-label":  "",
				"second-label": "second-value",
			}
			clusterDeployment = newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

			mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)

		})
		marshalLabels := func(m map[string]string) string {
			b, err := json.Marshal(&m)
			Expect(err).ToNot(HaveOccurred())
			return string(b)
		}
		It("pass node labels to inventory", func() {
			mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Do(
				func(ctx context.Context, param installer.V2UpdateHostParams, interactive bminventory.Interactivity) {
					Expect(param.HostUpdateParams.NodeLabels).To(HaveLen(2))
					Expect(param.HostUpdateParams.NodeLabels).To(ConsistOf(
						&models.NodeLabelParams{
							Key:   swag.String("first-label"),
							Value: swag.String(""),
						},
						&models.NodeLabelParams{
							Key:   swag.String("second-label"),
							Value: swag.String("second-value"),
						}))
				}).Return(commonHost, nil).Times(1)
			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
			Expect(c.Create(ctx, host)).To(BeNil())
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
		})
		It("do not pass node labels to inventory if already present", func() {
			commonHost.NodeLabels = marshalLabels(map[string]string{
				"first-label":  "",
				"second-label": "second-value",
			})
			backEndCluster = &common.Cluster{Cluster: models.Cluster{
				ID: &sId,
				Hosts: []*models.Host{
					&commonHost.Host,
				}}}

			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
			Expect(c.Create(ctx, host)).To(BeNil())
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
		})
		Context("Day2 node labels", func() {

			BeforeEach(func() {
				labels := host.GetLabels()
				if labels == nil {
					labels = make(map[string]string)
				}
				labels[AGENT_BMH_LABEL] = "my-bmh"
				host.SetLabels(labels)
				bmh := newBMH("my-bmh", &bmh_v1alpha1.BareMetalHostSpec{})
				Expect(c.Create(ctx, bmh)).ToNot(HaveOccurred())
				aci := newAgentClusterInstall("test-cluster-aci", testNamespace, getDefaultAgentClusterInstallSpec("clusterDeployment-test"), clusterDeployment)
				Expect(c.Create(ctx, aci)).To(BeNil())
			})
			createKubeconfigSecret := func(clusterDeploymentName string) {
				secretName := fmt.Sprintf(adminKubeConfigStringTemplate, clusterDeploymentName)
				adminKubeconfigSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      secretName,
						Namespace: testNamespace,
					},
					Data: map[string][]byte{
						"kubeconfig": []byte("somekubeconfig"),
					},
				}
				Expect(c.Create(ctx, adminKubeconfigSecret)).To(Succeed())
			}
			expectMachineForBMH := func(mockClient *spoke_k8s_client.MockSpokeK8sClient) {
				mockClient.EXPECT().List(gomock.Any(), gomock.AssignableToTypeOf(&machinev1beta1.MachineList{}), gomock.Any()).DoAndReturn(
					func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
						list.(*machinev1beta1.MachineList).Items = []machinev1beta1.Machine{{
							ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
								BMH_ANNOTATION: fmt.Sprintf("%s/%s", OPENSHIFT_MACHINE_API_NAMESPACE, "my-bmh"),
							}},
						}}
						return nil
					})
			}

			It("day2 - no node found", func() {
				commonHost.NodeLabels = marshalLabels(map[string]string{
					"first-label":  "",
					"second-label": "second-value",
				})
				commonHost.Kind = swag.String(models.HostKindAddToExistingClusterHost)
				commonHost.Progress = &models.HostProgressInfo{
					CurrentStage: models.HostStageConfiguring,
				}
				backEndCluster = &common.Cluster{Cluster: models.Cluster{
					ID:     &sId,
					Status: swag.String(models.ClusterStatusAddingHosts),
					Hosts: []*models.Host{
						&commonHost.Host,
					}}}
				allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
				Expect(c.Create(ctx, host)).To(BeNil())
				createKubeconfigSecret(clusterDeployment.Name)
				mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
				mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(nil, k8serrors.NewNotFound(schema.GroupResource{Group: "v1", Resource: "Node"}, commonHost.RequestedHostname)).Times(1)

				result, err := hr.Reconcile(ctx, newHostRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			})
			It("day2 - node not ready", func() {
				commonHost.NodeLabels = marshalLabels(map[string]string{
					"first-label":  "",
					"second-label": "second-value",
				})
				commonHost.Kind = swag.String(models.HostKindAddToExistingClusterHost)
				commonHost.Progress = &models.HostProgressInfo{
					CurrentStage: models.HostStageConfiguring,
				}
				backEndCluster = &common.Cluster{Cluster: models.Cluster{
					ID:     &sId,
					Status: swag.String(models.ClusterStatusAddingHosts),
					Hosts: []*models.Host{
						&commonHost.Host,
					}}}
				allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
				host.Status.DebugInfo.State = models.HostStatusInstallingInProgress
				host.Status.Progress = v1beta1.HostProgressInfo{
					CurrentStage: models.HostStageConfiguring,
				}
				Expect(c.Create(ctx, host)).To(BeNil())
				createKubeconfigSecret(clusterDeployment.Name)
				mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
				node := &corev1.Node{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-name",
						Namespace: testNamespace,
					},
					Status: corev1.NodeStatus{
						Capacity:    nil,
						Allocatable: nil,
						Phase:       "",
						Conditions: []corev1.NodeCondition{
							{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionFalse,
							},
						},
					},
				}
				mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(node, nil).AnyTimes()
				mockInstallerInternal.EXPECT().V2UpdateHostInstallProgressInternal(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				result, err := hr.Reconcile(ctx, newHostRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			})
			It("day2 - node ready", func() {
				commonHost.NodeLabels = marshalLabels(map[string]string{
					"first-label":  "",
					"second-label": "second-value",
				})
				commonHost.Kind = swag.String(models.HostKindAddToExistingClusterHost)
				commonHost.Progress = &models.HostProgressInfo{
					CurrentStage: models.HostStageJoined,
				}
				backEndCluster = &common.Cluster{Cluster: models.Cluster{
					ID:     &sId,
					Status: swag.String(models.ClusterStatusAddingHosts),
					Hosts: []*models.Host{
						&commonHost.Host,
					}}}
				allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
				host.Status.DebugInfo.State = models.HostStatusInstallingInProgress
				host.Status.Progress = v1beta1.HostProgressInfo{
					CurrentStage: models.HostStageJoined,
				}
				Expect(c.Create(ctx, host)).To(BeNil())
				createKubeconfigSecret(clusterDeployment.Name)
				mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
				expectMachineForBMH(mockClient)
				node := &corev1.Node{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-name",
						Namespace: testNamespace,
					},
					Status: corev1.NodeStatus{
						Capacity:    nil,
						Allocatable: nil,
						Phase:       "",
						Conditions: []corev1.NodeCondition{
							{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				}
				mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(node, nil).AnyTimes()
				mockInstallerInternal.EXPECT().V2UpdateHostInstallProgressInternal(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				mockClient.EXPECT().PatchNodeLabels(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, name, labels string) error {
					var nodeLabels map[string]string
					Expect(json.Unmarshal([]byte(labels), &nodeLabels)).ToNot(HaveOccurred())
					Expect(nodeLabels).To(Equal(host.Spec.NodeLabels))
					return nil
				}).Times(1)
				result, err := hr.Reconcile(ctx, newHostRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("day2 - installing-pending-user-action host with node ready should reconcile to Done", func() {
				commonHost.Kind = swag.String(models.HostKindAddToExistingClusterHost)
				commonHost.Status = swag.String(models.HostStatusInstallingPendingUserAction)
				commonHost.StatusInfo = swag.String("Host timed out when pulling ignition")
				commonHost.Progress = &models.HostProgressInfo{
					CurrentStage: models.HostStageWaitingForControlPlane,
				}
				backEndCluster = &common.Cluster{Cluster: models.Cluster{
					ID:     &sId,
					Status: swag.String(models.ClusterStatusAddingHosts),
					Hosts: []*models.Host{
						&commonHost.Host,
					}}}
				allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
				Expect(c.Create(ctx, host)).To(BeNil())
				createKubeconfigSecret(clusterDeployment.Name)
				mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
				expectMachineForBMH(mockClient)
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-name",
						Namespace: testNamespace,
					},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				}
				mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(node, nil).AnyTimes()
				mockInstallerInternal.EXPECT().V2UpdateHostInstallProgressInternal(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				mockClient.EXPECT().PatchNodeLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
				result, err := hr.Reconcile(ctx, newHostRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				agent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, agent)).To(Succeed())
				Expect(agent.Status.Progress.CurrentStage).To(Equal(models.HostStageDone))
				Expect(agent.Status.DebugInfo.State).To(Equal(models.HostStatusInstallingPendingUserAction))
			})

			It("day2 - installing-pending-user-action host with node not found should keep current stage", func() {
				commonHost.Kind = swag.String(models.HostKindAddToExistingClusterHost)
				commonHost.Status = swag.String(models.HostStatusInstallingPendingUserAction)
				commonHost.StatusInfo = swag.String("Host timed out when pulling ignition")
				commonHost.Progress = &models.HostProgressInfo{
					CurrentStage: models.HostStageWaitingForControlPlane,
				}
				backEndCluster = &common.Cluster{Cluster: models.Cluster{
					ID:     &sId,
					Status: swag.String(models.ClusterStatusAddingHosts),
					Hosts: []*models.Host{
						&commonHost.Host,
					}}}
				allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
				Expect(c.Create(ctx, host)).To(BeNil())
				createKubeconfigSecret(clusterDeployment.Name)
				mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
				expectMachineForBMH(mockClient)
				mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(nil, k8serrors.NewNotFound(schema.GroupResource{Group: "v1", Resource: "Node"}, commonHost.RequestedHostname)).Times(1)
				result, err := hr.Reconcile(ctx, newHostRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				agent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, agent)).To(Succeed())
				Expect(agent.Status.Progress.CurrentStage).To(Equal(models.HostStageWaitingForControlPlane))
				Expect(agent.Status.DebugInfo.State).To(Equal(models.HostStatusInstallingPendingUserAction))
			})

			It("day2 - installing-pending-user-action host with node not ready should set stage to Joined", func() {
				commonHost.Kind = swag.String(models.HostKindAddToExistingClusterHost)
				commonHost.Status = swag.String(models.HostStatusInstallingPendingUserAction)
				commonHost.StatusInfo = swag.String("Host timed out when pulling ignition")
				commonHost.Progress = &models.HostProgressInfo{
					CurrentStage: models.HostStageWaitingForControlPlane,
				}
				backEndCluster = &common.Cluster{Cluster: models.Cluster{
					ID:     &sId,
					Status: swag.String(models.ClusterStatusAddingHosts),
					Hosts: []*models.Host{
						&commonHost.Host,
					}}}
				allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
				Expect(c.Create(ctx, host)).To(BeNil())
				createKubeconfigSecret(clusterDeployment.Name)
				mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
				expectMachineForBMH(mockClient)
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-name",
						Namespace: testNamespace,
					},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionFalse,
							},
						},
					},
				}
				mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(node, nil).AnyTimes()
				mockInstallerInternal.EXPECT().V2UpdateHostInstallProgressInternal(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				result, err := hr.Reconcile(ctx, newHostRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				agent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, agent)).To(Succeed())
				Expect(agent.Status.Progress.CurrentStage).To(Equal(models.HostStageJoined))
				Expect(agent.Status.DebugInfo.State).To(Equal(models.HostStatusInstallingPendingUserAction))
			})

			It("day2 - installed host with stale progress stage should reconcile to Done", func() {
				commonHost.Kind = swag.String(models.HostKindAddToExistingClusterHost)
				commonHost.Status = swag.String(models.HostStatusInstalled)
				commonHost.StatusInfo = swag.String("Done")
				commonHost.Progress = &models.HostProgressInfo{
					CurrentStage: models.HostStageWaitingForControlPlane,
				}
				backEndCluster = &common.Cluster{Cluster: models.Cluster{
					ID:     &sId,
					Status: swag.String(models.ClusterStatusAddingHosts),
					Hosts: []*models.Host{
						&commonHost.Host,
					}}}
				allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
				Expect(c.Create(ctx, host)).To(BeNil())
				createKubeconfigSecret(clusterDeployment.Name)
				mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-name",
						Namespace: testNamespace,
					},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				}
				mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(node, nil).AnyTimes()
				// V2UpdateHostInstallProgressInternal is NOT called for installed hosts —
				// UpdateInstallProgress rejects stage changes for hosts not in installing statuses.
				// Only the Agent CR stage is updated.
				mockClient.EXPECT().PatchNodeLabels(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
				result, err := hr.Reconcile(ctx, newHostRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				agent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, agent)).To(Succeed())
				Expect(agent.Status.Progress.CurrentStage).To(Equal(models.HostStageDone))
				Expect(agent.Status.DebugInfo.State).To(Equal(models.HostStatusInstalled))
			})
		})
	})

	Context("update host fencing credentials", func() {
		var (
			hostId, infraEnvId strfmt.UUID
			commonHost         *common.Host
			host               *v1beta1.Agent
			clusterDeployment  *hivev1.ClusterDeployment
		)
		BeforeEach(func() {
			hostId = strfmt.UUID(uuid.New().String())
			infraEnvId = strfmt.UUID(uuid.New().String())
			commonHost = &common.Host{
				Host: models.Host{
					ID:         &hostId,
					ClusterID:  &sId,
					Inventory:  common.GenerateTestDefaultInventory(),
					Status:     swag.String(models.HostStatusKnown),
					StatusInfo: swag.String("Some status info"),
					InfraEnvID: infraEnvId,
				},
			}
			backEndCluster = &common.Cluster{Cluster: models.Cluster{
				ID: &sId,
				Hosts: []*models.Host{
					&commonHost.Host,
				}}}

			host = newAgent("host", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
			clusterDeployment = newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

			mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		})

		It("secret doesn't set certificateVerification", func() {
			fencingCredentials := &models.FencingCredentialsParams{
				Address:  swag.String("https://bmc.example.com"),
				Username: swag.String("admin"),
				Password: swag.String("password123"),
			}
			fencingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fencing-secret",
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"address":  []byte(*fencingCredentials.Address),
					"username": []byte(*fencingCredentials.Username),
					"password": []byte(*fencingCredentials.Password),
				},
			}
			Expect(c.Create(ctx, fencingSecret)).To(Succeed())
			host.Spec.FencingCredentialsSecretRef = "fencing-secret"

			mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Do(
				func(ctx context.Context, params installer.V2UpdateHostParams, interactive bminventory.Interactivity) {
					Expect(params.HostUpdateParams.FencingCredentials).To(Equal(fencingCredentials))
				}).Return(commonHost, nil).Times(1)
			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
			Expect(c.Create(ctx, host)).To(BeNil())
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
		})

		It("secret sets certificateVerification", func() {
			fencingCredentials := &models.FencingCredentialsParams{
				Address:                 swag.String("https://bmc.example.com"),
				Username:                swag.String("admin"),
				Password:                swag.String("password123"),
				CertificateVerification: swag.String("Disabled"),
			}
			fencingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fencing-secret",
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"address":                 []byte(*fencingCredentials.Address),
					"username":                []byte(*fencingCredentials.Username),
					"password":                []byte(*fencingCredentials.Password),
					"certificateVerification": []byte(*fencingCredentials.CertificateVerification),
				},
			}
			Expect(c.Create(ctx, fencingSecret)).To(Succeed())
			host.Spec.FencingCredentialsSecretRef = "fencing-secret"

			mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Do(
				func(ctx context.Context, params installer.V2UpdateHostParams, interactive bminventory.Interactivity) {
					Expect(params.HostUpdateParams.FencingCredentials).To(Equal(fencingCredentials))
				}).Return(commonHost, nil).Times(1)
			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
			Expect(c.Create(ctx, host)).To(BeNil())
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
		})

		It("secret does not exist", func() {
			host.Spec.FencingCredentialsSecretRef = "fencing-secret"
			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
			Expect(c.Create(ctx, host)).To(BeNil())
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		})
	})

	It("Agent update empty disk path", func() {
		newInstallDiskPath := ""
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:                 &hostId,
				ClusterID:          &sId,
				InfraEnvID:         infraEnvId,
				Inventory:          common.GenerateTestDefaultInventory(),
				InstallationDiskID: "/dev/disk/by-id/wwn-0x1111111111111111111111",
				Status:             swag.String(models.HostStatusKnown),
				StatusInfo:         swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.InstallationDiskID = newInstallDiskPath
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Return(nil, nil).Times(0)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvNAme")
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
	})

	It("Agent update new disk ID using by path", func() {
		newInstallDiskPath := "/dev/disk/by-path/test-disk-path-2"
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:                 &hostId,
				ClusterID:          &sId,
				InfraEnvID:         infraEnvId,
				Inventory:          common.GenerateTestInventoryWithExtraDisks(),
				InstallationDiskID: "/dev/disk/by-id/test-disk-id",
				Status:             swag.String(models.HostStatusKnown),
				StatusInfo:         swag.String("Some status info"),
			},
		}
		afterUpdateHost := &common.Host{
			Host: models.Host{
				ID:                 &hostId,
				ClusterID:          &sId,
				InfraEnvID:         infraEnvId,
				Inventory:          common.GenerateTestInventoryWithExtraDisks(),
				InstallationDiskID: "/dev/disk/by-id/test-disk-id-2",
				Status:             swag.String(models.HostStatusKnown),
				StatusInfo:         swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.InstallationDiskPath = newInstallDiskPath
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Return(afterUpdateHost, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvNAme")
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(agent.Spec.InstallationDiskPath).To(Equal(newInstallDiskPath))
		Expect(agent.Status.InstallationDiskID).To(Equal("/dev/disk/by-id/test-disk-id-2"))
	})

	It("Agent update using the same byPath as the installation disk ID shouldn't update", func() {
		newInstallDiskPath := "/dev/disk/by-path/test-disk-path"
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:                 &hostId,
				ClusterID:          &sId,
				InfraEnvID:         infraEnvId,
				Inventory:          common.GenerateTestInventoryWithExtraDisks(),
				InstallationDiskID: "/dev/disk/by-id/test-disk-id",
				Status:             swag.String(models.HostStatusKnown),
				StatusInfo:         swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.InstallationDiskPath = newInstallDiskPath
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Return(nil, nil).Times(0)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvNAme")
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(agent.Spec.InstallationDiskPath).To(Equal(newInstallDiskPath))
		Expect(agent.Status.InstallationDiskID).To(Equal("/dev/disk/by-id/test-disk-id"))
	})

	It("Agent update using a secondary ByPaths alias as the installation disk path shouldn't update", func() {
		const primaryByPath = "/dev/disk/by-path/test-disk-path"
		const aliasPath = "/dev/disk/by-path/test-disk-path-alias"
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		disk := &models.Disk{
			SizeBytes:               128849018880,
			DriveType:               models.DriveTypeHDD,
			ID:                      "/dev/disk/by-id/test-disk-id",
			Name:                    "test-disk",
			Serial:                  "test-serial",
			Path:                    "/dev/test-disk",
			ByPath:                  primaryByPath,
			ByPaths:                 []string{primaryByPath, aliasPath},
			InstallationEligibility: models.DiskInstallationEligibility{Eligible: true},
		}
		inventoryBytes, err := json.Marshal(&models.Inventory{
			CPU: &models.CPU{Architecture: models.ClusterCPUArchitectureX8664},
			Interfaces: []*models.Interface{{
				Name:          "eth0",
				IPV4Addresses: []string{"1.2.3.4/24"},
			}},
			Disks:  []*models.Disk{disk},
			Routes: common.TestDefaultRouteConfiguration,
		})
		Expect(err).To(BeNil())
		commonHost := &common.Host{
			Host: models.Host{
				ID:                 &hostId,
				ClusterID:          &sId,
				InfraEnvID:         infraEnvId,
				Inventory:          string(inventoryBytes),
				InstallationDiskID: "/dev/disk/by-id/test-disk-id",
				Status:             swag.String(models.HostStatusKnown),
				StatusInfo:         swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.InstallationDiskPath = aliasPath
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(2)
		mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Return(nil, nil).Times(0)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvNAme")
		Expect(c.Create(ctx, host)).To(BeNil())

		// First reconcile: alias already matches the installed disk — no update expected.
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(agent.Spec.InstallationDiskPath).To(Equal(aliasPath))
		Expect(agent.Status.InstallationDiskID).To(Equal("/dev/disk/by-id/test-disk-id"))

		// Second reconcile: must be a no-op — V2UpdateHostInternal must still not be called.
		result, err = hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Spec.InstallationDiskPath).To(Equal(aliasPath))
		Expect(agent.Status.InstallationDiskID).To(Equal("/dev/disk/by-id/test-disk-id"))
	})

	It("Host parameters are not updated post install", func() {
		newRole := "worker"
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		status := models.HostStatusPreparingForInstallation
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
				Status:     &status,
				Role:       models.HostRoleMaster,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.Hostname = "newhostname"
		host.Spec.Role = models.HostRole(newRole)
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Return(nil, nil).Times(0)
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
	})

	It("Agent update error", func() {
		newHostName := "hostname123"
		newRole := "worker"
		status := models.HostStatusKnown
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
				Status:     &status,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.Hostname = newHostName
		host.Spec.Role = models.HostRole(newRole)
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		errString := "update internal error"
		mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Return(nil, common.NewApiError(http.StatusInternalServerError,
			errors.New(errString)))
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		expectedState := fmt.Sprintf("%s %s", v1beta1.BackendErrorMsg, errString)
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.BackendErrorReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionFalse))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.InstalledCondition).Status).To(Equal(corev1.ConditionFalse))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.RequirementsMetCondition).Status).To(Equal(corev1.ConditionFalse))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.ValidatedCondition).Status).To(Equal(corev1.ConditionUnknown))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.ConnectedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.ConnectedCondition).Message).To(Equal(v1beta1.AgentConnectedMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.ConnectedCondition).Reason).To(Equal(v1beta1.AgentConnectedReason))
	})

	It("Agent update approved", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				ClusterID:  &sId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}

		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.Approved = true
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		mockInstallerInternal.EXPECT().UpdateHostApprovedInternal(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(nil)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
	})

	It("Agent auto-approval enabled", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvName := "test-infra-env"
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				ClusterID:  &sId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}

		infraEnv := &v1beta1.InfraEnv{
			ObjectMeta: metav1.ObjectMeta{
				Name:      infraEnvName,
				Namespace: testNamespace,
			},
			Spec: v1beta1.InfraEnvSpec{
				AgentApproval: &v1beta1.AgentApproval{
					AutoApprove: true,
				},
			},
		}
		Expect(c.Create(ctx, infraEnv)).To(BeNil())

		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{
			ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
		})
		host.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel: infraEnvName,
		}
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		mockInstallerInternal.EXPECT().UpdateHostApprovedInternal(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(nil)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, infraEnvName)
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Spec.Approved).To(BeTrue())
	})

	It("Agent auto-approval disabled", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvName := "test-infra-env"
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				ClusterID:  &sId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}

		infraEnv := &v1beta1.InfraEnv{
			ObjectMeta: metav1.ObjectMeta{
				Name:      infraEnvName,
				Namespace: testNamespace,
			},
			Spec: v1beta1.InfraEnvSpec{
				AgentApproval: &v1beta1.AgentApproval{
					AutoApprove: false,
				},
			},
		}
		Expect(c.Create(ctx, infraEnv)).To(BeNil())

		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{
			ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
		})
		host.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel: infraEnvName,
		}
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, infraEnvName)
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Spec.Approved).To(BeFalse())
	})

	Context("host reclaim", func() {
		var (
			commonHost            *common.Host
			clusterDeploymentName = "test-cluster"
			host                  *v1beta1.Agent
			hostname              = "test.example.com"
		)

		BeforeEach(func() {
			hr.reclaimer = &agentReclaimer{
				reclaimConfig: reclaimConfig{
					AgentContainerImage: "quay.io/edge-infrastructure/assisted-installer-agent:latest",
					AuthType:            auth.TypeNone,
					ServiceBaseURL:      "https://assisted.example.com",
				},
			}
			hostId := strfmt.UUID(uuid.New().String())
			infraEnvID := strfmt.UUID(uuid.New().String())
			commonHost = &common.Host{
				Host: models.Host{
					ID:         &hostId,
					ClusterID:  &sId,
					InfraEnvID: infraEnvID,
					Inventory:  common.GenerateTestDefaultInventory(),
					Status:     swag.String(models.HostStatusKnown),
					StatusInfo: swag.String("Some status info"),
				},
			}
			mockInstallerInternal.EXPECT().GetHostByKubeKey(types.NamespacedName{Name: hostId.String(), Namespace: testNamespace}).Return(commonHost, nil).AnyTimes()
			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvID, "infraEnvName")
			host = newAgent(commonHost.ID.String(), testNamespace, v1beta1.AgentSpec{
				Hostname: hostname,
			})
			Expect(c.Create(ctx, host)).To(Succeed())

			clusterDeployment := newClusterDeployment(clusterDeploymentName, testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(Succeed())
		})

		assertAgentConditionsSuccess := func() {
			agent := &v1beta1.Agent{}
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      commonHost.ID.String(),
			}
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
			Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
			Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
		}

		createKubeconfigSecret := func() {
			secretName := fmt.Sprintf(adminKubeConfigStringTemplate, clusterDeploymentName)
			adminKubeconfigSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"kubeconfig": []byte("somekubeconfig"),
				},
			}
			Expect(c.Create(ctx, adminKubeconfigSecret)).To(Succeed())
		}

		expectDBClusterWithKubeKeys := func() {
			backEndCluster.KubeKeyName = clusterDeploymentName
			backEndCluster.KubeKeyNamespace = testNamespace
			mockInstallerInternal.EXPECT().GetClusterInternal(gomock.Any(), installer.V2GetClusterParams{ClusterID: sId}).Return(backEndCluster, nil)
		}

		It("unbind without a BMH attempts to reclaim", func() {
			createKubeconfigSecret()
			expectDBClusterWithKubeKeys()

			mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
			mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Namespace{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.ServiceAccount{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&authzv1.Role{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&authzv1.RoleBinding{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Node{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&appsv1.DaemonSet{})).Return(nil)
			mockClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), true, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})

		It("unbind does not attempt to reclaim if kubeconfig secret is missing", func() {
			expectDBClusterWithKubeKeys()

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})

		It("unbind does not attempt to reclaim if spoke client can't be created", func() {
			createKubeconfigSecret()
			expectDBClusterWithKubeKeys()

			mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(nil, errors.New("failed to create client"))

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})

		It("unbind does not attempt to reclaim if agent pod can't be started", func() {
			createKubeconfigSecret()
			expectDBClusterWithKubeKeys()

			mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
			mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Namespace{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.ServiceAccount{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&authzv1.Role{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&authzv1.RoleBinding{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Node{})).Return(nil)
			mockClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			notFoundError := k8serrors.NewNotFound(schema.GroupResource{Group: "appsv1", Resource: "DaemonSet"}, "node-reclaim")
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&appsv1.DaemonSet{})).Return(notFoundError)
			mockClient.EXPECT().Create(gomock.Any(), gomock.AssignableToTypeOf(&appsv1.DaemonSet{})).Return(errors.New("Failed to create DaemonSet"))

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})

		It("unbind does not attempt to reclaim if cluster deployment doesn't exist", func() {
			clusterDeployment := &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterDeploymentName,
					Namespace: testNamespace,
				},
			}
			Expect(c.Delete(ctx, clusterDeployment)).To(Succeed())
			expectDBClusterWithKubeKeys()

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})

		It("unbind does not attempt to reclaim if cluster isn't found in DB", func() {
			mockInstallerInternal.EXPECT().GetClusterInternal(gomock.Any(), installer.V2GetClusterParams{ClusterID: sId}).Return(nil, errors.New("some error getting cluster"))

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})

		It("unbind does not attempt to reclaim if cluster doesn't have kubekeys set", func() {
			mockInstallerInternal.EXPECT().GetClusterInternal(gomock.Any(), installer.V2GetClusterParams{ClusterID: sId}).Return(backEndCluster, nil)

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})

		It("unbind does not attempt to reclaim when the agent has a matching BMH", func() {
			testMAC := "de:ad:be:ef:00:00"
			bmh := newBMH("testBMH", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: testMAC})
			Expect(c.Create(ctx, bmh)).To(Succeed())

			host.Status = v1beta1.AgentStatus{
				Inventory: v1beta1.HostInventory{
					Interfaces: []v1beta1.HostInterface{{MacAddress: testMAC}},
				},
			}
			if host.ObjectMeta.Labels == nil {
				host.ObjectMeta.Labels = make(map[string]string)
			}
			host.ObjectMeta.Labels[AGENT_BMH_LABEL] = bmh.Name
			Expect(c.Update(ctx, host)).To(Succeed())
			expectDBClusterWithKubeKeys()

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})

		It("unbind attempts to reclaim when Metal3 is disabled even if BMH label is set", func() {
			hr.EnableMetal3 = false
			defer func() { hr.EnableMetal3 = true }()

			testMAC := "de:ad:be:ef:00:00"
			bmh := newBMH("testBMH", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: testMAC})
			Expect(c.Create(ctx, bmh)).To(Succeed())

			if host.ObjectMeta.Labels == nil {
				host.ObjectMeta.Labels = make(map[string]string)
			}
			host.ObjectMeta.Labels[AGENT_BMH_LABEL] = bmh.Name
			Expect(c.Update(ctx, host)).To(Succeed())

			createKubeconfigSecret()
			expectDBClusterWithKubeKeys()

			mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
			mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil).AnyTimes()
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Namespace{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.ServiceAccount{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&authzv1.Role{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&authzv1.RoleBinding{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Node{})).Return(nil)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&appsv1.DaemonSet{})).Return(nil)
			mockClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), true, bminventory.NonInteractive).Return(commonHost, nil)
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			assertAgentConditionsSuccess()
		})
	})

	Context("Metal3 disabled", func() {
		It("getBMH returns nil even when BMH exists and label is set", func() {
			hr.EnableMetal3 = false
			defer func() { hr.EnableMetal3 = true }()

			bmh := newBMH("testBMH", &bmh_v1alpha1.BareMetalHostSpec{})
			Expect(c.Create(ctx, bmh)).To(Succeed())

			hostId := strfmt.UUID(uuid.New().String())
			agent := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{})
			agent.ObjectMeta.Labels = map[string]string{AGENT_BMH_LABEL: bmh.Name}
			Expect(c.Create(ctx, agent)).To(Succeed())

			result, err := hr.getBMH(ctx, agent)
			Expect(err).To(BeNil())
			Expect(result).To(BeNil())
		})

		It("bmhExists returns false even when BMH exists and label is set", func() {
			hr.EnableMetal3 = false
			defer func() { hr.EnableMetal3 = true }()

			bmh := newBMH("testBMH2", &bmh_v1alpha1.BareMetalHostSpec{})
			Expect(c.Create(ctx, bmh)).To(Succeed())

			hostId := strfmt.UUID(uuid.New().String())
			agent := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{})
			agent.ObjectMeta.Labels = map[string]string{AGENT_BMH_LABEL: bmh.Name}
			Expect(c.Create(ctx, agent)).To(Succeed())

			exists, err := hr.bmhExists(ctx, agent)
			Expect(err).To(BeNil())
			Expect(exists).To(BeFalse())
		})
	})

	It("Agent status update does not fail when unbind fails", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		logCollectionTime, _ := strfmt.ParseDateTime("2022-02-17T21:41:51Z")
		commonHost := &common.Host{
			Host: models.Host{
				ID:              &hostId,
				ClusterID:       &sId,
				InfraEnvID:      infraEnvId,
				Inventory:       common.GenerateTestDefaultInventory(),
				Status:          swag.String(models.HostStatusKnown),
				StatusInfo:      swag.String("Some status info"),
				LogsCollectedAt: logCollectionTime,
			},
		}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		host.Spec.ClusterDeploymentName = nil
		Expect(c.Create(ctx, host)).To(BeNil())

		errString := "failed to find host in infraEnv"
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		// Return cluster without kube key to skip reclaim
		mockInstallerInternal.EXPECT().GetClusterInternal(gomock.Any(), installer.V2GetClusterParams{ClusterID: sId}).Return(backEndCluster, nil).AnyTimes()
		mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, common.NewApiError(http.StatusNotFound, errors.New(errString)))
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("Agent unbind during day2 install should succeed", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		logCollectionTime, _ := strfmt.ParseDateTime("2022-02-17T21:41:51Z")
		hostKind := models.HostKindAddToExistingClusterHost
		host := common.Host{
			Host: models.Host{
				ID:              &hostId,
				Kind:            &hostKind,
				ClusterID:       &sId,
				InfraEnvID:      infraEnvId,
				Inventory:       common.GenerateTestDefaultInventory(),
				Status:          swag.String(models.HostStatusInstallingInProgress),
				StatusInfo:      swag.String("Some status info"),
				LogsCollectedAt: logCollectionTime,
				Progress: &models.HostProgressInfo{
					CurrentStage:           models.HostStageConfiguring,
					InstallationPercentage: 44,
				},
			},
		}
		agent := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: nil})
		Expect(c.Create(ctx, agent)).To(BeNil())

		updatedHost := host
		updatedHost.Status = swag.String(models.HostStatusCancelled)

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(&host, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterInternal(gomock.Any(), installer.V2GetClusterParams{ClusterID: sId}).Return(backEndCluster, nil).AnyTimes()
		updatedHost.Status = swag.String(models.HostStatusUnbindingPendingUserAction)
		mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(&updatedHost, nil)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		agentKey := types.NamespacedName{
			Name:      agent.Name,
			Namespace: agent.Namespace,
		}
		Expect(c.Get(ctx, agentKey, agent)).To(Succeed())
		Expect(agent.Status.DebugInfo.State).To(Equal(models.HostStatusUnbindingPendingUserAction))
	})

	It("Agent unbind for non day-2 host during install should fail", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		hostKind := models.HostKindHost
		host := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				Kind:       &hostKind,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusInstallingInProgress),
				StatusInfo: swag.String("Some status info"),
				Progress: &models.HostProgressInfo{
					CurrentStage:           models.HostStageConfiguring,
					InstallationPercentage: 44,
				},
			},
		}
		agent := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: nil})
		Expect(c.Create(ctx, agent)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(host, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterInternal(gomock.Any(), installer.V2GetClusterParams{ClusterID: sId}).Return(backEndCluster, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("Agent bind", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID:    &sId,
			Hosts: []*models.Host{}}}

		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		mockInstallerInternal.EXPECT().BindHostInternal(gomock.Any(), gomock.Any()).Return(commonHost, nil)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
	})

	It("Agent bind, cluster not found in DB and recover", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}

		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		expectedState := fmt.Sprintf("%s %s", v1beta1.BackendErrorMsg, gorm.ErrRecordNotFound)
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.BackendErrorReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionFalse))

		By("Reconcile again with existing cluster")
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		mockInstallerInternal.EXPECT().BindHostInternal(gomock.Any(), gomock.Any()).Return(commonHost, nil).Times(1)
		result, err = hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))

	})

	It("Move Agent- unbind", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		previousClusterName := "oldClusterDeployment"
		backEndCluster = &common.Cluster{
			KubeKeyName:      previousClusterName,
			KubeKeyNamespace: testNamespace,
			Cluster: models.Cluster{
				ID: &sId,
				Hosts: []*models.Host{
					&commonHost.Host,
				},
			}}
		targetId := strfmt.UUID(uuid.New().String())
		targetClusterName := "clusterDeployment"
		targetBECluster := &common.Cluster{
			KubeKeyName:      targetClusterName,
			KubeKeyNamespace: testNamespace,
			Cluster: models.Cluster{
				ID: &targetId,
			},
		}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{
			ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			Hostname:              "agent.example.com",
		})
		clusterDeployment := newClusterDeployment(targetClusterName, testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(types.NamespacedName{Name: targetClusterName, Namespace: testNamespace}).Return(targetBECluster, nil)
		mockInstallerInternal.EXPECT().GetClusterInternal(gomock.Any(), installer.V2GetClusterParams{ClusterID: sId}).Return(backEndCluster, nil).AnyTimes()
		mockInstallerInternal.EXPECT().UnbindHostInternal(gomock.Any(), gomock.Any(), false, bminventory.NonInteractive).Return(commonHost, nil)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())

		// getting the spoke kube client should fail and fallback to unbind rather than reclaim
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))

		By("unbind sets the DeprovisionInfo")
		Expect(agent.Status.DeprovisionInfo).NotTo(BeNil())
		Expect(agent.Status.DeprovisionInfo.ClusterName).To(Equal(previousClusterName))
		Expect(agent.Status.DeprovisionInfo.ClusterNamespace).To(Equal(testNamespace))
		Expect(agent.Status.DeprovisionInfo.NodeName).To(Equal("agent.example.com"))
		Expect(agent.Status.DeprovisionInfo.Message).To(Equal(AgentDeprovisionMessage))
	})

	Context("spoke resource removal", func() {
		var (
			clusterDeploymentName = "test-cluster"
			agent                 *v1beta1.Agent
			agentHostname         = "agent.example.com"
			spokeClient           spoke_k8s_client.SpokeK8sClient
			host                  *common.Host
		)

		BeforeEach(func() {
			secretName := fmt.Sprintf(adminKubeConfigStringTemplate, clusterDeploymentName)
			cdSpec := getDefaultClusterDeploymentSpec(clusterDeploymentName, "test-cluster-aci", "pull-secret")
			cdSpec.ClusterMetadata = &hivev1.ClusterMetadata{AdminKubeconfigSecretRef: corev1.LocalObjectReference{Name: secretName}}
			clusterDeployment := newClusterDeployment(clusterDeploymentName, testNamespace, cdSpec)
			Expect(c.Create(ctx, clusterDeployment)).To(Succeed())

			infraEnvId := strfmt.UUID(uuid.New().String())
			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

			hostId := strfmt.UUID(uuid.New().String())
			host = &common.Host{
				Host: models.Host{
					ID:         &hostId,
					ClusterID:  &sId,
					InfraEnvID: infraEnvId,
					Inventory:  common.GenerateTestDefaultInventory(),
					Status:     swag.String(models.HostStatusKnown),
					StatusInfo: swag.String("Some status info"),
				},
			}
			mockInstallerInternal.EXPECT().V2UpdateHostInternal(gomock.Any(), gomock.Any(), bminventory.NonInteractive).Return(host, nil).AnyTimes()

			cluster := &common.Cluster{
				KubeKeyName:      clusterDeploymentName,
				KubeKeyNamespace: testNamespace,
				Cluster: models.Cluster{
					ID: &sId,
					Hosts: []*models.Host{
						&host.Host,
					},
				}}
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(types.NamespacedName{Name: clusterDeploymentName, Namespace: testNamespace}).Return(cluster, nil).AnyTimes()

			adminKubeconfigSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"kubeconfig": []byte("somekubeconfig"),
				},
			}
			Expect(c.Create(ctx, adminKubeconfigSecret)).To(Succeed())

			agent = newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{
				ClusterDeploymentName: &v1beta1.ClusterReference{Name: clusterDeploymentName, Namespace: testNamespace},
				Hostname:              agentHostname,
			})

			mockInstallerInternal.EXPECT().GetHostByKubeKey(types.NamespacedName{
				Name:      agent.ObjectMeta.Name,
				Namespace: agent.ObjectMeta.Namespace,
			}).Return(host, nil).AnyTimes()
		})

		setFakeClientWithNode := func() {
			schemes := GetKubeClientSchemes()
			fakeClient := fakeclient.NewClientBuilder().WithScheme(schemes).Build()
			spokeClient = fakeSpokeK8sClient{Client: fakeClient}
			mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(spokeClient, nil).AnyTimes()
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: agentHostname}}
			Expect(spokeClient.Create(ctx, node)).To(Succeed())
		}

		It("does not remove the resources when DeprovisionInfo is set and the host is still unbinding", func() {
			agent.Status.DeprovisionInfo = &v1beta1.AgentDeprovisionInfo{
				ClusterName:      clusterDeploymentName,
				ClusterNamespace: testNamespace,
				NodeName:         agentHostname,
				Message:          AgentDeprovisionMessage,
			}
			Expect(c.Create(ctx, agent)).To(Succeed())
			host.Status = swag.String(models.HostStatusUnbindingPendingUserAction)
			setFakeClientWithNode()

			result, err := hr.Reconcile(ctx, newHostRequest(agent))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			Expect(spokeClient.Get(ctx, client.ObjectKey{Name: agentHostname}, &corev1.Node{})).To(Succeed())

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      agent.Name,
			}
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(agent.Status.DeprovisionInfo).ToNot(BeNil())
		})

		It("does not remove the resources and clears DeprovisionInfo when the skip annotation is set", func() {
			agent.Status.DeprovisionInfo = &v1beta1.AgentDeprovisionInfo{
				ClusterName:      clusterDeploymentName,
				ClusterNamespace: testNamespace,
				NodeName:         agentHostname,
				Message:          AgentDeprovisionMessage,
			}
			metav1.SetMetaDataAnnotation(&agent.ObjectMeta, AgentSkipSpokeCleanupAnnotation, "true")
			Expect(c.Create(ctx, agent)).To(Succeed())
			setFakeClientWithNode()

			result, err := hr.Reconcile(ctx, newHostRequest(agent))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			Expect(spokeClient.Get(ctx, client.ObjectKey{Name: agentHostname}, &corev1.Node{})).To(Succeed())

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      agent.Name,
			}
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(agent.Status.DeprovisionInfo).To(BeNil())
		})

		It("sets a message when the removal fails", func() {
			agent.Status.DeprovisionInfo = &v1beta1.AgentDeprovisionInfo{
				ClusterName:      clusterDeploymentName,
				ClusterNamespace: testNamespace,
				NodeName:         agentHostname,
				Message:          AgentDeprovisionMessage,
			}
			Expect(c.Create(ctx, agent)).To(Succeed())

			mockSpokeClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
			mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockSpokeClient, nil).AnyTimes()
			mockSpokeClient.EXPECT().Get(gomock.Any(), client.ObjectKey{Name: agentHostname}, gomock.Any()).Return(fmt.Errorf("get-failed"))

			result, err := hr.Reconcile(ctx, newHostRequest(agent))
			Expect(err).ToNot(BeNil())
			Expect(result.RequeueAfter).To(Equal(defaultRequeueAfterOnError))

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      agent.Name,
			}
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(agent.Status.DeprovisionInfo).ToNot(BeNil())
			Expect(agent.Status.DeprovisionInfo.Message).To(ContainSubstring("get-failed"))
		})

		It("removes the resources when DeprovisionInfo is set", func() {
			agent.Status.DeprovisionInfo = &v1beta1.AgentDeprovisionInfo{
				ClusterName:      clusterDeploymentName,
				ClusterNamespace: testNamespace,
				NodeName:         agentHostname,
				Message:          AgentDeprovisionMessage,
			}
			Expect(c.Create(ctx, agent)).To(Succeed())
			setFakeClientWithNode()

			result, err := hr.Reconcile(ctx, newHostRequest(agent))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			err = spokeClient.Get(ctx, client.ObjectKey{Name: agentHostname}, &corev1.Node{})
			Expect(k8serrors.IsNotFound(err)).To(BeTrue())

			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      agent.Name,
			}
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(agent.Status.DeprovisionInfo).To(BeNil())
		})
	})

	It("validate Event URL", func() {
		_, priv, err := gencrypto.ECDSAKeyPairPEM()
		Expect(err).NotTo(HaveOccurred())
		os.Setenv("EC_PRIVATE_KEY_PEM", priv)
		defer os.Unsetenv("EC_PRIVATE_KEY_PEM")
		Expect(err).NotTo(HaveOccurred())
		serviceBaseURL := "http://acme.com"
		hr.ServiceBaseURL = serviceBaseURL

		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		expectedEventUrlPrefix := fmt.Sprintf("%s/api/assisted-install/v2/events?host_id=%s", serviceBaseURL, hostId.String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())

		Expect(agent.Status.DebugInfo.EventsURL).NotTo(BeEmpty())
		Expect(agent.Status.DebugInfo.EventsURL).To(HavePrefix(expectedEventUrlPrefix))
	})

	It("validate Logs URL", func() {
		serviceBaseURL := "http://example.com"
		hr.ServiceBaseURL = serviceBaseURL

		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		expectedLogsUrlPrefix := fmt.Sprintf("%s/api/assisted-install/v2/clusters/%s/logs", serviceBaseURL, sId.String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		By("before installation")
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(Succeed())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(Succeed())

		request := newHostRequest(host)
		result, err := hr.Reconcile(ctx, request)
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(Succeed())
		Expect(agent.Status.DebugInfo.LogsURL).To(Equal(""))

		By("during installation")
		backEndCluster.Hosts[0].Status = swag.String(models.HostStatusInstalling)
		backEndCluster.Hosts[0].LogsCollectedAt = strfmt.DateTime(time.Now())
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		_, err = hr.Reconcile(ctx, request)
		Expect(err).To(BeNil())
		Expect(c.Get(ctx, key, agent)).To(Succeed())
		Expect(agent.Status.DebugInfo.LogsURL).To(HavePrefix(expectedLogsUrlPrefix))

		By("after installation")
		backEndCluster.Hosts[0].Status = swag.String(models.HostStatusInstalled)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		_, err = hr.Reconcile(ctx, request)
		Expect(err).To(BeNil())
		Expect(c.Get(ctx, key, agent)).To(Succeed())
		Expect(agent.Status.DebugInfo.LogsURL).To(HavePrefix(expectedLogsUrlPrefix))
	})

	It("Agent update ignition override valid cases", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		ignitionConfigOverrides := `{"ignition": {"version": "3.1.0"}, "storage": {"files": [{"path": "/tmp/example", "contents": {"source": "data:text/plain;base64,aGVscGltdHJhcHBlZGluYXN3YWdnZXJzcGVj"}}]}}`

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		By("Reconcile without setting ignition override, validate update ignition override didn't run")
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))

		By("Reconcile add update ignition override, validate UpdateHostIgnitionInternal run once")
		mockInstallerInternal.EXPECT().V2UpdateHostIgnitionInternal(gomock.Any(), gomock.Any()).Return(nil, nil)

		Expect(c.Get(ctx, key, agent)).To(BeNil())
		agent.Spec.IgnitionConfigOverrides = ignitionConfigOverrides
		Expect(c.Update(ctx, agent)).To(BeNil())
		result, err = hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Spec.IgnitionConfigOverrides).To(Equal(ignitionConfigOverrides))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))

	})

	It("Agent update ignition config errors", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		By("Reconcile with ignition config, UpdateHostIgnitionInternal returns error")
		ignitionConfigOverrides := `{"ignition": "version": "3.1.0"}, "storage": {"files": [{"path": "/tmp/example", "contents": {"source": "data:text/plain;base64,aGVscGltdHJhcHBlZGluYXN3YWdnZXJzcGVj"}}]}}`
		errString := "update internal error"
		mockInstallerInternal.EXPECT().V2UpdateHostIgnitionInternal(gomock.Any(), gomock.Any()).Return(nil, errors.New(errString)).Times(1)
		host.Spec.IgnitionConfigOverrides = ignitionConfigOverrides
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))

		Expect(c.Get(ctx, key, host)).To(BeNil())
		expectedState := fmt.Sprintf("%s %s", v1beta1.BackendErrorMsg, errString)
		Expect(conditionsv1.FindStatusCondition(host.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(host.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.BackendErrorReason))
		Expect(conditionsv1.FindStatusCondition(host.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionFalse))
	})

	It("Agent update installer args valid cases", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}

		installerArgs := `["--append-karg", "ip=192.0.2.2::192.0.2.254:255.255.255.0:core0.example.com:enp1s0:none", "--save-partindex", "1", "-n"]`
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		By("Reconcile without setting args, validate update installer args didn't run")
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))

		By("Reconcile add update installer args, validate UpdateHostInstallerArgsInternal run once")
		mockInstallerInternal.EXPECT().V2UpdateHostInstallerArgsInternal(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)

		Expect(c.Get(ctx, key, agent)).To(BeNil())
		agent.Spec.InstallerArgs = installerArgs
		Expect(c.Update(ctx, agent)).To(BeNil())
		result, err = hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Spec.InstallerArgs).To(Equal(installerArgs))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))

		By("Reconcile with same installer args, validate UpdateHostInstallerArgsInternal didn't run")
		var j []string
		err = json.Unmarshal([]byte(installerArgs), &j)
		Expect(err).To(BeNil())
		arrBytes, _ := json.Marshal(j)
		commonHost.InstallerArgs = string(arrBytes)
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil)
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Spec.InstallerArgs).To(Equal(installerArgs))
		result, err = hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
	})

	It("Agent update installer args errors", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")

		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		By("Reconcile with bad json in installer args, validate UpdateHostInstallerArgsInternal didn't run")
		installerArgs := `"--append-karg", "ip=192.0.2.2::192.0.2.254:255.255.255.0:core0.example.com:enp1s0:none", "--save-partindex", "1", "-n"]`
		host.Spec.InstallerArgs = installerArgs
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{Requeue: false}))
		Expect(c.Get(ctx, key, host)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(host.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.InputErrorReason))
		Expect(conditionsv1.FindStatusCondition(host.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionFalse))

		By("Reconcile with installer args, UpdateHostInstallerArgsInternal returns error")
		installerArgs = `["--append-karg", "ip=192.0.2.2::192.0.2.254:255.255.255.0:core0.example.com:enp1s0:none", "--save-partindex", "1", "-n"]`
		errString := "update internal error"
		mockInstallerInternal.EXPECT().V2UpdateHostInstallerArgsInternal(gomock.Any(), gomock.Any()).Return(nil, errors.New(errString)).Times(1)
		host.Spec.InstallerArgs = installerArgs
		Expect(c.Update(ctx, host)).To(BeNil())
		result, err = hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		Expect(c.Get(ctx, key, host)).To(BeNil())
		expectedState := fmt.Sprintf("%s %s", v1beta1.BackendErrorMsg, errString)
		Expect(conditionsv1.FindStatusCondition(host.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(expectedState))
		Expect(conditionsv1.FindStatusCondition(host.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.BackendErrorReason))
		Expect(conditionsv1.FindStatusCondition(host.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionFalse))
	})

	It("Agent inventory status", func() {
		macAddress := "some MAC address"
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		inventory := models.Inventory{
			CPU: &models.CPU{
				Architecture: common.DefaultCPUArchitecture,
				Flags:        []string{"vmx"},
			},
			SystemVendor: &models.SystemVendor{
				Manufacturer: "Red Hat",
				ProductName:  "-bad-label-name",
				Virtual:      true,
			},
			Interfaces: []*models.Interface{
				{
					Name: "eth0",
					IPV4Addresses: []string{
						"1.2.3.4/24",
					},
					IPV6Addresses: []string{
						"1001:db8::10/120",
					},
					MacAddress: macAddress,
				},
			},
			Disks: []*models.Disk{
				{Path: "/dev/sda", Bootable: true, DriveType: models.DriveTypeHDD},
				{Path: "/dev/sdb", Bootable: false, DriveType: models.DriveTypeHDD},
			},
			Gpus: []*models.Gpu{
				{
					Address:  "0000:03:00.0",
					DeviceID: "1db6",
					Name:     "NVIDIA Tesla V100",
					Vendor:   "NVIDIA Corporation",
					VendorID: "10de",
				},
			},
		}
		inv, _ := json.Marshal(&inventory)
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				ClusterID:  &sId,
				Inventory:  string(inv),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())

		// Reconcile twice here to get all the updates
		// The first does not update inventory in status because it requeries the agent after updating labels
		// The second reconcile will update status including inventory because no labels will need to be added
		for i := 0; i < 2; i++ {
			result, err := hr.Reconcile(ctx, newHostRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
		}
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(agent.Status.Inventory.Interfaces).NotTo(BeEmpty())
		Expect(agent.Status.Inventory.Interfaces[0].MacAddress).To(Equal(macAddress))
		Expect(agent.Status.Inventory.Gpus).NotTo(BeEmpty())
		Expect(agent.Status.Inventory.Gpus[0].Address).To(Equal("0000:03:00.0"))
		Expect(agent.Status.Inventory.Gpus[0].DeviceID).To(Equal("1db6"))
		Expect(agent.Status.Inventory.Gpus[0].Name).To(Equal("NVIDIA Tesla V100"))
		Expect(agent.Status.Inventory.Gpus[0].Vendor).To(Equal("NVIDIA Corporation"))
		Expect(agent.Status.Inventory.Gpus[0].VendorID).To(Equal("10de"))
		Expect(agent.GetAnnotations()[InventoryLabelPrefix+"version"]).To(Equal("0.1"))
		Expect(agent.GetLabels()[InventoryLabelPrefix+"storage-hasnonrotationaldisk"]).To(Equal("false"))
		Expect(agent.GetLabels()[InventoryLabelPrefix+"cpu-architecture"]).To(Equal(common.DefaultCPUArchitecture))
		Expect(agent.GetLabels()[InventoryLabelPrefix+"cpu-virtenabled"]).To(Equal("true"))
		Expect(agent.GetLabels()[InventoryLabelPrefix+"host-manufacturer"]).To(Equal("RedHat"))
		Expect(agent.GetLabels()[InventoryLabelPrefix+"host-productname"]).To(Equal(""))
		Expect(agent.GetLabels()[InventoryLabelPrefix+"host-isvirtual"]).To(Equal("true"))

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
	})

	It("Agent ntp sources, role, bootstrap status", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		srcName := "1.1.1.1"
		srcState := models.SourceStateError
		role := models.HostRoleMaster
		bootStrap := true
		ntpSources := []*models.NtpSource{
			{
				SourceName:  srcName,
				SourceState: srcState,
			},
		}
		ntp, _ := json.Marshal(&ntpSources)
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				ClusterID:  &sId,
				InfraEnvID: infraEnvId,
				Role:       role,
				Bootstrap:  bootStrap,
				NtpSources: string(ntp),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).Times(1)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(agent.Status.NtpSources[0].SourceName).To(Equal(srcName))
		Expect(agent.Status.NtpSources[0].SourceState).To(Equal(srcState))
		Expect(agent.Status.Role).To(Equal(role))
		Expect(agent.Status.Bootstrap).To(Equal(bootStrap))
	})

	It("Agent auto-assign to master role status", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:            &hostId,
				ClusterID:     &sId,
				InfraEnvID:    infraEnvId,
				Role:          models.HostRoleAutoAssign,
				SuggestedRole: models.HostRoleMaster,
				Status:        swag.String(models.HostStatusKnown),
				StatusInfo:    swag.String("Some status info"),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).Times(1)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Message).To(Equal(v1beta1.SyncedOkMsg))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Reason).To(Equal(v1beta1.SyncedOkReason))
		Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition).Status).To(Equal(corev1.ConditionTrue))
		Expect(agent.Status.Role).To(Equal(models.HostRoleMaster))
	})

	It("Agent progress status", func() {
		hostId := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		progress := &models.HostProgressInfo{
			CurrentStage:   models.HostStageConfiguring,
			ProgressInfo:   "some info",
			StageStartedAt: strfmt.DateTime(time.Now()),
			StageUpdatedAt: strfmt.DateTime(time.Now()),
		}
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				ClusterID:  &sId,
				Inventory:  common.GenerateTestDefaultInventory(),
				Status:     swag.String(models.HostStatusKnown),
				StatusInfo: swag.String("Some status info"),
				Progress:   progress,
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(2)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		Expect(c.Create(ctx, host)).To(BeNil())
		result, err := hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent := &v1beta1.Agent{}

		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Status.Progress.ProgressInfo).To(Equal(progress.ProgressInfo))
		Expect(agent.Status.Progress.StageStartTime).NotTo(BeNil())
		Expect(agent.Status.Progress.StageUpdateTime).NotTo(BeNil())

		// Reset progress
		commonHost.Progress = nil
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil)
		result, err = hr.Reconcile(ctx, newHostRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		agent = &v1beta1.Agent{}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Status.Progress.ProgressInfo).To(BeEmpty())
		Expect(agent.Status.Progress.CurrentStage).To(BeEmpty())
		Expect(agent.Status.Progress.StageStartTime).To(BeNil())
		Expect(agent.Status.Progress.StageUpdateTime).To(BeNil())

	})

	It("sets the infraEnv label on an agent", func() {
		hostID := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvName := "infraEnvName"
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostID,
				InfraEnvID: infraEnvId,
			},
		}
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, infraEnvName)

		agent := newAgent(hostID.String(), testNamespace, v1beta1.AgentSpec{})
		agent.OwnerReferences = []metav1.OwnerReference{
			{
				APIVersion: "aiv1beta1.openshift.io/v1beta1",
				Kind:       "InfraEnv",
				Name:       infraEnvName,
				UID:        types.UID(infraEnvId),
			},
		}
		Expect(c.Create(ctx, agent)).To(Succeed())
		infraEnv := &v1beta1.InfraEnv{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "infraEnvName",
				Namespace: testNamespace,
			},
		}
		Expect(c.Create(ctx, infraEnv)).To(Succeed())

		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		newAgent := &v1beta1.Agent{}
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostID.String(),
		}
		By("sets the label when it isn't set")
		Expect(c.Get(ctx, key, newAgent)).To(Succeed())
		Expect(newAgent.GetLabels()[v1beta1.InfraEnvNameLabel]).To(Equal(infraEnvName))

		By("sets the label if it is changed")
		labels := newAgent.GetLabels()
		labels[v1beta1.InfraEnvNameLabel] = "someOtherName"
		newAgent.SetLabels(labels)
		Expect(c.Update(ctx, newAgent)).To(Succeed())

		result, err = hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		newAgent = &v1beta1.Agent{}
		Expect(c.Get(ctx, key, newAgent)).To(Succeed())
		Expect(newAgent.GetLabels()[v1beta1.InfraEnvNameLabel]).To(Equal(infraEnvName))
	})

	It("sets the infraEnv as an owner on an agent", func() {
		hostID := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvName := "infraEnvName"
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostID,
				InfraEnvID: infraEnvId,
			},
		}
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, infraEnvName)

		agent := newAgent(hostID.String(), testNamespace, v1beta1.AgentSpec{})
		Expect(c.Create(ctx, agent)).To(Succeed())
		infraEnv := &v1beta1.InfraEnv{
			TypeMeta: metav1.TypeMeta{
				Kind:       "InfraEnv",
				APIVersion: "aiv1beta1.openshift.io/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "infraEnvName",
				Namespace: testNamespace,
				UID:       types.UID(infraEnvId),
			},
		}
		Expect(c.Create(ctx, infraEnv)).To(Succeed())

		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		newAgent := &v1beta1.Agent{}
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostID.String(),
		}
		By("sets the infraEnv as an owner when it isn't set")
		Expect(c.Get(ctx, key, newAgent)).To(Succeed())
		Expect(newAgent.OwnerReferences).To(HaveLen(1))
		Expect(newAgent.OwnerReferences[0].Kind).To(Equal("InfraEnv"))
		Expect(newAgent.OwnerReferences[0].Name).To(Equal(infraEnvName))
		Expect(newAgent.OwnerReferences[0].UID).To(Equal(infraEnv.GetUID()))

		By("adds the infraenv as an owner even if it's owned")
		newAgent.OwnerReferences = []metav1.OwnerReference{
			{
				APIVersion: "aiv1beta1.openshift.io/v1beta1",
				Kind:       "NotAnInfraEnv",
				Name:       "notAnInfraEnvName",
			},
		}
		Expect(c.Update(ctx, newAgent)).To(Succeed())

		result, err = hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		newAgent = &v1beta1.Agent{}
		Expect(c.Get(ctx, key, newAgent)).To(Succeed())
		Expect(newAgent.OwnerReferences).To(HaveLen(2))
		Expect(newAgent.OwnerReferences[1].Kind).To(Equal("InfraEnv"))
		Expect(newAgent.OwnerReferences[1].Name).To(Equal(infraEnvName))
		Expect(newAgent.OwnerReferences[1].UID).To(Equal(infraEnv.GetUID()))
		Expect(newAgent.OwnerReferences[0].Kind).To(Equal("NotAnInfraEnv"))
		Expect(newAgent.OwnerReferences[0].Name).To(Equal("notAnInfraEnvName"))
	})

	It("sets 'state' annotation in the agent", func() {
		hostID := strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvName := "infraEnvName"
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostID,
				InfraEnvID: infraEnvId,
				Status:     swag.String(models.HostStatusKnown),
			},
		}
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, infraEnvName)

		agent := newAgent(hostID.String(), testNamespace, v1beta1.AgentSpec{})
		Expect(c.Create(ctx, agent)).To(Succeed())

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		updatedAgent := &v1beta1.Agent{}
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostID.String(),
		}

		By("sets 'state' annoation when it isn't set")
		Expect(c.Get(ctx, key, updatedAgent)).To(Succeed())
		Expect(updatedAgent.ObjectMeta.Annotations).To(HaveKey(AgentStateAnnotation))
		Expect(updatedAgent.ObjectMeta.Annotations[AgentStateAnnotation]).To(Equal(models.HostStatusKnown))

		By("updates 'state' annoation if changed")
		// Update Host's status
		commonHost.Host.Status = swag.String(models.HostStatusInstalled)
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()

		// Reconcile Agent
		result, err = hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))
		updatedAgent = &v1beta1.Agent{}
		Expect(c.Get(ctx, key, updatedAgent)).To(Succeed())

		// Ensure 'state' annotation is updated
		Expect(updatedAgent.ObjectMeta.Annotations[AgentStateAnnotation]).To(Equal(models.HostStatusInstalled))
	})
})

type notFoundError struct{}

func (n *notFoundError) Status() metav1.Status {
	return metav1.Status{
		Reason: metav1.StatusReasonNotFound,
	}
}

func (n *notFoundError) Error() string {
	return "Stam"
}

var _ = Describe("Approve CSRs", func() {
	/* Decoded output of PEM formatted client CSR

	Certificate Request:
	    Data:
	        Version: 1 (0x0)
	        Subject: O = system:nodes, CN = system:node:ostest-extraworker-3
	        Subject Public Key Info:
	            Public Key Algorithm: id-ecPublicKey
	                Public-Key: (256 bit)
	                pub:
	                    04:f3:d3:02:4d:a3:b4:33:47:94:54:20:36:e4:e0:
	                    60:53:46:50:33:71:3d:17:2d:a8:d0:c9:c9:22:5d:
	                    08:f1:a3:02:08:06:ec:a6:05:44:57:40:d0:96:18:
	                    b1:d6:08:51:30:00:2f:79:c0:36:47:65:02:6f:c4:
	                    67:52:14:bf:60
	                ASN1 OID: prime256v1
	                NIST CURVE: P-256
	        Attributes:
	            a0:00
	    Signature Algorithm: ecdsa-with-SHA256
	         30:44:02:20:13:06:4d:20:bf:21:d6:e0:9f:e7:fd:5b:e6:58:
	         06:cf:32:2f:3b:63:82:fb:89:d2:f0:99:6a:2b:c2:84:87:84:
	         02:20:59:76:4d:c4:d8:c5:8a:15:22:ee:f7:33:f1:54:4a:3e:
	         72:51:53:6f:c2:17:d2:1c:64:77:30:48:87:58:19:f6
	*/

	x509ClientCsr := `-----BEGIN CERTIFICATE REQUEST-----
MIH8MIGkAgEAMEIxFTATBgNVBAoTDHN5c3RlbTpub2RlczEpMCcGA1UEAxMgc3lz
dGVtOm5vZGU6b3N0ZXN0LWV4dHJhd29ya2VyLTMwWTATBgcqhkjOPQIBBggqhkjO
PQMBBwNCAATz0wJNo7QzR5RUIDbk4GBTRlAzcT0XLajQyckiXQjxowIIBuymBURX
QNCWGLHWCFEwAC95wDZHZQJvxGdSFL9goAAwCgYIKoZIzj0EAwIDRwAwRAIgEwZN
IL8h1uCf5/1b5lgGzzIvO2OC+4nS8JlqK8KEh4QCIFl2TcTYxYoVIu73M/FUSj5y
UVNvwhfSHGR3MEiHWBn2
-----END CERTIFICATE REQUEST-----
`
	/* Decoded output of PEM formatted server CSR

	Certificate Request:
	    Data:
	        Version: 1 (0x0)
	        Subject: O = system:nodes, CN = system:node:ostest-extraworker-3
	        Subject Public Key Info:
	            Public Key Algorithm: id-ecPublicKey
	                Public-Key: (256 bit)
	                pub:
	                    04:04:dc:cd:e4:ae:6f:5c:62:e3:bd:da:89:5e:4c:
	                    20:81:e2:16:ea:31:2b:23:5a:94:22:54:9d:d2:65:
	                    db:aa:1e:17:82:29:1a:53:84:3d:03:13:ae:ca:e3:
	                    c9:7d:13:83:b4:23:84:a3:ac:18:4b:99:38:42:43:
	                    c7:97:6d:37:0c
	                ASN1 OID: prime256v1
	                NIST CURVE: P-256
	        Attributes:
	        Requested Extensions:
	            X509v3 Subject Alternative Name:
	                DNS:ostest-extraworker-3, IP Address:192.168.111.28
	    Signature Algorithm: ecdsa-with-SHA256
	         30:46:02:21:00:c1:fa:af:ae:e3:7e:b6:d8:2d:11:ce:a7:07:
	         e6:9c:52:46:4d:34:f2:ab:ae:bd:bc:ae:49:5e:d3:91:b5:42:
	         aa:02:21:00:a8:a0:3a:01:af:5e:55:4d:5e:4b:44:62:4b:f2:
	         f3:e8:7c:11:b3:69:80:4c:d6:39:16:ba:59:3a:07:4c:dd:c2

	*/
	x509ServerCSR := `-----BEGIN CERTIFICATE REQUEST-----
MIIBNjCB3AIBADBCMRUwEwYDVQQKEwxzeXN0ZW06bm9kZXMxKTAnBgNVBAMTIHN5
c3RlbTpub2RlOm9zdGVzdC1leHRyYXdvcmtlci0zMFkwEwYHKoZIzj0CAQYIKoZI
zj0DAQcDQgAEBNzN5K5vXGLjvdqJXkwggeIW6jErI1qUIlSd0mXbqh4XgikaU4Q9
AxOuyuPJfRODtCOEo6wYS5k4QkPHl203DKA4MDYGCSqGSIb3DQEJDjEpMCcwJQYD
VR0RBB4wHIIUb3N0ZXN0LWV4dHJhd29ya2VyLTOHBMCobxwwCgYIKoZIzj0EAwID
SQAwRgIhAMH6r67jfrbYLRHOpwfmnFJGTTTyq669vK5JXtORtUKqAiEAqKA6Aa9e
VU1eS0RiS/Lz6HwRs2mATNY5FrpZOgdM3cI=
-----END CERTIFICATE REQUEST-----
`
	CommonHostname := "ostest-extraworker-3"
	var (
		c                     client.Client
		hr                    *AgentReconciler
		ctx                   = context.Background()
		mockCtrl              *gomock.Controller
		backEndCluster        *common.Cluster
		hostRequest           ctrl.Request
		agentKey              types.NamespacedName
		hostId                strfmt.UUID
		mockInstallerInternal *bminventory.MockInstallerInternals
		mockClientFactory     *spoke_k8s_client.MockSpokeK8sClientFactory
		commonHost            *common.Host
		db                    *gorm.DB
	)
	newAciWithUserManagedNetworkingNoSNO := func(name, namespace string) *hiveext.AgentClusterInstall {
		return &hiveext.AgentClusterInstall{
			Spec: hiveext.AgentClusterInstallSpec{
				Networking: hiveext.Networking{
					UserManagedNetworking: swag.Bool(true),
				},
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "AgentClusterInstall",
				APIVersion: "hiveextension/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
		}
	}

	newAciNoUserManagedNetworkingNoSNO := func(name, namespace string) *hiveext.AgentClusterInstall {
		return &hiveext.AgentClusterInstall{
			Spec: hiveext.AgentClusterInstallSpec{
				Networking: hiveext.Networking{
					UserManagedNetworking: swag.Bool(false),
				},
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "AgentClusterInstall",
				APIVersion: "hiveextension/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
		}
	}
	newAciBaremetalPlatformNoUMNNoSNO := func(name, namespace string) *hiveext.AgentClusterInstall {
		aci := newAciNoUserManagedNetworkingNoSNO(name, namespace)
		aci.Spec.PlatformType = hiveext.BareMetalPlatformType
		return aci
	}

	newAciNoUserManagedNetworkingWithSNO := func(name, namespace string) *hiveext.AgentClusterInstall {
		return &hiveext.AgentClusterInstall{
			Spec: hiveext.AgentClusterInstallSpec{
				Networking: hiveext.Networking{
					UserManagedNetworking: swag.Bool(false),
				},
				ProvisionRequirements: hiveext.ProvisionRequirements{
					ControlPlaneAgents: 1,
					WorkerAgents:       0,
				},
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "AgentClusterInstall",
				APIVersion: "hiveextension/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
		}
	}

	generateInventory := func() string {
		inventory := &models.Inventory{
			Interfaces: []*models.Interface{
				{
					Name: "eth0",
					IPV4Addresses: []string{
						"192.168.111.28/24",
					},
					IPV6Addresses: []string{
						"1001:db8::10/120",
					},
				},
			},
			Disks: []*models.Disk{
				common.TestDefaultConfig.Disks,
			},
			Routes: common.TestDefaultRouteConfiguration,
		}

		b, err := json.Marshal(inventory)
		Expect(err).To(Not(HaveOccurred()))
		return string(b)
	}

	legacyClientCsrs := func() *certificatesv1.CertificateSigningRequestList {
		return &certificatesv1.CertificateSigningRequestList{
			Items: []certificatesv1.CertificateSigningRequest{
				{
					Spec: certificatesv1.CertificateSigningRequestSpec{
						Request: []byte(x509ClientCsr),
						Usages: []certificatesv1.KeyUsage{
							certificatesv1.UsageDigitalSignature,
							certificatesv1.UsageKeyEncipherment,
							certificatesv1.UsageClientAuth,
						},
						Groups: []string{
							"system:serviceaccounts:openshift-machine-config-operator",
							"system:serviceaccounts",
							"system:authenticated",
						},
						Username: "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper",
					},
				},
			},
		}
	}

	legacyServerCsrs := func() *certificatesv1.CertificateSigningRequestList {
		return &certificatesv1.CertificateSigningRequestList{
			Items: []certificatesv1.CertificateSigningRequest{
				{
					Spec: certificatesv1.CertificateSigningRequestSpec{
						Request: []byte(x509ServerCSR),
						Usages: []certificatesv1.KeyUsage{
							certificatesv1.UsageDigitalSignature,
							certificatesv1.UsageKeyEncipherment,
							certificatesv1.UsageServerAuth,
						},
						Groups: []string{
							"system:authenticated",
							"system:nodes",
						},
						Username: nodeUserPrefix + CommonHostname,
					},
				},
			},
		}
	}

	clientCsrs := func() *certificatesv1.CertificateSigningRequestList {
		return &certificatesv1.CertificateSigningRequestList{
			Items: []certificatesv1.CertificateSigningRequest{
				{
					Spec: certificatesv1.CertificateSigningRequestSpec{
						Request: []byte(x509ClientCsr),
						Usages: []certificatesv1.KeyUsage{
							certificatesv1.UsageDigitalSignature,
							certificatesv1.UsageClientAuth,
						},
						Groups: []string{
							"system:serviceaccounts:openshift-machine-config-operator",
							"system:serviceaccounts",
							"system:authenticated",
						},
						Username: "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper",
					},
				},
			},
		}
	}

	serverCsrs := func() *certificatesv1.CertificateSigningRequestList {
		return &certificatesv1.CertificateSigningRequestList{
			Items: []certificatesv1.CertificateSigningRequest{
				{
					Spec: certificatesv1.CertificateSigningRequestSpec{
						Request: []byte(x509ServerCSR),
						Usages: []certificatesv1.KeyUsage{
							certificatesv1.UsageDigitalSignature,
							certificatesv1.UsageServerAuth,
						},
						Groups: []string{
							"system:authenticated",
							"system:nodes",
						},
						Username: nodeUserPrefix + CommonHostname,
					},
				},
			},
		}
	}

	approveCsrs := func(csrs *certificatesv1.CertificateSigningRequestList) *certificatesv1.CertificateSigningRequestList {
		csrs.Items[0].Status.Conditions = append(csrs.Items[0].Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
			Type:           certificatesv1.CertificateApproved,
			Reason:         "NodeCSRApprove",
			Message:        "This CSR was approved by the assisted-service",
			Status:         corev1.ConditionTrue,
			LastUpdateTime: metav1.Now(),
		})
		return csrs
	}

	approvedClientCsrs := func() *certificatesv1.CertificateSigningRequestList {
		return approveCsrs(clientCsrs())
	}

	approvedServerCsrs := func() *certificatesv1.CertificateSigningRequestList {
		return approveCsrs(serverCsrs())
	}

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).
			WithStatusSubresource(&v1beta1.Agent{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		mockClientFactory = spoke_k8s_client.NewMockSpokeK8sClientFactory(mockCtrl)
		hr = &AgentReconciler{
			Client:                     c,
			Scheme:                     scheme.Scheme,
			Log:                        common.GetTestLog(),
			Installer:                  mockInstallerInternal,
			APIReader:                  c,
			SpokeK8sClientFactory:      mockClientFactory,
			ApproveCsrsRequeueDuration: time.Minute,
			ImageServiceEnabled:        true,
			EnableMetal3:               true,
		}
		sId := strfmt.UUID(uuid.New().String())
		hostId = strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost = &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				ClusterID:  &sId,
				Kind:       swag.String(models.HostKindAddToExistingClusterHost),
				Inventory:  generateInventory(),
				Status:     swag.String(models.HostStatusInstalling),
				Progress: &models.HostProgressInfo{
					CurrentStage: models.HostStageRebooting,
				},
			},
		}
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		agentKey = types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		secretName := fmt.Sprintf(adminKubeConfigStringTemplate, clusterDeployment.Name)
		adminKubeconfigSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: clusterDeployment.Namespace,
			},
			Data: map[string][]byte{
				"kubeconfig": []byte(BASIC_KUBECONFIG),
			},
		}
		Expect(c.Create(ctx, adminKubeconfigSecret)).ShouldNot(HaveOccurred())
		db, _ = common.PrepareTestDB()
	})

	tests := []struct {
		name                           string
		hostname                       string
		createClient                   bool
		node                           *corev1.Node
		nodeError                      error
		csrs                           *certificatesv1.CertificateSigningRequestList
		approvedCSRs                   []v1beta1.CSRInfo
		approveExpected                bool
		hostInitialStage               models.HostStage
		hostInitialStatus              string
		expectedResult                 ctrl.Result
		expectedError                  error
		expectedStatus                 string
		expectedStage                  models.HostStage
		clusterInstall                 *hiveext.AgentClusterInstall
		updateProgressStage            bool
		getNodeCount                   int
		isDay1Host                     bool
		bmhExists                      bool
		spokeMachineExists             bool
		expectMachineLookup            bool
		getDBCluster                   bool
		baremetalWithoutMapiCapability bool
	}{
		{
			name:                "Not day 2 host - do nothing",
			createClient:        false,
			expectedResult:      ctrl.Result{},
			hostInitialStatus:   models.HostStatusInstalling,
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageRebooting,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        0,
			isDay1Host:          true,
		},
		{
			name:                "No matching node - No csrs",
			createClient:        true,
			csrs:                &certificatesv1.CertificateSigningRequestList{},
			nodeError:           &notFoundError{},
			expectedResult:      ctrl.Result{RequeueAfter: time.Minute},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageRebooting,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        1,
		},
		{
			name:         "Do not auto approve CSR for Not ready matching node and UserManagedNetworking is false and BMH exists - should update stage to joined",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			approveExpected: false,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciNoUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			bmhExists:           true,
			spokeMachineExists:  true,
			expectMachineLookup: true,
		},
		{
			name:         "Do not auto approve CSR for ready matching node and UserManagedNetworking is false and BMH exists - should update stage to Done",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			approveExpected:     false,
			expectedResult:      ctrl.Result{},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageDone,
			clusterInstall:      newAciNoUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			bmhExists:           true,
			spokeMachineExists:  true,
			expectMachineLookup: true,
		},
		{
			name:         "Auto approve CSR for ready matching node, UserManagedNetworking is false and BMH doesn't exist",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:                serverCsrs(),
			approveExpected:     true,
			expectedResult:      ctrl.Result{},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageDone,
			clusterInstall:      newAciNoUserManagedNetworkingWithSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			bmhExists:           false,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:         "Do not auto approve CSR for not ready matching node and UserManagedNetworking is false and BMH exists - should update stage to Done",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			approveExpected: false,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciNoUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			bmhExists:           true,
			spokeMachineExists:  true,
			expectMachineLookup: true,
		},
		{
			name:         "Auto approve CSR for baremetal host with MAPI but no Machine API Machine",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:            serverCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciBaremetalPlatformNoUMNNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			getDBCluster:        true,
			bmhExists:           true,
			expectMachineLookup: true,
		},
		{
			name:         "Auto approve CSR for Not ready matching node and UserManagedNetworking is true",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:            serverCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:         "Auto approve CSR for Not ready matching node and UserManagedNetworking is true and BMH exists",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:            serverCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			bmhExists:           true,
			spokeMachineExists:  true,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:         "Auto approve CSR for Not ready matching node and UserManagedNetworking is false for SNO cluster",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:            serverCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciNoUserManagedNetworkingWithSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:         "Auto approve CSR for baremetal host without MAPI",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:            serverCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:                 models.HostStatusInstalling,
			expectedStage:                  models.HostStageJoined,
			clusterInstall:                 newAciBaremetalPlatformNoUMNNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage:            true,
			getNodeCount:                   1,
			getDBCluster:                   true,
			baremetalWithoutMapiCapability: true,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:                "Get node error",
			createClient:        true,
			hostname:            CommonHostname,
			approveExpected:     false,
			nodeError:           errors.New("Stam"),
			expectedError:       errors.New("Stam"),
			expectedResult:      ctrl.Result{RequeueAfter: defaultRequeueAfterOnError},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       "",
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        1,
		},
		{
			name:            "Node not found with server CSR",
			createClient:    true,
			hostname:        CommonHostname,
			csrs:            serverCsrs(),
			approveExpected: false,
			nodeError:       &notFoundError{},
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageRebooting,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        1,
		},
		{
			name:         "approves legacy server CSRs",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:            legacyServerCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:         "Not done Server CSR",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:            serverCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:         "Do not set Agent status to Done if server CSR has not been approved even though Node is ready",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:                approvedClientCsrs(),
			approveExpected:     false,
			expectedResult:      ctrl.Result{RequeueAfter: time.Minute},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciNoUserManagedNetworkingWithSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			bmhExists:           false,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:         "Done Server CSR",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:                serverCsrs(),
			approveExpected:     true,
			expectedResult:      ctrl.Result{},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageDone,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:            "Not approved client CSR",
			createClient:    true,
			hostname:        CommonHostname,
			nodeError:       &notFoundError{},
			csrs:            clientCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageRebooting,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        1,
		},
		{
			name:            "approves legacy client CSRs",
			createClient:    true,
			hostname:        CommonHostname,
			nodeError:       &notFoundError{},
			csrs:            legacyClientCsrs(),
			approveExpected: true,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageRebooting,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        1,
		},
		{
			name:            "Approved client CSR",
			createClient:    true,
			hostname:        CommonHostname,
			nodeError:       &notFoundError{},
			csrs:            approvedClientCsrs(),
			approveExpected: false,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageRebooting,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        1,
		},
		{
			name:         "Approved Server CSR",
			createClient: true,
			hostname:     CommonHostname,
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: CommonHostname,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{},
					Addresses: []corev1.NodeAddress{
						{
							Type:    corev1.NodeInternalIP,
							Address: "192.168.111.28",
						},
					},
				},
			},
			csrs:            approvedServerCsrs(),
			approveExpected: false,
			expectedResult: ctrl.Result{
				RequeueAfter: time.Minute,
			},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageJoined,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: true,
			getNodeCount:        1,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
				{
					Name:       "test-cluster-aci-serving",
					Type:       v1beta1.CSRTypeServing,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:                "Already done",
			createClient:        false,
			hostInitialStage:    models.HostStageDone,
			expectedResult:      ctrl.Result{},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageDone,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        0,
			approvedCSRs: []v1beta1.CSRInfo{
				{
					Name:       "test-cluster-aci-client",
					Type:       v1beta1.CSRTypeClient,
					ApprovedAt: metav1.Now(),
				},
				{
					Name:       "test-cluster-aci-serving",
					Type:       v1beta1.CSRTypeServing,
					ApprovedAt: metav1.Now(),
				},
			},
		},
		{
			name:                "Not rebooting yet - do nothing",
			createClient:        false,
			hostInitialStage:    models.HostStageWritingImageToDisk,
			expectedResult:      ctrl.Result{},
			expectedStatus:      models.HostStatusInstalling,
			expectedStage:       models.HostStageWritingImageToDisk,
			clusterInstall:      newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace),
			updateProgressStage: false,
			getNodeCount:        0,
		},
	}

	for i := range tests {
		t := &tests[i]
		It(t.name, func() {

			Expect(c.Create(ctx, t.clusterInstall)).To(BeNil())

			agentSpec := v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}}
			if t.hostname != "" {
				agentSpec.Hostname = t.hostname
			}
			if t.isDay1Host {
				commonHost.Kind = swag.String(models.HostKindHost)
			}
			host := newAgent(hostId.String(), testNamespace, agentSpec)
			host.Spec.Approved = true
			mockInstallerInternal.EXPECT().UpdateHostApprovedInternal(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(nil)
			if t.hostInitialStage != "" {
				commonHost.Progress.CurrentStage = t.hostInitialStage
			}
			if t.hostInitialStatus != "" {
				commonHost.Status = &t.hostInitialStatus
			}
			if t.updateProgressStage {
				mockInstallerInternal.EXPECT().V2UpdateHostInstallProgressInternal(gomock.Any(), gomock.Any())
			}
			if t.bmhExists {
				bmh := newBMH("testBMH", &bmh_v1alpha1.BareMetalHostSpec{})
				Expect(c.Create(ctx, bmh)).To(Succeed())
				host.ObjectMeta.Labels = make(map[string]string)
				host.ObjectMeta.Labels[AGENT_BMH_LABEL] = bmh.Name
			}
			host.Status.CSRStatus.ApprovedCSRs = t.approvedCSRs
			Expect(c.Create(ctx, host)).To(BeNil())
			if t.createClient {
				mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil)
				if t.expectMachineLookup {
					mockClient.EXPECT().List(gomock.Any(), gomock.AssignableToTypeOf(&machinev1beta1.MachineList{}), gomock.Any()).DoAndReturn(
						func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
							if t.spokeMachineExists {
								list.(*machinev1beta1.MachineList).Items = []machinev1beta1.Machine{{
									ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
										BMH_ANNOTATION: fmt.Sprintf("%s/%s", OPENSHIFT_MACHINE_API_NAMESPACE, "testBMH"),
									}},
								}}
							}
							return nil
						}).MinTimes(1)
				}
				mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(t.node, t.nodeError).Times(t.getNodeCount)
				if t.csrs != nil {
					listCsrsCallCount := 1
					if t.node != nil {
						listCsrsCallCount = 2
					}
					mockClient.EXPECT().ListCsrs(gomock.Any()).Return(t.csrs, nil).Times(listCsrsCallCount)
				}
				if t.approveExpected {
					mockClient.EXPECT().ApproveCsr(gomock.Any(), gomock.Any()).Return(nil)
				}
			}
			if t.getDBCluster {
				mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
			}
			if t.baremetalWithoutMapiCapability {
				installConfig := installcfg.InstallerConfigBaremetal{
					Capabilities: &installcfg.Capabilities{
						BaselineCapabilitySet: configv1.ClusterVersionCapabilitySetNone,
						AdditionalEnabledCapabilities: []configv1.ClusterVersionCapability{
							"baremetal",
						},
					},
				}
				installConfigData, err := json.Marshal(installConfig)
				Expect(err).ToNot(HaveOccurred())
				Expect(db.Model(backEndCluster).Update("install_config_overrides", installConfigData).Error).ShouldNot(HaveOccurred())
			}
			hostRequest = newHostRequest(host)
			result, err := hr.Reconcile(ctx, hostRequest)
			if t.expectedError == nil {
				Expect(err).ToNot(HaveOccurred())
			} else {
				Expect(err).To(HaveOccurred())
			}
			Expect(result).To(Equal(t.expectedResult))

			agent := &v1beta1.Agent{}
			Expect(c.Get(ctx, agentKey, agent)).To(BeNil())
			Expect(agent.Status.DebugInfo.State).To(Equal(t.expectedStatus))
			Expect(agent.Status.Progress.CurrentStage).To(Equal(t.expectedStage))
		})
	}

	It("approves both client and serving CSRs when node exists and both are pending", func() {
		aci := newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace)
		Expect(c.Create(ctx, aci)).To(BeNil())

		agentSpec := v1beta1.AgentSpec{
			ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			Hostname:              CommonHostname,
		}
		host := newAgent(hostId.String(), testNamespace, agentSpec)
		host.Spec.Approved = true
		Expect(c.Create(ctx, host)).To(BeNil())

		mockInstallerInternal.EXPECT().UpdateHostApprovedInternal(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(nil)
		mockInstallerInternal.EXPECT().V2UpdateHostInstallProgressInternal(gomock.Any(), gomock.Any())

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: CommonHostname,
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{
						Type:   corev1.NodeReady,
						Status: corev1.ConditionFalse,
					},
				},
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.111.28",
					},
				},
			},
		}

		bothCsrs := &certificatesv1.CertificateSigningRequestList{
			Items: []certificatesv1.CertificateSigningRequest{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "client-csr"},
					Spec: certificatesv1.CertificateSigningRequestSpec{
						Request: []byte(x509ClientCsr),
						Usages: []certificatesv1.KeyUsage{
							certificatesv1.UsageDigitalSignature,
							certificatesv1.UsageClientAuth,
						},
						Groups: []string{
							"system:serviceaccounts:openshift-machine-config-operator",
							"system:serviceaccounts",
							"system:authenticated",
						},
						Username: "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "server-csr"},
					Spec: certificatesv1.CertificateSigningRequestSpec{
						Request: []byte(x509ServerCSR),
						Usages: []certificatesv1.KeyUsage{
							certificatesv1.UsageDigitalSignature,
							certificatesv1.UsageServerAuth,
						},
						Groups: []string{
							"system:authenticated",
							"system:nodes",
						},
						Username: nodeUserPrefix + CommonHostname,
					},
				},
			},
		}

		mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
		mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil)
		mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(node, nil).Times(1)
		mockClient.EXPECT().ListCsrs(gomock.Any()).Return(bothCsrs, nil).Times(2)
		mockClient.EXPECT().ApproveCsr(gomock.Any(), gomock.Any()).Return(nil).Times(2)

		hostRequest = newHostRequest(host)
		result, err := hr.Reconcile(ctx, hostRequest)
		Expect(err).ToNot(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: time.Minute}))

		agent := &v1beta1.Agent{}
		Expect(c.Get(ctx, agentKey, agent)).To(BeNil())
		Expect(agent.Status.Progress.CurrentStage).To(Equal(models.HostStageJoined))

		var clientCSRApproved, servingCSRApproved bool
		for _, csr := range agent.Status.CSRStatus.ApprovedCSRs {
			if csr.Type == v1beta1.CSRTypeClient {
				clientCSRApproved = true
			}
			if csr.Type == v1beta1.CSRTypeServing {
				servingCSRApproved = true
			}
		}
		Expect(clientCSRApproved).To(BeTrue(), "Client CSR should be tracked as approved")
		Expect(servingCSRApproved).To(BeTrue(), "Serving CSR should be tracked as approved")
	})

	It("tracks client CSR that was already approved by another approver", func() {
		aci := newAciWithUserManagedNetworkingNoSNO("test-cluster-aci", testNamespace)
		Expect(c.Create(ctx, aci)).To(BeNil())

		agentSpec := v1beta1.AgentSpec{
			ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace},
			Hostname:              CommonHostname,
		}
		host := newAgent(hostId.String(), testNamespace, agentSpec)
		host.Spec.Approved = true
		Expect(c.Create(ctx, host)).To(BeNil())

		mockInstallerInternal.EXPECT().UpdateHostApprovedInternal(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(nil)
		mockInstallerInternal.EXPECT().V2UpdateHostInstallProgressInternal(gomock.Any(), gomock.Any())

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: CommonHostname,
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{
						Type:   corev1.NodeReady,
						Status: corev1.ConditionFalse,
					},
				},
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.111.28",
					},
				},
			},
		}

		// Client CSR is already approved (e.g., by HyperShift's CSR approver)
		// Serving CSR is still pending
		preApprovedTime := metav1.NewTime(time.Now().Add(-10 * time.Minute))
		csrsWithClientAlreadyApproved := &certificatesv1.CertificateSigningRequestList{
			Items: []certificatesv1.CertificateSigningRequest{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "client-csr"},
					Spec: certificatesv1.CertificateSigningRequestSpec{
						Request: []byte(x509ClientCsr),
						Usages: []certificatesv1.KeyUsage{
							certificatesv1.UsageDigitalSignature,
							certificatesv1.UsageClientAuth,
						},
						Groups: []string{
							"system:serviceaccounts:openshift-machine-config-operator",
							"system:serviceaccounts",
							"system:authenticated",
						},
						Username: "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper",
					},
					Status: certificatesv1.CertificateSigningRequestStatus{
						Conditions: []certificatesv1.CertificateSigningRequestCondition{
							{
								Type:           certificatesv1.CertificateApproved,
								Status:         corev1.ConditionTrue,
								Reason:         "HyperShiftApproval",
								Message:        "This CSR was approved by HyperShift",
								LastUpdateTime: preApprovedTime,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "server-csr"},
					Spec: certificatesv1.CertificateSigningRequestSpec{
						Request: []byte(x509ServerCSR),
						Usages: []certificatesv1.KeyUsage{
							certificatesv1.UsageDigitalSignature,
							certificatesv1.UsageServerAuth,
						},
						Groups: []string{
							"system:authenticated",
							"system:nodes",
						},
						Username: nodeUserPrefix + CommonHostname,
					},
				},
			},
		}

		mockClient := spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
		mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Return(mockClient, nil)
		mockClient.EXPECT().GetNode(gomock.Any(), gomock.Any()).Return(node, nil).Times(1)
		mockClient.EXPECT().ListCsrs(gomock.Any()).Return(csrsWithClientAlreadyApproved, nil).Times(2)
		// Only serving CSR should be approved (client is already approved)
		mockClient.EXPECT().ApproveCsr(gomock.Any(), gomock.Any()).Return(nil).Times(1)

		beforeReconcile := time.Now()
		hostRequest = newHostRequest(host)
		result, err := hr.Reconcile(ctx, hostRequest)
		Expect(err).ToNot(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: time.Minute}))

		agent := &v1beta1.Agent{}
		Expect(c.Get(ctx, agentKey, agent)).To(BeNil())
		Expect(agent.Status.Progress.CurrentStage).To(Equal(models.HostStageJoined))

		// Both CSRs should be tracked with correct timestamps
		for _, csr := range agent.Status.CSRStatus.ApprovedCSRs {
			if csr.Type == v1beta1.CSRTypeClient {
				Expect(csr.ApprovedAt.Time).To(BeTemporally("~", preApprovedTime.Time, time.Second), "Pre-approved CSR should have original approval time")
			}
			if csr.Type == v1beta1.CSRTypeServing {
				Expect(csr.ApprovedAt.Time).To(BeTemporally("~", beforeReconcile, time.Second), "Newly approved CSR should have recent timestamp")
			}
		}
		Expect(agent.Status.CSRStatus.ApprovedCSRs).To(HaveLen(2), "Both CSRs should be tracked")
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})
})

var _ = Describe("TestConditions", func() {
	var (
		c                     client.Client
		hr                    *AgentReconciler
		ctx                   = context.Background()
		mockCtrl              *gomock.Controller
		backEndCluster        *common.Cluster
		hostRequest           ctrl.Request
		agentKey              types.NamespacedName
		hostId                strfmt.UUID
		mockInstallerInternal *bminventory.MockInstallerInternals
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).
			WithStatusSubresource(&v1beta1.Agent{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		hr = &AgentReconciler{
			Client:              c,
			ImageServiceEnabled: true,
			EnableMetal3:        true,
			Scheme:              scheme.Scheme,
			Log:                 common.GetTestLog(),
			Installer:           mockInstallerInternal,
		}
		sId := strfmt.UUID(uuid.New().String())
		hostId = strfmt.UUID(uuid.New().String())
		infraEnvId := strfmt.UUID(uuid.New().String())
		commonHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				ClusterID:  &sId,
				Inventory:  common.GenerateTestDefaultInventory(),
			},
		}
		backEndCluster = &common.Cluster{Cluster: models.Cluster{
			ID: &sId,
			Hosts: []*models.Host{
				&commonHost.Host,
			}}}
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(commonHost, nil).AnyTimes()
		agentKey = types.NamespacedName{
			Namespace: testNamespace,
			Name:      hostId.String(),
		}
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, "infraEnvName")
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	tests := []struct {
		name           string
		hostStatus     string
		hostApproved   bool
		statusInfo     string
		validationInfo string
		conditions     []conditionsv1.Condition
	}{
		{
			name:           "PendingForInput",
			hostStatus:     models.HostStatusPendingForInput,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking1\",\"status\":\"failure\",\"message\":\"Host check1 is not OK\"},{\"id\":\"checking2\",\"status\":\"success\",\"message\":\"Host check2 is OK\"},{\"id\":\"checking3\",\"status\":\"failure\",\"message\":\"Host check3 is not OK\"},{\"id\":\"checking4\",\"status\":\"pending\",\"message\":\"Host check4 is pending\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentNotReadyMsg,
					Reason:  v1beta1.AgentNotReadyReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsUserPendingMsg + " Host check1 is not OK,Host check3 is not OK,Host check4 is pending",
					Reason:  v1beta1.ValidationsUserPendingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "Insufficient",
			hostStatus:     models.HostStatusInsufficient,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking1\",\"status\":\"failure\",\"message\":\"Host check1 is not OK\"},{\"id\":\"checking2\",\"status\":\"success\",\"message\":\"Host check2 is OK\"},{\"id\":\"checking3\",\"status\":\"failure\",\"message\":\"Host check3 is not OK\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentNotReadyMsg,
					Reason:  v1beta1.AgentNotReadyReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsFailingMsg + " Host check1 is not OK,Host check3 is not OK",
					Reason:  v1beta1.ValidationsFailingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "InsufficientUnbound",
			hostStatus:     models.HostStatusInsufficientUnbound,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking1\",\"status\":\"failure\",\"message\":\"Host check1 is not OK\"},{\"id\":\"checking2\",\"status\":\"success\",\"message\":\"Host check2 is OK\"},{\"id\":\"checking3\",\"status\":\"failure\",\"message\":\"Host check3 is not OK\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentNotReadyMsg,
					Reason:  v1beta1.AgentNotReadyReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsFailingMsg + " Host check1 is not OK,Host check3 is not OK",
					Reason:  v1beta1.ValidationsFailingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.UnboundMsg,
					Reason:  v1beta1.UnboundReason,
					Status:  corev1.ConditionFalse,
				},
			},
		},
		{
			name:           "Known",
			hostStatus:     models.HostStatusKnown,
			hostApproved:   true,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentReadyMsg,
					Reason:  v1beta1.AgentReadyReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "KnownUnbound",
			hostStatus:     models.HostStatusKnownUnbound,
			hostApproved:   true,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentReadyMsg,
					Reason:  v1beta1.AgentReadyReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.UnboundMsg,
					Reason:  v1beta1.UnboundReason,
					Status:  corev1.ConditionFalse,
				},
			},
		},
		{
			name:           "Known",
			hostStatus:     models.HostStatusKnown,
			hostApproved:   false,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentIsNotApprovedMsg,
					Reason:  v1beta1.AgentIsNotApprovedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "Installed day2",
			hostStatus:     models.HostStatusAddedToExistingCluster,
			statusInfo:     "Done",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentInstallationStoppedMsg,
					Reason:  v1beta1.AgentInstallationStoppedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstalledMsg + " Done",
					Reason:  v1beta1.InstalledReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "Installed",
			hostStatus:     models.HostStatusInstalled,
			statusInfo:     "Done",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentInstallationStoppedMsg,
					Reason:  v1beta1.AgentInstallationStoppedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstalledMsg + " Done",
					Reason:  v1beta1.InstalledReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "Installing",
			hostStatus:     models.HostStatusInstalling,
			statusInfo:     "Joined",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentAlreadyInstallingMsg,
					Reason:  v1beta1.AgentAlreadyInstallingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationInProgressMsg + " Joined",
					Reason:  v1beta1.InstallationInProgressReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "Error",
			hostStatus:     models.HostStatusError,
			statusInfo:     "Done",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentInstallationStoppedMsg,
					Reason:  v1beta1.AgentInstallationStoppedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationFailedMsg + " Done",
					Reason:  v1beta1.InstallationFailedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "Discovering",
			hostStatus:     models.HostStatusDiscovering,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentNotReadyMsg,
					Reason:  v1beta1.AgentNotReadyReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "DiscoveringUnbound",
			hostStatus:     models.HostStatusDiscoveringUnbound,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentNotReadyMsg,
					Reason:  v1beta1.AgentNotReadyReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.UnboundMsg,
					Reason:  v1beta1.UnboundReason,
					Status:  corev1.ConditionFalse,
				},
			},
		},
		{
			name:           "Disconnected",
			hostStatus:     models.HostStatusDisconnected,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentNotReadyMsg,
					Reason:  v1beta1.AgentNotReadyReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentDisonnectedMsg,
					Reason:  v1beta1.AgentDisconnectedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BoundMsg,
					Reason:  v1beta1.BoundReason,
					Status:  corev1.ConditionTrue,
				},
			},
		},
		{
			name:           "Binding",
			hostStatus:     models.HostStatusBinding,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.BindingMsg,
					Reason:  v1beta1.BindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.BindingMsg,
					Reason:  v1beta1.BindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.BindingMsg,
					Reason:  v1beta1.BindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.BindingMsg,
					Reason:  v1beta1.BindingReason,
					Status:  corev1.ConditionFalse,
				},
			},
		},
		{
			name:           "Unbinding",
			hostStatus:     models.HostStatusUnbinding,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.UnbindingMsg,
					Reason:  v1beta1.UnbindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.UnbindingMsg,
					Reason:  v1beta1.UnbindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.UnbindingMsg,
					Reason:  v1beta1.UnbindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.UnbindingMsg,
					Reason:  v1beta1.UnbindingReason,
					Status:  corev1.ConditionFalse,
				},
			},
		},
		{
			name:           "Unbinding Pending User Action",
			hostStatus:     models.HostStatusUnbindingPendingUserAction,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.UnbindingMsg,
					Reason:  v1beta1.UnbindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentConnectedMsg,
					Reason:  v1beta1.AgentConnectedReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.UnbindingMsg,
					Reason:  v1beta1.UnbindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.UnbindingMsg,
					Reason:  v1beta1.UnbindingReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.UnbindingPendingUserActionMsg,
					Reason:  v1beta1.UnbindingPendingUserActionReason,
					Status:  corev1.ConditionFalse,
				},
			},
		},
		{
			name:           "DisconnectedUnbound",
			hostStatus:     models.HostStatusDisconnectedUnbound,
			statusInfo:     "",
			validationInfo: "{\"some-check\":[{\"id\":\"checking\",\"status\":\"success\",\"message\":\"Host is checked\"}]}",
			conditions: []conditionsv1.Condition{
				{
					Type:    v1beta1.RequirementsMetCondition,
					Message: v1beta1.AgentNotReadyMsg,
					Reason:  v1beta1.AgentNotReadyReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ConnectedCondition,
					Message: v1beta1.AgentDisonnectedMsg,
					Reason:  v1beta1.AgentDisconnectedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.InstalledCondition,
					Message: v1beta1.InstallationNotStartedMsg,
					Reason:  v1beta1.InstallationNotStartedReason,
					Status:  corev1.ConditionFalse,
				},
				{
					Type:    v1beta1.ValidatedCondition,
					Message: v1beta1.AgentValidationsPassingMsg,
					Reason:  v1beta1.ValidationsPassingReason,
					Status:  corev1.ConditionTrue,
				},
				{
					Type:    v1beta1.BoundCondition,
					Message: v1beta1.UnboundMsg,
					Reason:  v1beta1.UnboundReason,
					Status:  corev1.ConditionFalse,
				},
			},
		},
	}
	for i := range tests {
		t := tests[i]
		It(t.name, func() {
			backEndCluster.Hosts[0].Status = swag.String(t.hostStatus)
			backEndCluster.Hosts[0].StatusInfo = swag.String(t.statusInfo)
			backEndCluster.Hosts[0].ValidationsInfo = t.validationInfo

			host := newAgent(hostId.String(), testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
			if t.hostApproved {
				host.Spec.Approved = true
				mockInstallerInternal.EXPECT().UpdateHostApprovedInternal(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(nil)
			}
			Expect(c.Create(ctx, host)).To(BeNil())

			hostRequest = newHostRequest(host)
			result, err := hr.Reconcile(ctx, hostRequest)
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			agent := &v1beta1.Agent{}
			agent.Spec.Approved = true
			Expect(c.Get(ctx, agentKey, agent)).To(BeNil())
			for _, cond := range t.conditions {
				Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, cond.Type).Message).To(Equal(cond.Message))
				Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, cond.Type).Reason).To(Equal(cond.Reason))
				Expect(conditionsv1.FindStatusCondition(agent.Status.Conditions, cond.Type).Status).To(Equal(cond.Status))
			}
			Expect(agent.Status.DebugInfo.State).To(Equal(t.hostStatus))
			Expect(agent.Status.DebugInfo.StateInfo).To(Equal(t.statusInfo))
		})
	}
})

var _ = Describe("spokeKubeClient", func() {
	var (
		clusterName       = "test-cluster"
		adminSecretName   = "admin-secret"
		ctx               = context.Background()
		c                 client.Client
		cdSpec            hivev1.ClusterDeploymentSpec
		hr                *AgentReconciler
		mockCtrl          *gomock.Controller
		mockClientFactory *spoke_k8s_client.MockSpokeK8sClientFactory
		ref               *v1beta1.ClusterReference
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).
			WithStatusSubresource(&v1beta1.Agent{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockClientFactory = spoke_k8s_client.NewMockSpokeK8sClientFactory(mockCtrl)
		hr = &AgentReconciler{
			Client:                c,
			Log:                   common.GetTestLog(),
			APIReader:             c,
			SpokeK8sClientFactory: mockClientFactory,
			ImageServiceEnabled:   true,
			EnableMetal3:          true,
		}
		cdSpec = hivev1.ClusterDeploymentSpec{
			ClusterName:     clusterName,
			ClusterMetadata: &hivev1.ClusterMetadata{},
		}
		ref = &v1beta1.ClusterReference{
			Name:      clusterName,
			Namespace: testNamespace,
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("uses the cluster deployment secret ref when the cluster deployment exists", func() {
		cdSpec.ClusterMetadata = &hivev1.ClusterMetadata{
			AdminKubeconfigSecretRef: corev1.LocalObjectReference{
				Name: adminSecretName,
			},
		}
		cd := newClusterDeployment(clusterName, testNamespace, cdSpec)
		Expect(c.Create(ctx, cd)).To(Succeed())

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      adminSecretName,
				Namespace: testNamespace,
			},
		}
		Expect(c.Create(ctx, secret)).To(Succeed())

		mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Do(
			func(_ *hivev1.ClusterDeployment, s *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, error) {
				Expect(s.Name).To(Equal(adminSecretName))
				return nil, nil
			},
		)

		_, err := hr.spokeKubeClient(ctx, ref)
		Expect(err).NotTo(HaveOccurred())
	})

	It("fails when the secret referenced in cluster deployment doesn't exist", func() {
		cdSpec.ClusterMetadata = &hivev1.ClusterMetadata{
			AdminKubeconfigSecretRef: corev1.LocalObjectReference{
				Name: adminSecretName,
			},
		}

		cd := newClusterDeployment(clusterName, testNamespace, cdSpec)
		Expect(c.Create(ctx, cd)).To(Succeed())

		_, err := hr.spokeKubeClient(ctx, ref)
		Expect(err).To(HaveOccurred())
	})

	It("uses the kubeconfig template format when the cluster deployment is missing", func() {
		secretName := fmt.Sprintf(adminKubeConfigStringTemplate, clusterName)
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: testNamespace,
			},
		}
		Expect(c.Create(ctx, secret)).To(Succeed())

		mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.Any()).Do(
			func(_ *hivev1.ClusterDeployment, s *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, error) {
				Expect(s.Name).To(Equal(secretName))
				return nil, nil
			},
		)

		_, err := hr.spokeKubeClient(ctx, ref)
		Expect(err).NotTo(HaveOccurred())
	})

})

var _ = Describe("handleAgentFinalizer", func() {
	var (
		r                     *AgentReconciler
		ctx                   = context.Background()
		mockCtrl              *gomock.Controller
		mockClient            *MockK8sClient
		mockInstallerInternal *bminventory.MockInstallerInternals
		mockClientFactory     *spoke_k8s_client.MockSpokeK8sClientFactory
		agent                 *v1beta1.Agent
		agentHostname         = "host.example.com"
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockClient = NewMockK8sClient(mockCtrl)
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		mockClientFactory = spoke_k8s_client.NewMockSpokeK8sClientFactory(mockCtrl)

		r = &AgentReconciler{
			Client:                mockClient,
			APIReader:             mockClient,
			Scheme:                scheme.Scheme,
			Log:                   common.GetTestLog(),
			Installer:             mockInstallerInternal,
			SpokeK8sClientFactory: mockClientFactory,
			ImageServiceEnabled:   true,
			EnableMetal3:          true,
		}

		agent = &v1beta1.Agent{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "host",
				Namespace: testNamespace,
				Labels: map[string]string{
					v1beta1.InfraEnvNameLabel: "infraenvName",
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "aiv1beta1.agent.openshift.io",
						Kind:       "InfraEnv",
						Name:       "infraenvName",
					},
				},
			},
			Spec: v1beta1.AgentSpec{
				Hostname: agentHostname,
				ClusterDeploymentName: &v1beta1.ClusterReference{
					Name:      "cluster",
					Namespace: testNamespace,
				},
			},
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("adds the finalizer if it doesn't exist", func() {
		mockClient.EXPECT().Update(ctx, gomock.AssignableToTypeOf(&v1beta1.Agent{})).DoAndReturn(
			func(_ context.Context, updatedAgent *v1beta1.Agent, _ ...client.UpdateOption) error {
				Expect(updatedAgent.GetFinalizers()).To(ContainElement(AgentFinalizerName))
				return nil
			},
		)

		res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
		Expect(err).To(BeNil())
		Expect(res).NotTo(BeNil())
		Expect(res.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes
	})

	It("returns nil when the finalizer already exists", func() {
		agent.ObjectMeta.Finalizers = []string{AgentFinalizerName}
		res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
		Expect(res).To(BeNil())
		Expect(err).To(BeNil())
	})

	It("returns an empty result if the finalizer is not set and the agent is being deleted", func() {
		now := metav1.Now()
		agent.ObjectMeta.DeletionTimestamp = &now
		res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
		Expect(err).To(BeNil())
		Expect(res).NotTo(BeNil())
	})

	Context("agent is being deleted with the finalizer set", func() {
		expectAgentFinalizerRemoved := func() {
			mockClient.EXPECT().Update(ctx, gomock.AssignableToTypeOf(&v1beta1.Agent{})).DoAndReturn(
				func(_ context.Context, updatedAgent *v1beta1.Agent, _ ...client.UpdateOption) error {
					Expect(updatedAgent.GetFinalizers()).NotTo(ContainElement(AgentFinalizerName))
					return nil
				},
			)
		}

		expectHostRemoved := func() {
			hostID := strfmt.UUID(uuid.New().String())
			infraEnvID := strfmt.UUID(uuid.New().String())
			host := &common.Host{
				Host: models.Host{
					ID:         &hostID,
					InfraEnvID: infraEnvID,
				},
			}
			key := types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name}
			mockInstallerInternal.EXPECT().GetHostByKubeKey(key).Return(host, nil)
			params := installer.V2DeregisterHostParams{InfraEnvID: infraEnvID, HostID: hostID}
			mockInstallerInternal.EXPECT().V2DeregisterHostInternal(ctx, params, bminventory.NonInteractive).Return(nil)
		}

		BeforeEach(func() {
			now := metav1.Now()
			agent.ObjectMeta.DeletionTimestamp = &now
			agent.ObjectMeta.Finalizers = []string{AgentFinalizerName}
			agent.Status.Progress.CurrentStage = models.HostStageDone
			expectHostRemoved()
			expectAgentFinalizerRemoved()
		})

		It("doesn't fail when the agent is not bound", func() {
			agent.Spec.ClusterDeploymentName = nil

			res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
			Expect(err).To(BeNil())
			Expect(res).NotTo(BeNil())
		})

		It("doesn't remove the node when the cluster deployment is being deleted", func() {
			cdKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, cdKey, gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).DoAndReturn(
				func(_ context.Context, key client.ObjectKey, cd *hivev1.ClusterDeployment, _ ...client.GetOption) error {
					now := metav1.Now()
					cd.ObjectMeta.DeletionTimestamp = &now
					return nil
				},
			).AnyTimes()
			infraEnvKey := types.NamespacedName{Name: "infraenvName", Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, infraEnvKey, gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).Return(nil).AnyTimes()

			res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
			Expect(err).To(BeNil())
			Expect(res).NotTo(BeNil())
		})

		It("doesn't remove the node when the cluster deployment has been deleted", func() {
			cdKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			notFoundError := k8serrors.NewNotFound(schema.GroupResource{Group: "hive.openshift.io", Resource: "ClusterDeployment"}, cdKey.Name)
			mockClient.EXPECT().Get(ctx, cdKey, gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).Return(notFoundError).AnyTimes()

			infraEnvKey := types.NamespacedName{Name: "infraenvName", Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, infraEnvKey, gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).Return(nil).AnyTimes()

			res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
			Expect(err).To(BeNil())
			Expect(res).NotTo(BeNil())
		})

		It("doesn't remove the node when the agent cluster install has been deleted", func() {
			cdKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, cdKey, gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).DoAndReturn(
				func(_ context.Context, key client.ObjectKey, cd *hivev1.ClusterDeployment, _ ...client.GetOption) error {
					cd.ObjectMeta.Name = agent.Spec.ClusterDeploymentName.Name
					cd.ObjectMeta.Namespace = testNamespace
					cd.Spec.ClusterInstallRef = &hivev1.ClusterInstallLocalReference{
						Group:   hiveext.Group,
						Kind:    "AgentClusterInstall",
						Name:    cd.Name,
						Version: hiveext.Version,
					}
					return nil
				},
			).AnyTimes()

			aciKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			notFoundError := k8serrors.NewNotFound(schema.GroupResource{Group: hiveext.Group, Resource: "AgentClusterInstall"}, aciKey.Name)
			mockClient.EXPECT().Get(ctx, aciKey, gomock.AssignableToTypeOf(&hiveext.AgentClusterInstall{})).Return(notFoundError).AnyTimes()

			infraEnvKey := types.NamespacedName{Name: "infraenvName", Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, infraEnvKey, gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).Return(nil).AnyTimes()

			res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
			Expect(err).To(BeNil())
			Expect(res).NotTo(BeNil())
		})

		It("doesn't remove the node when the agent cluster install is being deleted", func() {
			cdKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, cdKey, gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).DoAndReturn(
				func(_ context.Context, key client.ObjectKey, cd *hivev1.ClusterDeployment, _ ...client.GetOption) error {
					cd.ObjectMeta.Name = agent.Spec.ClusterDeploymentName.Name
					cd.ObjectMeta.Namespace = testNamespace
					cd.Spec.ClusterInstallRef = &hivev1.ClusterInstallLocalReference{
						Group:   hiveext.Group,
						Kind:    "AgentClusterInstall",
						Name:    cd.Name,
						Version: hiveext.Version,
					}
					return nil
				},
			).AnyTimes()

			aciKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, aciKey, gomock.AssignableToTypeOf(&hiveext.AgentClusterInstall{})).DoAndReturn(
				func(_ context.Context, key client.ObjectKey, aci *hiveext.AgentClusterInstall, _ ...client.GetOption) error {
					now := metav1.Now()
					aci.ObjectMeta.DeletionTimestamp = &now
					return nil
				},
			).AnyTimes()

			infraEnvKey := types.NamespacedName{Name: "infraenvName", Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, infraEnvKey, gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).Return(nil).AnyTimes()

			res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
			Expect(err).To(BeNil())
			Expect(res).NotTo(BeNil())
		})
		It("doesn't remove the node when the infraenv is being deleted", func() {
			cdKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, cdKey, gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).DoAndReturn(
				func(_ context.Context, key client.ObjectKey, cd *hivev1.ClusterDeployment, _ ...client.GetOption) error {
					cd.ObjectMeta.Name = agent.Spec.ClusterDeploymentName.Name
					cd.ObjectMeta.Namespace = testNamespace
					cd.Spec.ClusterInstallRef = &hivev1.ClusterInstallLocalReference{
						Group:   hiveext.Group,
						Kind:    "AgentClusterInstall",
						Name:    cd.Name,
						Version: hiveext.Version,
					}
					return nil
				},
			).AnyTimes()

			aciKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, aciKey, gomock.AssignableToTypeOf(&hiveext.AgentClusterInstall{})).Return(nil).AnyTimes()

			infraEnvKey := types.NamespacedName{Name: "infraenvName", Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, infraEnvKey, gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).DoAndReturn(
				func(_ context.Context, key client.ObjectKey, infraEnv *v1beta1.InfraEnv, _ ...client.GetOption) error {
					now := metav1.Now()
					infraEnv.ObjectMeta.DeletionTimestamp = &now
					return nil
				},
			).AnyTimes()

			res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
			Expect(err).To(BeNil())
			Expect(res).NotTo(BeNil())
		})
		It("doesn't remove the node when the agent is not installed", func() {
			agent.Status.Progress.CurrentStage = models.HostStageInstalling
			cdKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, cdKey, gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).DoAndReturn(
				func(_ context.Context, key client.ObjectKey, cd *hivev1.ClusterDeployment, _ ...client.GetOption) error {
					cd.ObjectMeta.Name = agent.Spec.ClusterDeploymentName.Name
					cd.ObjectMeta.Namespace = testNamespace
					cd.Spec.ClusterInstallRef = &hivev1.ClusterInstallLocalReference{
						Group:   hiveext.Group,
						Kind:    "AgentClusterInstall",
						Name:    cd.Name,
						Version: hiveext.Version,
					}
					return nil
				},
			).AnyTimes()

			aciKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, aciKey, gomock.AssignableToTypeOf(&hiveext.AgentClusterInstall{})).Return(nil).AnyTimes()

			infraEnvKey := types.NamespacedName{Name: "infraenvName", Namespace: testNamespace}
			mockClient.EXPECT().Get(ctx, infraEnvKey, gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).DoAndReturn(
				func(_ context.Context, key client.ObjectKey, infraEnv *v1beta1.InfraEnv, _ ...client.GetOption) error {
					infraEnv.ObjectMeta.Name = "infraenvName"
					infraEnv.ObjectMeta.Namespace = testNamespace
					return nil
				},
			).AnyTimes()
			res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
			Expect(err).To(BeNil())
			Expect(res).NotTo(BeNil())
		})

		Context("with a fake spoke client", func() {
			var (
				fakeSpokeClient spoke_k8s_client.SpokeK8sClient
			)

			mockSpokeClient := func() {
				cdKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
				mockClient.EXPECT().Get(ctx, cdKey, gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).DoAndReturn(
					func(_ context.Context, key client.ObjectKey, cd *hivev1.ClusterDeployment, _ ...client.GetOption) error {
						cd.ObjectMeta.Name = agent.Spec.ClusterDeploymentName.Name
						cd.ObjectMeta.Namespace = testNamespace
						cd.Spec.ClusterInstallRef = &hivev1.ClusterInstallLocalReference{
							Group:   hiveext.Group,
							Kind:    "AgentClusterInstall",
							Name:    cd.Name,
							Version: hiveext.Version,
						}
						cd.Spec.ClusterMetadata = &hivev1.ClusterMetadata{
							AdminKubeconfigSecretRef: corev1.LocalObjectReference{Name: "clusterKubeConfig"},
						}
						return nil
					},
				).AnyTimes()

				aciKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
				mockClient.EXPECT().Get(ctx, aciKey, gomock.AssignableToTypeOf(&hiveext.AgentClusterInstall{})).Return(nil).AnyTimes()

				infraEnvKey := types.NamespacedName{Name: "infraenvName", Namespace: testNamespace}
				mockClient.EXPECT().Get(ctx, infraEnvKey, gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).Return(nil).AnyTimes()

				secretKey := types.NamespacedName{Name: "clusterKubeConfig", Namespace: testNamespace}
				mockClient.EXPECT().Get(ctx, secretKey, gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
					func(_ context.Context, key client.ObjectKey, secret *corev1.Secret, _ ...client.GetOption) error {
						secret.ObjectMeta.Labels = map[string]string{
							BackupLabel:        "true",
							WatchResourceLabel: "true",
						}
						secret.Data = map[string][]byte{"kubeconfig": []byte("definitely_a_kubeconfig")}
						return nil
					},
				).AnyTimes()

				mockClientFactory.EXPECT().CreateFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
					func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, error) {
						Expect(secret.Data["kubeconfig"]).To(Equal([]byte("definitely_a_kubeconfig")))
						return fakeSpokeClient, nil
					},
				).AnyTimes()
			}

			BeforeEach(func() {
				agent.Status.Progress.CurrentStage = models.HostStageDone
				schemes := GetKubeClientSchemes()
				fakeClient := fakeclient.NewClientBuilder().WithScheme(schemes).Build()
				fakeSpokeClient = fakeSpokeK8sClient{Client: fakeClient}
				mockSpokeClient()
			})

			It("removes a node with no machine", func() {
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: agentHostname}}
				Expect(fakeSpokeClient.Create(ctx, node)).To(Succeed())

				res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
				Expect(err).To(BeNil())
				Expect(res).NotTo(BeNil())

				err = fakeSpokeClient.Get(ctx, client.ObjectKey{Name: agentHostname}, &corev1.Node{})
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("removes a node in the middle of Agent installation because CSRs are approved", func() {
				agent.Status.Progress.CurrentStage = models.HostStageInstalling
				agent.Status.CSRStatus.ApprovedCSRs = []v1beta1.CSRInfo{
					{
						Name:       "csr-host-serving",
						Type:       v1beta1.CSRTypeServing,
						ApprovedAt: metav1.Now(),
					},
				}
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: agentHostname}}
				Expect(fakeSpokeClient.Create(ctx, node)).To(Succeed())

				res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
				Expect(err).To(BeNil())
				Expect(res).NotTo(BeNil())

				err = fakeSpokeClient.Get(ctx, client.ObjectKey{Name: agentHostname}, &corev1.Node{})
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("removes a BMH in the middle of Agent installation because BMH is created", func() {
				agent.Status.Progress.CurrentStage = models.HostStageInstalling
				agent.ObjectMeta.Labels[AGENT_BMH_LABEL] = agentHostname
				bmhKey := types.NamespacedName{Name: agentHostname, Namespace: testNamespace}
				mockClient.EXPECT().Get(ctx, bmhKey, gomock.AssignableToTypeOf(&bmh_v1alpha1.BareMetalHost{})).DoAndReturn(
					func(_ context.Context, key client.ObjectKey, bmh *bmh_v1alpha1.BareMetalHost, _ ...client.GetOption) error {
						bmh.ObjectMeta.Name = agentHostname
						bmh.ObjectMeta.Namespace = testNamespace
						bmh.Annotations = map[string]string{
							BMH_SPOKE_CREATED_ANNOTATION: "true",
						}
						return nil
					},
				).AnyTimes()

				bmh := &bmh_v1alpha1.BareMetalHost{ObjectMeta: metav1.ObjectMeta{Name: agentHostname}}
				bmh.Annotations = map[string]string{
					BMH_SPOKE_CREATED_ANNOTATION: "true",
				}
				Expect(fakeSpokeClient.Create(ctx, bmh)).To(Succeed())

				res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
				Expect(err).To(BeNil())
				Expect(res).NotTo(BeNil())

				err = fakeSpokeClient.Get(ctx, bmhKey, &bmh_v1alpha1.BareMetalHost{})
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("removes a node with an invalid machine annotation", func() {
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        agentHostname,
						Annotations: map[string]string{"machine.openshift.io/machine": "namewithoutaslash"},
					},
				}
				Expect(fakeSpokeClient.Create(ctx, node)).To(Succeed())

				res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
				Expect(err).To(BeNil())
				Expect(res).NotTo(BeNil())

				err = fakeSpokeClient.Get(ctx, client.ObjectKey{Name: agentHostname}, &corev1.Node{})
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("removes a node referencing a missing machine", func() {
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        agentHostname,
						Annotations: map[string]string{"machine.openshift.io/machine": "openshift-machine-api/machine0"},
					},
				}
				Expect(fakeSpokeClient.Create(ctx, node)).To(Succeed())

				res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
				Expect(err).To(BeNil())
				Expect(res).NotTo(BeNil())

				err = fakeSpokeClient.Get(ctx, client.ObjectKey{Name: agentHostname}, &corev1.Node{})
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("removes a machine without a machineset label", func() {
				machineNSName := client.ObjectKey{
					Name:      "machine0",
					Namespace: "openshift-machine-api",
				}
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        agentHostname,
						Annotations: map[string]string{"machine.openshift.io/machine": machineNSName.String()},
					},
				}
				Expect(fakeSpokeClient.Create(ctx, node)).To(Succeed())

				machine := &machinev1beta1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      machineNSName.Name,
						Namespace: machineNSName.Namespace,
					},
				}
				Expect(fakeSpokeClient.Create(ctx, machine)).To(Succeed())

				res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
				Expect(err).To(BeNil())
				Expect(res).NotTo(BeNil())

				err = fakeSpokeClient.Get(ctx, machineNSName, &machinev1beta1.Machine{})
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("removes a machine referencing a missing machineset", func() {
				machineNSName := client.ObjectKey{
					Name:      "machine0",
					Namespace: "openshift-machine-api",
				}
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        agentHostname,
						Annotations: map[string]string{"machine.openshift.io/machine": machineNSName.String()},
					},
				}
				Expect(fakeSpokeClient.Create(ctx, node)).To(Succeed())

				machine := &machinev1beta1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      machineNSName.Name,
						Namespace: machineNSName.Namespace,
						Labels:    map[string]string{"machine.openshift.io/cluster-api-machineset": "machineset0"},
					},
				}
				Expect(fakeSpokeClient.Create(ctx, machine)).To(Succeed())

				res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
				Expect(err).To(BeNil())
				Expect(res).NotTo(BeNil())

				err = fakeSpokeClient.Get(ctx, machineNSName, &machinev1beta1.Machine{})
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("annotates a machine and machineset for autoscaling and removes the BMH", func() {
				bmhNSName := client.ObjectKey{
					Name:      "host0",
					Namespace: "openshift-machine-api",
				}
				bmh := &bmh_v1alpha1.BareMetalHost{
					ObjectMeta: metav1.ObjectMeta{
						Name:      bmhNSName.Name,
						Namespace: bmhNSName.Namespace,
					},
				}
				Expect(fakeSpokeClient.Create(ctx, bmh)).To(Succeed())

				machineNSName := client.ObjectKey{
					Name:      "machine0",
					Namespace: "openshift-machine-api",
				}
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        agentHostname,
						Annotations: map[string]string{"machine.openshift.io/machine": machineNSName.String()},
					},
				}
				Expect(fakeSpokeClient.Create(ctx, node)).To(Succeed())

				machineSetNSName := client.ObjectKey{
					Name:      "machineset0",
					Namespace: machineNSName.Namespace,
				}
				machine := &machinev1beta1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:        machineNSName.Name,
						Namespace:   machineNSName.Namespace,
						Labels:      map[string]string{"machine.openshift.io/cluster-api-machineset": machineSetNSName.Name},
						Annotations: map[string]string{"metal3.io/BareMetalHost": bmhNSName.String()},
					},
				}
				Expect(fakeSpokeClient.Create(ctx, machine)).To(Succeed())

				machineSet := &machinev1beta1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      machineSetNSName.Name,
						Namespace: machineSetNSName.Namespace,
					},
					Spec: machinev1beta1.MachineSetSpec{
						Selector: metav1.LabelSelector{MatchLabels: machine.Labels},
					},
				}
				Expect(fakeSpokeClient.Create(ctx, machineSet)).To(Succeed())

				res, err := r.handleAgentFinalizer(ctx, common.GetTestLog(), agent)
				Expect(err).To(BeNil())
				Expect(res).NotTo(BeNil())

				Expect(fakeSpokeClient.Get(ctx, machineNSName, machine)).To(Succeed())
				Expect(fakeSpokeClient.Get(ctx, machineSetNSName, machineSet)).To(Succeed())

				Expect(machine.Annotations).To(HaveKey("machine.openshift.io/delete-machine"))
				Expect(machine.Annotations).To(HaveKey("machine.openshift.io/exclude-node-draining"))
				Expect(machineSet.Annotations).To(HaveKey("metal3.io/autoscale-to-hosts"))

				err = fakeSpokeClient.Get(ctx, bmhNSName, &bmh_v1alpha1.BareMetalHost{})
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})
		})
	})
})

var _ = Describe("Restore Host - Reconcile an Agent with missing Host", func() {
	var (
		c                     client.Client
		hr                    *AgentReconciler
		ctx                   = context.Background()
		mockCtrl              *gomock.Controller
		mockInstallerInternal *bminventory.MockInstallerInternals
		sId                   strfmt.UUID
		backEndCluster        *common.Cluster
		mockClientFactory     *spoke_k8s_client.MockSpokeK8sClientFactory
		agentImage            = "registry.example.com/assisted-installer/agent:latest"
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).
			WithStatusSubresource(&v1beta1.Agent{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		mockClientFactory = spoke_k8s_client.NewMockSpokeK8sClientFactory(mockCtrl)

		hr = &AgentReconciler{
			Client:                c,
			APIReader:             c,
			Scheme:                scheme.Scheme,
			Log:                   common.GetTestLog(),
			Installer:             mockInstallerInternal,
			SpokeK8sClientFactory: mockClientFactory,
			AgentContainerImage:   agentImage,
			ImageServiceEnabled:   true,
			EnableMetal3:          true,
		}
		sId = strfmt.UUID(uuid.New().String())
		backEndCluster = &common.Cluster{Cluster: models.Cluster{ID: &sId}}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("should restore Host by bound Agent", func() {
		// Create ClusterDeployment
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		// Create Agent
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel:  "infraEnvName",
			AgentLabelHostManufacturer: "RedHat",
		}
		agent.ObjectMeta.Annotations = map[string]string{
			AgentStateAnnotation: models.HostStatusInstalled,
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		// Mock InfraEnv
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		clusterId := *backEndCluster.ID
		backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterId, ID: &infraEnvId}}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

		// Mock that no existing host is found (checks composite key: ID + InfraEnvID)
		mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(nil, gorm.ErrRecordNotFound).Times(1)

		// Create Host
		host, err := createNewHost(agent, &clusterId, infraEnvId)
		Expect(err).To(BeNil())
		mockInstallerInternal.EXPECT().CreateHostInKubeKeyNamespace(gomock.Any(), infraEnvKey, host).Return(nil).Times(1)

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeue}))

		// Ensure the Agent exists
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "agent",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.ObjectMeta.DeletionTimestamp.IsZero()).To(BeTrue())
	})

	It("should restore Host by unbound Agent", func() {
		// Create Agent
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{})
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel:  "infraEnvName",
			AgentLabelHostManufacturer: "RedHat",
		}
		agent.ObjectMeta.Annotations = map[string]string{
			AgentStateAnnotation: models.HostStatusInstalled,
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		// Mock InfraEnv
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvId}}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

		// Mock that no existing host is found (checks composite key: ID + InfraEnvID)
		mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(nil, gorm.ErrRecordNotFound).Times(1)

		// Create Host
		host, err := createNewHost(agent, nil, infraEnvId)
		Expect(err).To(BeNil())
		mockInstallerInternal.EXPECT().CreateHostInKubeKeyNamespace(gomock.Any(), infraEnvKey, host).Return(nil).Times(1)

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeue}))

		// Ensure the Agent exists
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "agent",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.ObjectMeta.DeletionTimestamp.IsZero()).To(BeTrue())
	})

	It("should restore Host with missing state", func() {
		// Create ClusterDeployment
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		// Create Agent
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(1)
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel:  "infraEnvName",
			AgentLabelHostManufacturer: "RedHat",
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		// Mock InfraEnv
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		clusterId := *backEndCluster.ID
		backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterId, ID: &infraEnvId}}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

		// Mock that no existing host is found
		mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(nil, gorm.ErrRecordNotFound).Times(1)

		// Create Host
		host, err := createNewHost(agent, &clusterId, infraEnvId)
		Expect(err).To(BeNil())
		Expect(host.Status).To(Equal(swag.String(models.HostStatusKnown)))
		mockInstallerInternal.EXPECT().CreateHostInKubeKeyNamespace(gomock.Any(), infraEnvKey, host).Return(nil).Times(1)

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeue}))

		// Ensure the Agent exists
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "agent",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.ObjectMeta.DeletionTimestamp.IsZero()).To(BeTrue())
	})

	It("should restore Host with missing validationsInfo", func() {
		// Create Validations Info
		validationInfoKey := "some-check"
		var validationInfoId = "checking1"

		validationInfo := common_api.ValidationsStatus{
			validationInfoKey: common_api.ValidationResults{
				{
					ID:      validationInfoId,
					Status:  "success",
					Message: "check1 is okay",
				},
			},
		}
		var bytesValidationInfo []byte
		var err error
		bytesValidationInfo, err = json.Marshal(validationInfo)
		Expect(err).To(BeNil())
		stringifiedValidationInfo := string(bytesValidationInfo)

		// Create ClusterDeployment
		clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
		Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

		// Create Agent
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).Times(2)
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel:  "infraEnvName",
			AgentLabelHostManufacturer: "RedHat",
		}
		agent.ObjectMeta.Annotations = map[string]string{
			AgentValidationsInfoAnnotation: stringifiedValidationInfo,
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		// Mock InfraEnv
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		clusterId := *backEndCluster.ID
		backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterId, ID: &infraEnvId}}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

		// Mock that no existing host is found
		mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(nil, gorm.ErrRecordNotFound).Times(1)

		// Create Host
		host, err := createNewHost(agent, &clusterId, infraEnvId)
		Expect(err).To(BeNil())
		Expect(host.Status).To(Equal(swag.String(models.HostStatusKnown)))
		mockInstallerInternal.EXPECT().CreateHostInKubeKeyNamespace(gomock.Any(), infraEnvKey, host).Return(nil).Times(1)
		dbHost := common.Host{Host: *host}

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeue}))

		// Ensure the Agent exists
		key := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "agent",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.ObjectMeta.DeletionTimestamp.IsZero()).To(BeTrue())

		// Reconcile Agent again to set the status
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(&dbHost, nil).Times(1)
		allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, infraEnvKey.Name)
		result, err = hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		// Ensure the Agent exists
		key = types.NamespacedName{
			Namespace: testNamespace,
			Name:      "agent",
		}
		Expect(c.Get(ctx, key, agent)).To(BeNil())
		Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		Expect(agent.Status.ValidationsInfo[validationInfoKey]).ToNot(BeNil())
		Expect(len(agent.Status.ValidationsInfo[validationInfoKey])).To(Equal(1))
		Expect(agent.Status.ValidationsInfo[validationInfoKey][0].ID).To(Equal(validationInfoId))
	})

	It("should fail if the associated Cluster is missing", func() {
		// Create Agent
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: "clusterDeployment", Namespace: testNamespace}})
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel: "infraEnvName",
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		// Mock InfraEnv
		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		clusterId := *backEndCluster.ID
		backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterId, ID: &infraEnvId}}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).ToNot(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		Expect(errors.Is(err, gorm.ErrRecordNotFound)).Should(Equal(true))
	})

	It("should fail if the InfraEnv is missing", func() {
		// Create Agent
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{})
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel: "infraEnvName",
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		// Mock missing InfraEnv
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(nil, gorm.ErrRecordNotFound).Times(1)

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).ToNot(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
		Expect(errors.Is(err, gorm.ErrRecordNotFound)).Should(Equal(true))
	})

	It("should fail if the InfraEnv label is missing from Agent", func() {
		// Create Agent
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{})
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		Expect(c.Create(ctx, agent)).To(BeNil())

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).ToNot(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeueAfterOnError}))
	})
	Context("Agent Stage", func() {
		It("should restore the Agent's stage if it's valid", func() {
			// Create ClusterDeployment
			clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

			// Create Agent
			agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}})
			mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).AnyTimes()
			agent.ObjectMeta.Labels = map[string]string{
				v1beta1.InfraEnvNameLabel:  "infraEnvName",
				AgentLabelHostManufacturer: "RedHat",
			}
			agent.ObjectMeta.Annotations = map[string]string{
				AgentCurrentStageAnnotation: string(models.HostStageDone),
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			// Mock InfraEnv
			infraEnvId := strfmt.UUID(uuid.New().String())
			infraEnvKey := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "infraEnvName",
			}
			clusterId := *backEndCluster.ID
			backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterId, ID: &infraEnvId}}
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

			// Mock that no existing host is found
			mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(nil, gorm.ErrRecordNotFound).Times(1)

			// Create Host
			host, err := createNewHost(agent, &clusterId, infraEnvId)
			Expect(err).To(BeNil())
			Expect(host.Progress.CurrentStage).To(Equal(models.HostStageDone))
			mockInstallerInternal.EXPECT().CreateHostInKubeKeyNamespace(gomock.Any(), infraEnvKey, gomock.Any()).Return(nil).Times(1)

			// Reconcile Agent
			result, err := hr.Reconcile(ctx, newHostRequest(agent))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeue}))

			// Ensure the Agent exists
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "agent",
			}
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(agent.ObjectMeta.DeletionTimestamp.IsZero()).To(BeTrue())
			// Reconcile Agent again to get a status update
			mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(&common.Host{Host: *host}, nil).Times(1)
			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, infraEnvKey.Name)

			result, err = hr.Reconcile(ctx, newHostRequest(agent))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(agent.Status.Progress.CurrentStage).To(Equal(models.HostStageDone))
		})
		It("should not restore the Agent's stage if it's invalid", func() {
			// Create ClusterDeployment
			clusterDeployment := newClusterDeployment("clusterDeployment", testNamespace, getDefaultClusterDeploymentSpec("clusterDeployment-test", "test-cluster-aci", "pull-secret"))
			Expect(c.Create(ctx, clusterDeployment)).To(BeNil())

			// Create Agent
			agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{ClusterDeploymentName: &v1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}})
			mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(backEndCluster, nil).AnyTimes()
			agent.ObjectMeta.Labels = map[string]string{
				v1beta1.InfraEnvNameLabel:  "infraEnvName",
				AgentLabelHostManufacturer: "RedHat",
			}
			agent.ObjectMeta.Annotations = map[string]string{
				AgentCurrentStageAnnotation: "invalid-stage",
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			// Mock InfraEnv
			infraEnvId := strfmt.UUID(uuid.New().String())
			infraEnvKey := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "infraEnvName",
			}
			clusterId := *backEndCluster.ID
			backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ClusterID: clusterId, ID: &infraEnvId}}
			mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

			// Mock that no existing host is found
			mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(nil, gorm.ErrRecordNotFound).Times(1)

			// Create Host
			host, err := createNewHost(agent, &clusterId, infraEnvId)
			Expect(err).To(BeNil())
			Expect(host.Progress).To(BeNil())
			mockInstallerInternal.EXPECT().CreateHostInKubeKeyNamespace(gomock.Any(), infraEnvKey, gomock.Any()).Return(nil).Times(1)

			// Reconcile Agent
			result, err := hr.Reconcile(ctx, newHostRequest(agent))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeue}))

			// Ensure the Agent exists
			key := types.NamespacedName{
				Namespace: testNamespace,
				Name:      "agent",
			}
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(agent.ObjectMeta.DeletionTimestamp.IsZero()).To(BeTrue())
			Expect(agent.Status.Progress.CurrentStage).To(BeEmpty())
			// Reconcile Agent again to get a status update
			mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(&common.Host{Host: *host}, nil).Times(1)
			allowGetInfraEnvInternal(mockInstallerInternal, infraEnvId, infraEnvKey.Name)

			result, err = hr.Reconcile(ctx, newHostRequest(agent))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(c.Get(ctx, key, agent)).To(BeNil())
			Expect(agent.Status.Progress.CurrentStage).To(BeEmpty())
		})
	})

	It("should report error when Agent is recreated in different namespace", func() {
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{})
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel: "infraEnvName",
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvId}}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

		hostId := strfmt.UUID(agent.Name)
		existingHost := &common.Host{
			Host: models.Host{
				ID:         &hostId,
				InfraEnvID: infraEnvId,
				Status:     swag.String(models.HostStatusKnown),
			},
			KubeKeyNamespace: "other-namespace",
		}

		// Host not found in namespace
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		// Check for host by composite key (ID, InfraEnvID) - conflict detected
		mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(existingHost, nil).Times(1)

		// Reconcile Agent - should handle conflict via status condition, not error
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).ToNot(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{})) // User error, no requeue

		// Verify Agent status condition is set
		agent = &v1beta1.Agent{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "agent", Namespace: testNamespace}, agent)).To(BeNil())
		specSyncedCond := conditionsv1.FindStatusCondition(agent.Status.Conditions, v1beta1.SpecSyncedCondition)
		Expect(specSyncedCond).ToNot(BeNil())
		Expect(specSyncedCond.Status).To(Equal(corev1.ConditionFalse))
		Expect(specSyncedCond.Message).To(ContainSubstring("namespace: other-namespace"))
	})

	It("should create new host if no existing host found", func() {
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{})
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel: "infraEnvName",
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvId}}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

		// Host not found in namespace
		mockInstallerInternal.EXPECT().GetHostByKubeKey(gomock.Any()).Return(nil, gorm.ErrRecordNotFound).Times(1)
		// Check for host by composite key (ID, InfraEnvID) - not found
		mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(nil, gorm.ErrRecordNotFound).Times(1)
		// Create new host
		mockInstallerInternal.EXPECT().CreateHostInKubeKeyNamespace(gomock.Any(), infraEnvKey, gomock.Any()).Return(nil).Times(1)

		// Reconcile Agent
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeue}))
	})

	It("should recreate host after soft-delete by validating composite key and passing correct namespace to CreateHostInKubeKeyNamespace", func() {
		agent := newAgent("agent", testNamespace, v1beta1.AgentSpec{})
		agent.ObjectMeta.Labels = map[string]string{
			v1beta1.InfraEnvNameLabel: "infraEnvName",
		}
		Expect(c.Create(ctx, agent)).To(BeNil())

		infraEnvId := strfmt.UUID(uuid.New().String())
		infraEnvKey := types.NamespacedName{
			Namespace: testNamespace,
			Name:      "infraEnvName",
		}
		backendInfraEnv := &common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnvId}}
		mockInstallerInternal.EXPECT().GetInfraEnvByKubeKey(infraEnvKey).Return(backendInfraEnv, nil).Times(1)

		// Host not found in namespace (soft-deleted)
		agentKey := types.NamespacedName{Name: agent.Name, Namespace: testNamespace}
		mockInstallerInternal.EXPECT().GetHostByKubeKey(agentKey).Return(nil, gorm.ErrRecordNotFound).Times(1)
		// Check for non-deleted host by composite key - not found (confirms soft-deletion)
		mockInstallerInternal.EXPECT().GetCommonHostInternal(gomock.Any(), infraEnvId.String(), agent.Name).Return(nil, gorm.ErrRecordNotFound).Times(1)
		// CreateHostInKubeKeyNamespace will delete soft-deleted host and create new one
		mockInstallerInternal.EXPECT().CreateHostInKubeKeyNamespace(
			gomock.Any(),
			gomock.Eq(infraEnvKey),
			gomock.Any(),
		).DoAndReturn(func(ctx context.Context, kubeKey types.NamespacedName, host *models.Host) error {
			// Validate host argument has expected ID (agent.Name) and InfraEnvID
			Expect(host.ID.String()).To(Equal(agent.Name), "host ID should match agent name")
			Expect(host.InfraEnvID.String()).To(Equal(infraEnvId.String()), "host InfraEnvID should match infraEnv ID")
			return nil
		}).Times(1)

		// Reconcile Agent - should succeed
		result, err := hr.Reconcile(ctx, newHostRequest(agent))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{RequeueAfter: defaultRequeue}))

		// Verify Agent was created successfully
		agent = &v1beta1.Agent{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "agent", Namespace: testNamespace}, agent)).To(BeNil())
	})
})

var _ = Describe("createNewHost", func() {
	var (
		agent                 *v1beta1.Agent
		clusterID, infraEnvID strfmt.UUID
	)

	BeforeEach(func() {
		agent = newAgent("agent", testNamespace, v1beta1.AgentSpec{})
		clusterID = strfmt.UUID(uuid.New().String())
		infraEnvID = strfmt.UUID(uuid.New().String())
	})

	It("all properties exist", func() {
		agent.ObjectMeta.Annotations = map[string]string{
			AgentStateAnnotation:     models.HostStatusInstalled,
			AgentInventoryAnnotation: "{\"disks\":null,\"gpus\":null,\"interfaces\":null,\"routes\":null,\"system_vendor\":{\"manufacturer\":\"RedHat\"}}",
		}
		agent.ObjectMeta.Labels = map[string]string{
			AgentLabelHostManufacturer: "RedHat",
		}

		host, err := createNewHost(agent, &clusterID, infraEnvID)
		Expect(err).To(BeNil())

		Expect(host.RegisteredAt).To(Equal(strfmt.DateTime(agent.CreationTimestamp.Time)))
		Expect(host.CheckedInAt).To(Equal(strfmt.DateTime(agent.CreationTimestamp.Time)))
		Expect(host.Role).To(Equal(agent.Spec.Role))
		Expect(host.SuggestedRole).To(Equal(agent.Spec.Role))
		Expect(host.ClusterID).To(Equal(&clusterID))
		Expect(host.InfraEnvID).To(Equal(infraEnvID))
		Expect(host.Status).To(Equal(swag.String(models.HostStatusInstalled)))

		hostInventory := models.Inventory{}
		hostInventory.SystemVendor = &models.SystemVendor{}
		hostInventory.SystemVendor.Manufacturer = "RedHat"
		inventory, err := json.Marshal(hostInventory)
		Expect(err).To(BeNil())
		Expect(host.Inventory).To(Equal(string(inventory)))
	})

	It("missing inventory annotation", func() {
		host, err := createNewHost(agent, &clusterID, infraEnvID)
		Expect(err).To(BeNil())

		Expect(err).To(BeNil())
		Expect(host.Inventory).To(BeEmpty())
	})

	It("missing state annotation - bound", func() {
		host, err := createNewHost(agent, &clusterID, infraEnvID)
		Expect(err).To(BeNil())
		Expect(host.Status).To(Equal(swag.String(models.HostStatusKnown)))
	})

	It("missing state annotation - unbound", func() {
		host, err := createNewHost(agent, nil, infraEnvID)
		Expect(err).To(BeNil())
		Expect(host.Status).To(Equal(swag.String(models.HostStatusKnownUnbound)))
	})

	It("missing clusterID", func() {
		host, err := createNewHost(agent, nil, infraEnvID)
		Expect(err).To(BeNil())
		Expect(host.ClusterID).To(BeNil())
	})
})
