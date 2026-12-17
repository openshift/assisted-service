package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/ginkgo/extensions/table"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	hiveext "github.com/openshift/assisted-service/api/hiveextension/v1beta1"
	"github.com/openshift/assisted-service/api/v1beta1"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/installcfg"
	"github.com/openshift/assisted-service/internal/spoke_k8s_client"
	"github.com/openshift/assisted-service/models"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/kubectl/pkg/drain"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var BASIC_KUBECONFIG = `test`

var TEST_CA_CERT = `-----BEGIN CERTIFICATE-----
MIIB+jCCAWOgAwIBAgIUHYXgAzuMB1SPO/O2h3zc9jdzXlAwDQYJKoZIhvcNAQEL
BQAwDzENMAsGA1UEAwwEdGVzdDAeFw0yNjA0MjgxOTIwMTdaFw0zNjA0MjUxOTIw
MTdaMA8xDTALBgNVBAMMBHRlc3QwgZ8wDQYJKoZIhvcNAQEBBQADgY0AMIGJAoGB
AK9FjzHGW5YZ9bXlVztSZ3hwYmwgSJ+urFfxuxQXm5NxPArYTy0mtEbaVbQmWTGs
lXhPswGQjVQp2ZIfglN8G2nI4HydJB/+bkyYGCe7uUyaVm3ABASvkAfyEdjMrrGl
CpScyvga3sMZoMeIHYqX/xWnhOHkL5WxTuffqrMFwefPAgMBAAGjUzBRMB0GA1Ud
DgQWBBRiuYDtIHWKyqm+ZReN8tBHC/JumzAfBgNVHSMEGDAWgBRiuYDtIHWKyqm+
ZReN8tBHC/JumzAPBgNVHRMBAf8EBTADAQH/MA0GCSqGSIb3DQEBCwUAA4GBAHUo
tC8kB7HiXFUnpKxYmAsPs8ogTJxJR0CqDAukihAcBFcdK9w3J1x5KRY1LXQq6PCw
RrLG4Jd2y9q40rXRUMaLKo9zZPWBSNtK8203EARzTpGtTe4ePN4ZPzMaCLLSE/v5
P/lWAhXmWgP6xArUj0X22q1QzH4n0BJ6BX1weGRT
-----END CERTIFICATE-----`

var TEST_CA_CERT_2 = `-----BEGIN CERTIFICATE-----
MIIBSDCB76ADAgECAgEBMAoGCCqGSM49BAMCMBQxEjAQBgNVBAMTCXRlc3QtY2Et
MjAeFw0yNjA0MjgxOTI0MjVaFw0zNjA0MjUxOTI0MjVaMBQxEjAQBgNVBAMTCXRl
c3QtY2EtMjBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABJ4JUfGt4Z+/RMLTBj+7
8vjSpIARRNRoKnFSYxFT4QDAzPBuFiI4hS99OOc2wuOW/1HD4jD4VVz5TZdfkSW2
rbejMjAwMA8GA1UdEwEB/wQFMAMBAf8wHQYDVR0OBBYEFBUX/GK82/Lfgb4aE2rr
BKYRGM3LMAoGCCqGSM49BAMCA0gAMEUCIEng94ZWndeZxx8XvpXkKbYAsv56NKbi
wR4QNmTniFNDAiEA6bV/XiJ9jEiHZyxO5qC9KhM80qK0EY480XUhoaLVJ+U=
-----END CERTIFICATE-----`

var _ = Describe("bmac reconcile", func() {
	var (
		c                     client.Client
		bmhr                  *BMACReconciler
		ctx                   = context.Background()
		mockCtrl              *gomock.Controller
		mockInstallerInternal *bminventory.MockInstallerInternals
	)

	BeforeEach(func() {
		schemes := GetKubeClientSchemes()
		c = fakeclient.NewClientBuilder().WithScheme(schemes).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		bmhr = &BMACReconciler{
			Client:               c,
			APIReader:            c,
			Scheme:               scheme.Scheme,
			Log:                  common.GetTestLog(),
			spokeClient:          fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
			ConvergedFlowEnabled: false,
			PauseProvisionedBMHs: true,
			Installer:            mockInstallerInternal,
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("with no labels the finalizer should not be set", func() {
		host := newBMH("bmh-reconcile", &bmh_v1alpha1.BareMetalHostSpec{})
		Expect(c.Create(ctx, host)).To(BeNil())

		result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
		Expect(err).To(BeNil())
		Expect(result).To(Equal(ctrl.Result{}))

		key := types.NamespacedName{Name: host.Name, Namespace: host.Namespace}
		Expect(c.Get(ctx, key, host)).To(Succeed())
		Expect(host.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME))
	})

	Describe("queue bmh request for agent", func() {
		var host *bmh_v1alpha1.BareMetalHost
		var agent *v1beta1.Agent
		var infraEnv *v1beta1.InfraEnv

		BeforeEach(func() {
			macStr := "12-34-56-78-9A-BC"
			agent = newAgent("bmac-agent", testNamespace, v1beta1.AgentSpec{})
			agent.Status.Inventory = v1beta1.HostInventory{
				ReportTime: &metav1.Time{Time: time.Now()},
				Memory: v1beta1.HostMemory{
					PhysicalBytes: 2,
				},
				Interfaces: []v1beta1.HostInterface{
					{
						Name: "eth0",
						IPV4Addresses: []string{
							"1.2.3.4",
						},
						IPV6Addresses: []string{
							"1001:db8::10/120",
						},
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
			host = newBMH("bmh-reconcile", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: macStr})
			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = "testInfraEnv"
			host.ObjectMeta.Labels = labels
			host.Status.Provisioning.State = bmh_v1alpha1.StateReady
			Expect(c.Create(ctx, host)).To(BeNil())

		})

		AfterEach(func() {
			Expect(c.Delete(ctx, host)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, agent)).ShouldNot(HaveOccurred())
		})

		Context("findBMHByAgent, when both agent and bmh exist,", func() {
			It("should return the agent if their MAC address matches", func() {
				result, err := bmhr.findBMHByAgent(context.Background(), agent)
				Expect(err).To(BeNil())
				Expect(result).To(Equal(host))
			})

			It("should return nil if there is no match", func() {
				agent = newAgent("bmac-agent-no-MAC", testNamespace, v1beta1.AgentSpec{})
				Expect(c.Create(ctx, agent)).To(BeNil())

				result, err := bmhr.findBMHByAgent(context.Background(), agent)
				Expect(err).To(BeNil())
				Expect(result).To(BeNil())
			})
		})

		Context("mapInfraEnvToBMH, when an InfraEnv event is received", func() {
			expectedRequest := func(host *bmh_v1alpha1.BareMetalHost) reconcile.Request {
				return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: host.Namespace, Name: host.Name}}
			}

			It("should enqueue the BMH if the label matches the InfraEnv name", func() {
				requests := bmhr.mapInfraEnvToBMH(context.Background(), infraEnv)
				Expect(requests).To(ContainElement(expectedRequest(host)), "should enqueue the BMH if the label matches the InfraEnv name")
			})

			It("should not require the InfraEnv object to exist in the store (e.g. a delete event)", func() {
				deletedEnv := newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
				// Deliberately not created in the fake store, mimics a delete event.
				requests := bmhr.mapInfraEnvToBMH(context.Background(), deletedEnv)
				Expect(requests).To(ContainElement(expectedRequest(host)), "should not require the InfraEnv object to exist in the store (e.g. a delete event)")
			})

			It("should enqueue BMHs even when the InfraEnv is terminating and has no image URL", func() {
				terminatingEnv := newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
				now := metav1.Now()
				terminatingEnv.DeletionTimestamp = &now
				terminatingEnv.Status = v1beta1.InfraEnvStatus{}
				requests := bmhr.mapInfraEnvToBMH(context.Background(), terminatingEnv)
				Expect(requests).To(ContainElement(expectedRequest(host)), "should enqueue BMHs even when the InfraEnv is terminating and has no image URL")
			})

			It("should enqueue BMHs even when the BMH image already matches the InfraEnv", func() {
				syncedEnv := newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
				syncedEnv.Status = v1beta1.InfraEnvStatus{ISODownloadURL: "https://iso.example.com/discovery.iso"}
				Expect(c.Get(ctx, types.NamespacedName{Namespace: host.Namespace, Name: host.Name}, host)).To(Succeed(), "should enqueue BMHs even when the BMH image already matches the InfraEnv")
				host.Spec.Image = &bmh_v1alpha1.Image{URL: "https://iso.example.com/discovery.iso"}
				Expect(c.Update(ctx, host)).To(Succeed(), "should enqueue BMHs even when the BMH image already matches the InfraEnv")
				requests := bmhr.mapInfraEnvToBMH(context.Background(), syncedEnv)
				Expect(requests).To(ContainElement(expectedRequest(host)), "should enqueue BMHs even when the BMH image already matches the InfraEnv")
			})

			It("returns an empty slice when the List fails", func() {
				failBMH := &listFailingClient{Client: c, failBMHList: true}
				failingBmhr := &BMACReconciler{
					Client:               failBMH,
					APIReader:            c,
					Scheme:               scheme.Scheme,
					Log:                  common.GetTestLog(),
					ConvergedFlowEnabled: true,
					PauseProvisionedBMHs: true,
					Installer:            mockInstallerInternal,
				}
				requests := failingBmhr.mapInfraEnvToBMH(context.Background(), infraEnv)
				Expect(requests).ToNot(BeNil(), "returns an empty slice when the List fails")
				Expect(requests).To(BeEmpty(), "returns an empty slice when the List fails")
			})

			It("should return no requests if there is no match", func() {
				noMatchEnv := newInfraEnvImage("no-reference-pointing-at-me", testNamespace, v1beta1.InfraEnvSpec{})

				requests := bmhr.mapInfraEnvToBMH(context.Background(), noMatchEnv)
				Expect(requests).To(BeEmpty(), "should return no requests if there is no match")
			})

			It("should not enqueue BMHs from another namespace", func() {
				otherHost := newBMH("bmh-other-namespace", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "22-33-44-55-66-77"})
				otherHost.ObjectMeta.Namespace = "other-namespace"
				otherHost.ObjectMeta.Labels = map[string]string{BMH_INFRA_ENV_LABEL: "testInfraEnv"}
				otherHost.ObjectMeta.Finalizers = []string{"other-namespace/keep"}
				Expect(c.Create(ctx, otherHost)).To(BeNil(), "should not enqueue BMHs from another namespace")
				defer func() {
					Expect(c.Delete(ctx, otherHost)).To(Succeed(), "should not enqueue BMHs from another namespace")
				}()

				requests := bmhr.mapInfraEnvToBMH(context.Background(), infraEnv)
				Expect(requests).To(ContainElement(expectedRequest(host)), "should not enqueue BMHs from another namespace")
				for _, req := range requests {
					Expect(req.Namespace).ToNot(Equal("other-namespace"), "should not enqueue BMHs from another namespace")
				}
			})
		})
	})

	Describe("queue bmh request for cluster deployment", func() {
		var bmh *bmh_v1alpha1.BareMetalHost
		var agentCluster1 *v1beta1.Agent
		var agentCluster2 *v1beta1.Agent
		var clusterDeployment1 *hivev1.ClusterDeployment
		var clusterDeployment2 *hivev1.ClusterDeployment
		cluster1Name := "test-cluster"
		cluster2Name := "test-cluster2"
		macStr := "12-34-56-78-9A-BC"
		bmhName := "bmh-reconcile"

		BeforeEach(func() {
			creationTime1, err := time.Parse(time.RFC3339, "2021-05-04T00:00:00.000Z")
			Expect(err).To(Succeed())
			agentCluster1 = newAgentWithClusterReference("bmac-agent", testNamespace, "1.2.3.4", "1001:db8::10/120", macStr, cluster1Name, bmhName, creationTime1)
			Expect(c.Create(ctx, agentCluster1)).To(Succeed())

			agentCluster2 = newAgentWithClusterReference("bmac-agent2", testNamespace, "1.2.3.6", "1001:db8::11/120", "12-34-56-78-9A-BD", cluster2Name, bmhName, creationTime1)
			Expect(c.Create(ctx, agentCluster2)).To(Succeed())

			pullSecretName := "pull-secret"
			defaultClusterSpec1 := getDefaultClusterDeploymentSpec(cluster1Name, "test-cluster-aci", pullSecretName)
			clusterDeployment1 = newClusterDeployment(cluster1Name, testNamespace, defaultClusterSpec1)
			Expect(c.Create(ctx, clusterDeployment1)).To(Succeed())
			defaultClusterSpec2 := getDefaultClusterDeploymentSpec(cluster2Name, "test-cluster-aci", pullSecretName)
			clusterDeployment2 = newClusterDeployment(cluster2Name, testNamespace, defaultClusterSpec2)
			Expect(c.Create(ctx, clusterDeployment2)).To(Succeed())

			bmh = newBMH(bmhName, &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: macStr})
			Expect(c.Create(ctx, bmh)).To(Succeed())
		})

		Context("findAgentsByClusterDeployment, when both cluster deployment and agents exist", func() {
			It("should return the agent matching cluster deployment name", func() {
				agents := bmhr.findAgentsByClusterDeployment(context.Background(), clusterDeployment1)
				Expect(len(agents)).To(Equal(1))
				Expect(agents[0].ObjectMeta.Name).To(Equal(agentCluster1.ObjectMeta.Name))

				agents = bmhr.findAgentsByClusterDeployment(context.Background(), clusterDeployment2)
				Expect(len(agents)).To(Equal(1))
				Expect(agents[0].ObjectMeta.Name).To(Equal(agentCluster2.ObjectMeta.Name))
			})

			It("should return the a single agent if there are multiple agents with same BMH name", func() {
				// newerAgent is same as agentCluster1 but with newer CreationTimestamp
				creationTime, err := time.Parse(time.RFC3339, "2021-05-05T01:00:00.000Z")
				Expect(err).To(Succeed())
				newerAgent := newAgentWithClusterReference("bmac-agent-newer", testNamespace, "1.2.3.4", "1001:db8::10/120", macStr, cluster1Name, bmhName, creationTime)
				Expect(c.Create(ctx, newerAgent)).To(Succeed())

				agents := bmhr.findAgentsByClusterDeployment(context.Background(), clusterDeployment1)
				Expect(len(agents)).To(Equal(1))
				Expect(agents[0].ObjectMeta.Name).To(Equal(newerAgent.ObjectMeta.Name))
			})

			It("should return nothing if agent does not match cluster deployment name", func() {
				clusterName := "not-matching-agents-cluster-name"
				defaultClusterSpec := getDefaultClusterDeploymentSpec(clusterName, "test-cluster-aci", "test-pull")
				clusterDeploymentNotMatching := newClusterDeployment(clusterName, testNamespace, defaultClusterSpec)
				agents := bmhr.findAgentsByClusterDeployment(context.Background(), clusterDeploymentNotMatching)
				Expect(len(agents)).To(Equal(0))
			})
		})

		Context("agentToBMHReconcileRequests", func() {
			It("should return the BMH reconcile request if agent mac addresses matches bmh", func() {
				BMHReconcileRequests := bmhr.agentToBMHReconcileRequests(context.Background(), agentCluster1)
				Expect(len(BMHReconcileRequests)).To(Equal(1))
				Expect(BMHReconcileRequests[0].Name).To(Equal(bmh.ObjectMeta.Name))
				Expect(BMHReconcileRequests[0].Namespace).To(Equal(bmh.ObjectMeta.Namespace))
			})

			It("should not return the BMH reconcile request if agent mac addresses does not match bmh", func() {
				creationTime, err := time.Parse(time.RFC3339, "2021-05-05T01:00:00.000Z")
				Expect(err).To(Succeed())
				agentNoMatch := newAgentWithClusterReference("bmac-agent-no-match", "no-match", "no-match", "no-match", "no-match", "no-match", "", creationTime)
				BMHReconcileRequests := bmhr.agentToBMHReconcileRequests(context.Background(), agentNoMatch)
				Expect(len(BMHReconcileRequests)).To(Equal(0))
			})
		})
	})

	Describe("Reconcile a BMH with an infraEnv label", func() {
		var host *bmh_v1alpha1.BareMetalHost
		BeforeEach(func() {
			host = newBMH("bmh-reconcile", &bmh_v1alpha1.BareMetalHostSpec{})
			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = "testInfraEnv"
			host.ObjectMeta.Labels = labels
			host.Status.Provisioning.State = bmh_v1alpha1.StateReady
			Expect(c.Create(ctx, host)).To(BeNil())
		})

		AfterEach(func() {
			Expect(c.Delete(ctx, host)).ShouldNot(HaveOccurred())
		})

		Context("with a non-existing infraEnv", func() {
			It("should return without failures", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_INSPECT_ANNOTATION))
			})

			It("should not add a finalizer", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(host.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME))
			})
		})

		Context("with an existing infraEnv without ISODownloadURL", func() {
			BeforeEach(func() {
				infraEnv := newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
				Expect(c.Create(ctx, infraEnv)).To(BeNil())
			})

			It("should requeue the reconcile", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("should add a finalizer", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				key := types.NamespacedName{Name: host.Name, Namespace: host.Namespace}
				Expect(c.Get(ctx, key, host)).To(Succeed())
				Expect(host.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME))
			})
		})

		Context("with an existing infraEnv with ISODownloadURL", func() {
			var infraEnv *v1beta1.InfraEnv
			var isoImageURL string
			var isoTimestamp metav1.Time

			BeforeEach(func() {
				isoImageURL = "http://buzz.lightyear.io/discovery-image.iso"
				isoTimestamp = metav1.Time{Time: time.Now().Add(-10 * time.Hour)}
				infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
				infraEnv.Status = v1beta1.InfraEnvStatus{
					ISODownloadURL: isoImageURL,
					CreatedTime:    &isoTimestamp,
				}
				Expect(c.Create(ctx, infraEnv)).To(BeNil())
				Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, infraEnv)).ToNot(HaveOccurred())
			})

			AfterEach(func() {
				Expect(c.Delete(ctx, infraEnv)).ShouldNot(HaveOccurred())
			})

			It("should disable the BMH hardware inspection", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_INSPECT_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_INSPECT_ANNOTATION]).To(Equal("disabled"))

			})

			It("should disable the BMH hardware inspection regardless of the bmh state", func() {
				// Removing URL so that the Reconcile flow
				// stops early.
				infraEnv.Status = v1beta1.InfraEnvStatus{ISODownloadURL: ""}
				Expect(c.Update(ctx, infraEnv)).To(BeNil())

				// Test that only inspection missing will set both parameters
				host.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeDisabled
				host.Status.Provisioning.State = bmh_v1alpha1.StateRegistering

				result := bmhr.reconcileBMH(ctx, bmhr.Log, host, nil, infraEnv)
				Expect(result).To(Equal(reconcileComplete{stop: true}))
				Expect(host.ObjectMeta.Annotations).To(HaveKey(BMH_INSPECT_ANNOTATION))
				Expect(host.ObjectMeta.Annotations[BMH_INSPECT_ANNOTATION]).To(Equal("disabled"))
				Expect(host.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeDisabled))

				// Test that cleaning mode is set to disabled
				host.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeMetadata
				host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned

				result = bmhr.reconcileBMH(ctx, bmhr.Log, host, nil, infraEnv)
				Expect(result).To(Equal(reconcileComplete{stop: true}))
				Expect(host.ObjectMeta.Annotations).To(HaveKey(BMH_INSPECT_ANNOTATION))
				Expect(host.ObjectMeta.Annotations[BMH_INSPECT_ANNOTATION]).To(Equal("disabled"))
				Expect(host.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeDisabled))

				// Idempotent: no mutations because annotations are already set
				result = bmhr.reconcileBMH(ctx, bmhr.Log, host, nil, infraEnv)
				Expect(result).To(Equal(reconcileComplete{stop: true}))
				Expect(host.ObjectMeta.Annotations).To(HaveKey(BMH_INSPECT_ANNOTATION))
				Expect(host.ObjectMeta.Annotations[BMH_INSPECT_ANNOTATION]).To(Equal("disabled"))
				Expect(host.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeDisabled))
			})

			It("should set the ISODownloadURL in the BMH", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.Spec.Image.URL).To(Equal(isoImageURL))
			})

			It("should disable cleaning and set online true in the BMH", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.Spec.Online).To(Equal(true))
				Expect(updatedHost.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeDisabled))
			})

			It("should disable cleaning when set to metadata by user in the BMH", func() {
				host.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeMetadata
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.Spec.Online).To(Equal(true))
				Expect(updatedHost.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeDisabled))
			})

			It("should not reconcile BMH if the updated image has not been around longer than the grace period", func() {
				// Reconcile with the original ISO
				_ = bmhr.reconcileBMH(ctx, bmhr.Log, host, nil, infraEnv)

				// Generate a new ISO with the current timestamp
				infraEnv.Status = v1beta1.InfraEnvStatus{
					ISODownloadURL: isoImageURL + ".new",
					CreatedTime:    &metav1.Time{Time: time.Now()},
				}
				Expect(c.Update(ctx, infraEnv)).To(BeNil())

				// Should not reconcile because ISO is too recent.
				// We expect the old URL to be still attached to the BMH.
				result := bmhr.reconcileBMH(ctx, bmhr.Log, host, nil, infraEnv)
				Expect(result).To(BeAssignableToTypeOf(reconcileRequeue{}))
				Expect(host.Spec.Image.URL).To(Equal(isoImageURL))
			})
			It("should not reconcile BMH if the initial image has not been around longer than the grace period", func() {
				// Generate a new ISO with the current timestamp
				infraEnv.Status = v1beta1.InfraEnvStatus{
					ISODownloadURL: isoImageURL,
					CreatedTime:    &metav1.Time{Time: time.Now()},
				}
				Expect(c.Update(ctx, infraEnv)).To(BeNil())

				// There was no previous ISO attached, so the BMH should not have any URL.
				result := bmhr.reconcileBMH(ctx, bmhr.Log, host, nil, infraEnv)
				Expect(result).To(BeAssignableToTypeOf(reconcileRequeue{}))
				Expect(host.Spec.Image).To(BeNil())
			})
			It("should reconcile BMH if the image timestamp is old", func() {
				infraEnv.Status = v1beta1.InfraEnvStatus{
					ISODownloadURL: isoImageURL + ".new",
					CreatedTime:    &metav1.Time{Time: time.Now().Add(-10 * time.Hour)},
				}
				Expect(c.Update(ctx, infraEnv)).To(BeNil())

				// The ISO is old enough to pass through the filter, thus we expect the new
				// URL to be attached to the BMH.
				result := bmhr.reconcileBMH(ctx, bmhr.Log, host, nil, infraEnv)
				Expect(result).To(Equal(reconcileComplete{stop: true}))
				Expect(host.Spec.Image.URL).To(Equal(isoImageURL + ".new"))
			})
		})
	})

	Describe("Reconcile a BMH with a non-approved matching agent", func() {
		var host *bmh_v1alpha1.BareMetalHost
		var agent *v1beta1.Agent
		var staleAgent *v1beta1.Agent
		var infraEnv *v1beta1.InfraEnv

		BeforeEach(func() {
			macStr := "12-34-56-78-9A-BC"
			staleAgent = newAgent("stale-bmac-agent", testNamespace, v1beta1.AgentSpec{})
			staleAgent.ObjectMeta.CreationTimestamp.Time = time.Now()
			staleAgent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, staleAgent)).To(BeNil())

			agent = newAgent("bmac-agent", testNamespace, v1beta1.AgentSpec{})
			agent.ObjectMeta.CreationTimestamp.Time = time.Now().Add(time.Minute)
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
				Disks: []v1beta1.HostDisk{
					{
						ID:                      "1",
						InstallationEligibility: v1beta1.HostInstallationEligibility{Eligible: true},
						Path:                    "/dev/sda",
						ByPath:                  "/dev/disk/by-path/pci-0000:03:00.0-scsi-0:2:0:0",
						DriveType:               string(models.DriveTypeSSD),
						Bootable:                true,
						SizeBytes:               int64(120) * 1000 * 1000 * 1000,
					},
					{
						ID:                      "2",
						InstallationEligibility: v1beta1.HostInstallationEligibility{Eligible: true},
						Path:                    "/dev/sdb",
						ByPath:                  "/dev/disk/by-path/pci-0000:03:00.0-scsi-0:2:1:0",
						DriveType:               string(models.DriveTypeSSD),
						Bootable:                true,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL := "http://buzz.lightyear.io/discovery-image.iso"
			infraEnv = newInfraEnvImage("myInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{ISODownloadURL: isoImageURL}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			image := &bmh_v1alpha1.Image{URL: isoImageURL}
			hostSpec := bmh_v1alpha1.BareMetalHostSpec{
				Image: image,
				RootDeviceHints: &bmh_v1alpha1.RootDeviceHints{
					DeviceName: "/dev/sda",
					Rotational: new(bool),
				},
				BootMACAddress: macStr,
			}
			host = newBMH("bmh-reconcile", &hostSpec)
			annotations := make(map[string]string)
			annotations[BMH_AGENT_ROLE] = "master"
			annotations[BMH_AGENT_HOSTNAME] = "happy-meal"
			annotations[BMH_AGENT_MACHINE_CONFIG_POOL] = "number-8"
			annotations[BMH_AGENT_INSTALLER_ARGS] = `["--args", "aaaa"]`
			annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES] = "agent-ignition"

			// Add node labels annotations
			annotations[NODE_LABEL_PREFIX+"first-label"] = ""
			annotations[NODE_LABEL_PREFIX+"second-label"] = "second-label"
			host.ObjectMeta.SetAnnotations(annotations)

			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = infraEnv.Name
			host.ObjectMeta.Labels = labels

			Expect(c.Create(ctx, host)).To(BeNil())

		})

		AfterEach(func() {
			Expect(c.Delete(ctx, host)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, agent)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, staleAgent)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, infraEnv)).ShouldNot(HaveOccurred())
		})

		Context("when an agent matches", func() {
			It("should use the newest agent", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Check that staleAgent is *NOT* approved, since it's stale and old!
				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: staleAgent.Name, Namespace: staleAgent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.Approved).To(Equal(false))
			})

			It("should not fail on missing role", func() {
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				updatedHost.ObjectMeta.Annotations[BMH_AGENT_ROLE] = "without-purpose"
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(updatedHost))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(string(updatedAgent.Spec.Role)).To(Equal("without-purpose"))
			})

			It("should approve it", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.Approved).To(Equal(true))
			})

			It("should add a lable referring to the bmh", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.ObjectMeta.Labels[AGENT_BMH_LABEL]).To(Equal(host.Name))
			})

			It("should set the agent spec based on the BMH annotations", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.Role).To(Equal(models.HostRoleMaster))
				Expect(updatedAgent.Spec.Hostname).To(Equal("happy-meal"))
				Expect(updatedAgent.Spec.MachineConfigPool).To(Equal("number-8"))
				Expect(updatedAgent.Spec.InstallerArgs).To(Equal(`["--args", "aaaa"]`))
				Expect(updatedAgent.Spec.IgnitionConfigOverrides).To(Equal("agent-ignition"))
			})

			Context("should set the agent spec node labels based on the corresponding BMH annotations", func() {
				It("set initial node labels", func() {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.NodeLabels).To(Equal(map[string]string{
						"first-label":  "",
						"second-label": "second-label",
					}))
				})
				It("modify node labels", func() {
					h2 := bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, &h2)).ToNot(HaveOccurred())
					annotations := h2.ObjectMeta.GetAnnotations()
					annotations[NODE_LABEL_PREFIX+"third-label"] = "blah"
					annotations[NODE_LABEL_PREFIX+"forth-label"] = "forth"
					delete(annotations, NODE_LABEL_PREFIX+"second-label")
					h2.ObjectMeta.SetAnnotations(annotations)
					Expect(c.Update(ctx, &h2)).ToNot(HaveOccurred())
					updatedAgent := &v1beta1.Agent{}
					Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).ToNot(HaveOccurred())
					updatedAgent.Spec.NodeLabels = map[string]string{
						"first-label":  "",
						"second-label": "second-label",
					}
					Expect(c.Update(ctx, updatedAgent)).ToNot(HaveOccurred())
					result, err := bmhr.Reconcile(ctx, newBMHRequest(&h2))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.NodeLabels).To(Equal(map[string]string{
						"first-label": "",
						"third-label": "blah",
						"forth-label": "forth",
					}))
				})
				It("clear node labels", func() {
					updatedAgent := &v1beta1.Agent{}
					Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).ToNot(HaveOccurred())
					updatedAgent.Spec.NodeLabels = map[string]string{
						"first-label":  "",
						"second-label": "second-label",
					}
					Expect(c.Update(ctx, updatedAgent)).ToNot(HaveOccurred())
					h2 := bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, &h2)).ToNot(HaveOccurred())
					annotations := h2.ObjectMeta.GetAnnotations()
					delete(annotations, NODE_LABEL_PREFIX+"first-label")
					delete(annotations, NODE_LABEL_PREFIX+"second-label")
					h2.ObjectMeta.SetAnnotations(annotations)
					Expect(c.Update(ctx, &h2)).ToNot(HaveOccurred())
					result, err := bmhr.Reconcile(ctx, newBMHRequest(&h2))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.NodeLabels).To(BeEmpty())
				})
			})
			Context("should set the agent labels based on the corresponding BMH annotations", func() {
				addAnnotation := func(bmh *bmh_v1alpha1.BareMetalHost, key, value string) {
					if bmh.Annotations == nil {
						bmh.Annotations = make(map[string]string)
					}
					bmh.Annotations[key] = value
					Expect(c.Update(ctx, bmh)).ToNot(HaveOccurred())
				}
				addLabel := func(bmh *bmh_v1alpha1.BareMetalHost, key, value string) {
					addAnnotation(bmh, AGENT_LABEL_PREFIX+key, value)
				}
				expectToContainKeyValue := func(agent *v1beta1.Agent, key, value string) {
					v, exists := getLabel(agent.Labels, key)
					Expect(exists).To(BeTrue())
					Expect(v).To(Equal(value))
				}
				expectToNotContainKey := func(agent *v1beta1.Agent, key string) {
					_, exists := getLabel(agent.Labels, key)
					Expect(exists).To(BeFalse())
				}
				BeforeEach(func() {
					addLabel(host, "initial-key", "initial-value")
				})
				It("set initial agent labels", func() {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					expectToContainKeyValue(updatedAgent, "initial-key", "initial-value")
				})
				It("modify agent labels", func() {
					h2 := &bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, h2)).ToNot(HaveOccurred())
					addLabel(h2, "third-label", "blah")
					addLabel(h2, "forth-label", "forth")
					Expect(c.Update(ctx, h2)).ToNot(HaveOccurred())
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).ToNot(HaveOccurred())
					expectToContainKeyValue(updatedAgent, "third-label", "blah")
					expectToContainKeyValue(updatedAgent, "forth-label", "forth")
					expectToContainKeyValue(updatedAgent, "initial-key", "initial-value")
					expectToNotContainKey(updatedAgent, "initial-key1")

					Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, h2)).ToNot(HaveOccurred())
					addLabel(h2, "forth-label", "forth-label-value")
					Expect(c.Update(ctx, updatedAgent)).ToNot(HaveOccurred())
					result, err = bmhr.Reconcile(ctx, newBMHRequest(h2))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					expectToContainKeyValue(updatedAgent, "forth-label", "forth-label-value")
				})
			})
			Context("reconcile cluster reference", func() {
				const (
					clusterName              = "cluster-name"
					clusterNamespace         = "cluster-namespace"
					infraenvClusterName      = "infraenv-name"
					infraenvClusterNamespace = "infraenv-namespace"
				)
				setClusterReferenceInAgent := func(name, namespace string) {
					toUpdate := &v1beta1.Agent{}
					Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, toUpdate)).ToNot(HaveOccurred())
					clusterRef := &v1beta1.ClusterReference{
						Name:      name,
						Namespace: namespace,
					}
					toUpdate.Spec.ClusterDeploymentName = clusterRef
					Expect(c.Update(ctx, toUpdate)).ToNot(HaveOccurred())
					updatedAgent := &v1beta1.Agent{}
					Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).ToNot(HaveOccurred())
					Expect(updatedAgent.Spec.ClusterDeploymentName).To(Equal(clusterRef))
				}
				setClusterReferenceInBMH := func(name, namespace string) {
					toUpdate := &bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, toUpdate)).ToNot(HaveOccurred())
					clusterRef := fmt.Sprintf("%s/%s", namespace, name)
					toUpdate.ObjectMeta.Annotations[BMH_CLUSTER_REFERENCE] = clusterRef
					Expect(c.Update(ctx, toUpdate)).ToNot(HaveOccurred())
					updatedBMH := &bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, updatedBMH)).ToNot(HaveOccurred())
					Expect(updatedBMH.ObjectMeta.Annotations[BMH_CLUSTER_REFERENCE]).To(Equal(clusterRef))
				}
				setEmptyClusterReferenceInBMH := func() {
					toUpdate := &bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, toUpdate)).ToNot(HaveOccurred())
					toUpdate.ObjectMeta.Annotations[BMH_CLUSTER_REFERENCE] = ""
					Expect(c.Update(ctx, toUpdate)).ToNot(HaveOccurred())
					updatedBMH := &bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, updatedBMH)).ToNot(HaveOccurred())
					Expect(updatedBMH.ObjectMeta.Annotations[BMH_CLUSTER_REFERENCE]).To(Equal(""))
				}
				setClusterReferenceInInfraenv := func(name, namespace string) {
					toUpdate := &v1beta1.InfraEnv{}
					Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, toUpdate)).ToNot(HaveOccurred())
					clusterRef := &v1beta1.ClusterReference{
						Name:      name,
						Namespace: namespace,
					}
					toUpdate.Spec.ClusterRef = clusterRef
					Expect(c.Update(ctx, toUpdate)).ToNot(HaveOccurred())
					updatedInfraenv := &v1beta1.InfraEnv{}
					Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, updatedInfraenv)).ToNot(HaveOccurred())
					Expect(updatedInfraenv.Spec.ClusterRef).To(Equal(clusterRef))
				}
				It("no cluster reference in BMH and agent - should not set cluster reference in agent", func() {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.ClusterDeploymentName).To(BeNil())
				})
				It("no cluster reference in BMH  - should not clear cluster reference in agent", func() {
					setClusterReferenceInAgent(clusterName, clusterNamespace)
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.ClusterDeploymentName).To(Equal(&v1beta1.ClusterReference{
						Name:      clusterName,
						Namespace: clusterNamespace,
					}))
				})
				It("empty cluster-reference in BMH - should clear cluster reference in agent", func() {
					setEmptyClusterReferenceInBMH()
					setClusterReferenceInAgent(clusterName, clusterNamespace)
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.ClusterDeploymentName).To(BeNil())
				})
				It("BMH has cluster reference - should copy to agent", func() {
					setClusterReferenceInBMH(clusterName, clusterNamespace)
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.ClusterDeploymentName).To(Equal(&v1beta1.ClusterReference{
						Name:      clusterName,
						Namespace: clusterNamespace,
					}))
				})
				It("Infraenv has cluster reference - should not copy to agent and stop", func() {
					setClusterReferenceInBMH(clusterName, clusterNamespace)
					setClusterReferenceInInfraenv(infraenvClusterName, infraenvClusterNamespace)
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(HaveOccurred())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.ClusterDeploymentName).To(BeNil())
				})
				It("Infraenv has cluster reference - should not clear cluster reference in agent", func() {
					setClusterReferenceInAgent(clusterName, clusterNamespace)
					setClusterReferenceInInfraenv(infraenvClusterName, infraenvClusterNamespace)
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.ClusterDeploymentName).To(Equal(&v1beta1.ClusterReference{
						Name:      clusterName,
						Namespace: clusterNamespace,
					}))
				})
			})
			Context("reconcile fencing credentials", func() {
				It("BMH has set fencing credentials secret annotation", func() {
					updatedHost := &bmh_v1alpha1.BareMetalHost{}
					err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
					Expect(err).To(BeNil())
					updatedHost.ObjectMeta.Annotations[BMH_AGENT_FENCING_CREDENTIALS_SECRET_NAME] = "fencing-secret"
					Expect(c.Update(ctx, updatedHost)).To(BeNil())

					result, err := bmhr.Reconcile(ctx, newBMHRequest(updatedHost))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.FencingCredentialsSecretRef).To(Equal("fencing-secret"))
				})
				It("BMH has set fencing credentials secret annotation and agent has a different value", func() {
					updatedHost := &bmh_v1alpha1.BareMetalHost{}
					err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
					Expect(err).To(BeNil())
					updatedHost.ObjectMeta.Annotations[BMH_AGENT_FENCING_CREDENTIALS_SECRET_NAME] = "fencing-secret"
					Expect(c.Update(ctx, updatedHost)).To(BeNil())
					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					updatedAgent.Spec.FencingCredentialsSecretRef = "existing-fencing-credentials"
					Expect(c.Update(ctx, updatedAgent)).To(BeNil())

					result, err := bmhr.Reconcile(ctx, newBMHRequest(updatedHost))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.FencingCredentialsSecretRef).To(Equal("fencing-secret"))
				})
				It("BMH has set fencing credentials secret annotation and create fencing credentials secret annotation", func() {
					updatedHost := &bmh_v1alpha1.BareMetalHost{}
					err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
					Expect(err).To(BeNil())
					updatedHost.ObjectMeta.Annotations[BMH_AGENT_FENCING_CREDENTIALS_SECRET_NAME] = "fencing-secret"
					updatedHost.ObjectMeta.Annotations[BMH_AGENT_CREATE_FENCING_CREDENTIALS_SECRET] = ""
					Expect(c.Update(ctx, updatedHost)).To(BeNil())

					result, err := bmhr.Reconcile(ctx, newBMHRequest(updatedHost))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.FencingCredentialsSecretRef).To(Equal("fencing-secret"))
				})
				It("agent has fencing credentials and BMH does not have any fencing annotation", func() {
					updatedAgent := &v1beta1.Agent{}
					err := c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					updatedAgent.Spec.FencingCredentialsSecretRef = "existing-fencing-credentials"
					Expect(c.Update(ctx, updatedAgent)).To(BeNil())

					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					Expect(updatedAgent.Spec.FencingCredentialsSecretRef).To(Equal("existing-fencing-credentials"))
				})
				DescribeTable("create fencing credentials secret from BMH", func(certificateVerification string) {
					fencingCredentials := &models.FencingCredentialsParams{
						Address:  swag.String("https://bmc.example.com"),
						Username: swag.String("admin"),
						Password: swag.String("password123"),
					}
					bmcSecret := &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "bmc-secret",
							Namespace: testNamespace,
						},
						Data: map[string][]byte{
							"username": []byte(*fencingCredentials.Username),
							"password": []byte(*fencingCredentials.Password),
						},
					}
					Expect(c.Create(ctx, bmcSecret)).ToNot(HaveOccurred())
					updatedHost := &bmh_v1alpha1.BareMetalHost{}
					err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
					Expect(err).To(BeNil())
					updatedHost.ObjectMeta.Annotations[BMH_AGENT_CREATE_FENCING_CREDENTIALS_SECRET] = ""
					updatedHost.Spec.BMC = bmh_v1alpha1.BMCDetails{
						Address:         *fencingCredentials.Address,
						CredentialsName: "bmc-secret",
					}
					if certificateVerification == "Disabled" {
						updatedHost.Spec.BMC.DisableCertificateVerification = true
					}
					Expect(c.Update(ctx, updatedHost)).To(BeNil())
					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					updatedAgent.Spec.FencingCredentialsSecretRef = "existing-fencing-credentials"
					Expect(c.Update(ctx, updatedAgent)).To(BeNil())

					result, err := bmhr.Reconcile(ctx, newBMHRequest(updatedHost))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent = &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())
					fencingCredentialsSecretName := fmt.Sprintf(AGENT_FENCING_NAME_FORMAT, agent.Name)
					Expect(updatedAgent.Spec.FencingCredentialsSecretRef).To(Equal(fencingCredentialsSecretName))

					fencingCredentialsSecret := &corev1.Secret{}
					err = c.Get(ctx, types.NamespacedName{Name: fencingCredentialsSecretName, Namespace: agent.Namespace}, fencingCredentialsSecret)
					Expect(err).To(BeNil())
					Expect(string(fencingCredentialsSecret.Data["address"])).To(Equal(*fencingCredentials.Address))
					Expect(string(fencingCredentialsSecret.Data["username"])).To(Equal(*fencingCredentials.Username))
					Expect(string(fencingCredentialsSecret.Data["password"])).To(Equal(*fencingCredentials.Password))
					Expect(string(fencingCredentialsSecret.Data["certificateVerification"])).To(Equal(certificateVerification))
				},
					Entry("certificate verification is enabled", "Enabled"),
					Entry("certificate verification is disabled", "Disabled"),
				)
			})
			It("should set invalid InstallationDiskID if RootDeviceHints device name doesn't match", func() {
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				updatedHost.Spec.RootDeviceHints.DeviceName = "/dev/sdc"
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("/dev/not-found-by-hints"))
			})

			It("should set invalid InstallationDiskID if RootDeviceHints min size doesn't match", func() {
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				updatedHost.Spec.RootDeviceHints.MinSizeGigabytes = 121
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("/dev/not-found-by-hints"))
			})

			It("should set the InstallationDiskID if the RootDeviceHints were provided and match", func() {
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				updatedHost.Spec.RootDeviceHints.DeviceName = "/dev/sda"
				updatedHost.Spec.RootDeviceHints.MinSizeGigabytes = 110
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("1"))
			})

			It("should set the InstallationDiskID if the by-path RootDeviceHints were provided and match", func() {
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				updatedHost.Spec.RootDeviceHints.DeviceName = "/dev/disk/by-path/pci-0000:03:00.0-scsi-0:2:0:0"
				updatedHost.Spec.RootDeviceHints.MinSizeGigabytes = 110
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("1"))
			})

			It("should match a secondary by-path alias in RootDeviceHints", func() {
				const alias = "/dev/disk/by-path/pci-0000:03:00.0-scsi-0:2:0:0-alias"
				updatedAgent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).To(BeNil())
				updatedAgent.Status.Inventory.Disks[0].ByPaths = []string{updatedAgent.Status.Inventory.Disks[0].ByPath, alias}
				Expect(c.Update(ctx, updatedAgent)).To(BeNil())

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(BeNil())
				updatedHost.Spec.RootDeviceHints.DeviceName = alias
				updatedHost.Spec.RootDeviceHints.MinSizeGigabytes = 110
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
				Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("1"))
			})

			It("should set the InstallationDiskID to multipath if the wwn RootDeviceHints were provided and match", func() {
				priorAgent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, priorAgent)).To(BeNil())
				priorAgent.Status.Inventory.Disks = append(priorAgent.Status.Inventory.Disks, v1beta1.HostDisk{
					ID:                      "3",
					InstallationEligibility: v1beta1.HostInstallationEligibility{Eligible: true},
					ByID:                    "/dev/disk/by-id/wwn-0x1111111111111111111111",
					DriveType:               string(models.DriveTypeMultipath),
					Name:                    "sda",
					SizeBytes:               int64(120) * (int64(1) << 30),
					Bootable:                true,
				})

				for i := range priorAgent.Status.Inventory.Disks {
					priorAgent.Status.Inventory.Disks[i].Wwn = "0x1111111111111111111111"
				}
				Expect(c.Update(ctx, priorAgent)).To(BeNil())

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(BeNil())

				updatedHost.Spec.RootDeviceHints = &bmh_v1alpha1.RootDeviceHints{
					WWN: "0x1111111111111111111111",
				}
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("3"))
			})

			It("should set the InstallationDiskID to the first disk if the wwn RootDeviceHints were provided and match and there's no multipath disks", func() {
				priorAgent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, priorAgent)).To(BeNil())
				for i := range priorAgent.Status.Inventory.Disks {
					priorAgent.Status.Inventory.Disks[i].Wwn = "0x1111111111111111111111"
				}
				Expect(c.Update(ctx, priorAgent)).To(BeNil())

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(BeNil())

				updatedHost.Spec.RootDeviceHints = &bmh_v1alpha1.RootDeviceHints{
					WWN: "0x1111111111111111111111",
				}
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedAgent := &v1beta1.Agent{}
				Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("1"))
			})

			It("should not touch InstallationDiskID if the RootDeviceHints were not provided", func() {
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				updatedHost.Spec.RootDeviceHints = nil
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				updatedAgent.Spec.InstallationDiskID = "/dev/chocobomb"
				Expect(c.Update(ctx, updatedAgent)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("/dev/chocobomb"))
			})

			It("should set the InstallationDiskID if both diskID and the RootDeviceHints were provided", func() {
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				updatedHost.Spec.RootDeviceHints.DeviceName = "/dev/sda"
				updatedHost.Spec.RootDeviceHints.MinSizeGigabytes = 110
				Expect(c.Update(ctx, updatedHost)).To(BeNil())

				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				updatedAgent.Spec.InstallationDiskID = "/dev/chocobomb"
				Expect(c.Update(ctx, updatedAgent)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("1"))
			})

			It("Should update agent only once", func() {
				// Seed the claim recorded by an earlier reconcile: this test measures steady-state writes.
				seededHost := &bmh_v1alpha1.BareMetalHost{}
				Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, seededHost)).To(Succeed(), "Should update agent only once")
				seededHost.Spec.ConsumerRef = &corev1.ObjectReference{
					APIVersion: aiv1beta1.GroupVersion.String(),
					Kind:       "InfraEnv",
					Namespace:  testNamespace,
					Name:       infraEnv.Name,
					UID:        infraEnv.UID,
				}
				if seededHost.Annotations == nil {
					seededHost.Annotations = map[string]string{}
				}
				seededHost.Annotations[BMH_CONSUMER_CLAIM_ANNOTATION] = recordedBMHClaimReceipt(&corev1.ObjectReference{Namespace: testNamespace, Name: infraEnv.Name, UID: infraEnv.UID})
				Expect(c.Update(ctx, seededHost)).To(Succeed(), "Should update agent only once")

				mockClient := NewMockK8sClient(mockCtrl)
				bmhr.Client = mockClient
				mockClient.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(types.NamespacedName{}), gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).DoAndReturn(
					func(ctx context.Context, name types.NamespacedName, infraEnv *v1beta1.InfraEnv, opts ...client.GetOption) error {
						return c.Get(ctx, name, infraEnv, opts...)
					},
				).Times(2)

				mockClient.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(types.NamespacedName{}), gomock.AssignableToTypeOf(&bmh_v1alpha1.BareMetalHost{})).Times(0)

				mockClient.EXPECT().List(gomock.Any(), gomock.AssignableToTypeOf(&v1beta1.AgentList{}), gomock.Any()).DoAndReturn(
					func(ctx context.Context, agentList *v1beta1.AgentList, namespace client.InNamespace) error {
						return c.List(ctx, agentList, namespace)
					},
				).Times(2)

				mockClient.EXPECT().Patch(gomock.Any(), gomock.AssignableToTypeOf(&bmh_v1alpha1.BareMetalHost{}), gomock.Any()).DoAndReturn(
					func(ctx context.Context, bmh *bmh_v1alpha1.BareMetalHost, patch client.Patch, opts ...client.PatchOption) error {
						return c.Patch(ctx, bmh, patch, opts...)
					},
				).Times(1)
				mockClient.EXPECT().Patch(gomock.Any(), gomock.AssignableToTypeOf(&v1beta1.Agent{}), gomock.Any()).DoAndReturn(
					func(ctx context.Context, agent *v1beta1.Agent, patch client.Patch, opts ...client.PatchOption) error {
						return c.Patch(ctx, agent, patch, opts...)
					},
				).Times(1)
				for i := 0; i != 2; i++ {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedAgent := &v1beta1.Agent{}
					err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
					Expect(err).To(BeNil())

					Expect(updatedAgent.Spec.Approved).To(Equal(true))

					Expect(updatedAgent.ObjectMeta.Labels[AGENT_BMH_LABEL]).To(Equal(host.Name))

					Expect(updatedAgent.Spec.InstallationDiskID).To(Equal("1"))
					Expect(updatedAgent.Spec.Role).To(Equal(models.HostRoleMaster))
					Expect(updatedAgent.Spec.Hostname).To(Equal("happy-meal"))
					Expect(updatedAgent.Spec.MachineConfigPool).To(Equal("number-8"))
					Expect(updatedAgent.Spec.InstallerArgs).To(Equal(`["--args", "aaaa"]`))
					Expect(updatedAgent.Spec.IgnitionConfigOverrides).To(Equal("agent-ignition"))
				}
			})
		})
	})

	Describe("Reconcile a BMH with an approved matching agent", func() {
		var host *bmh_v1alpha1.BareMetalHost
		var agent *v1beta1.Agent
		var infraEnv *v1beta1.InfraEnv

		BeforeEach(func() {
			macStr := "12-34-56-78-9A-BC"
			agent = newAgent("bmac-agent", testNamespace, v1beta1.AgentSpec{Approved: true})
			agent.Status.Inventory = v1beta1.HostInventory{
				Memory: v1beta1.HostMemory{
					PhysicalBytes: 2,
				},
				Hostname: "discovered-hostname",
				Interfaces: []v1beta1.HostInterface{
					{
						Name: "eth0",
						IPV4Addresses: []string{
							"1.2.3.4",
						},
						IPV6Addresses: []string{
							"1001:db8::10/120",
						},
						MacAddress: macStr,
					},
				},
				Disks: []v1beta1.HostDisk{
					{Path: "/dev/sda", Bootable: true},
					{Path: "/dev/sdb", Bootable: false},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL := "http://buzz.lightyear.io/discovery-image.iso"
			infraEnv = newInfraEnvImage("myInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{ISODownloadURL: isoImageURL}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			image := &bmh_v1alpha1.Image{URL: isoImageURL}
			host = newBMH("bmh-reconcile", &bmh_v1alpha1.BareMetalHostSpec{Image: image, BootMACAddress: macStr})

			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = infraEnv.Name
			host.ObjectMeta.Labels = labels

			Expect(c.Create(ctx, host)).To(BeNil())

		})

		AfterEach(func() {
			Expect(c.Delete(ctx, host)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, agent)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, infraEnv)).ShouldNot(HaveOccurred())
		})

		Context("when an agent matches", func() {
			It("should set the metal3 hardwaredetails hostname to the inventory if agent.Spec.Hostname is provided", func() {
				agent.Spec.Hostname = "desired-hostname"
				Expect(c.Update(ctx, agent)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))

				var hDetails bmh_v1alpha1.HardwareDetails
				err = json.Unmarshal([]byte(updatedHost.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]), &hDetails)
				Expect(err).To(BeNil())
				Expect(hDetails.Hostname).To(Equal(agent.Spec.Hostname))
			})

			It("should set the metal3 hardwaredetails hostname to the inventory if agent.Spec.Hostname is not provided", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))

				var hDetails bmh_v1alpha1.HardwareDetails
				err = json.Unmarshal([]byte(updatedHost.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]), &hDetails)
				Expect(err).To(BeNil())
				Expect(hDetails.Hostname).To(Equal(agent.Status.Inventory.Hostname))
			})

			It("should set the metal3 hardwaredetails annotation if the Agent inventory is set", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))

				var hDetails bmh_v1alpha1.HardwareDetails
				err = json.Unmarshal([]byte(updatedHost.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]), &hDetails)
				Expect(err).To(BeNil())
				Expect(hDetails.NIC).To(HaveLen(2))
				Expect(hDetails.Storage).To(HaveLen(2))
				Expect(hDetails.RAMMebibytes).To(BeEquivalentTo(agent.Status.Inventory.Memory.PhysicalBytes / (1024 * 1024)))
				Expect(hDetails.CPU.Arch).To(Equal(agent.Status.Inventory.Cpu.Architecture))
				Expect(hDetails.CPU.Model).To(Equal(agent.Status.Inventory.Cpu.ModelName))
				Expect(hDetails.Hostname).To(Equal(agent.Status.Inventory.Hostname))
			})
		})
	})

	Describe("Reconcile a Spoke BMH", func() {
		var (
			host                  *bmh_v1alpha1.BareMetalHost
			agent                 *v1beta1.Agent
			infraEnv              *v1beta1.InfraEnv
			cluster               *hivev1.ClusterDeployment
			clusterInstall        *hiveext.AgentClusterInstall
			adminKubeconfigSecret *corev1.Secret
			secretName            string
			bmhName               string
			db                    *gorm.DB
			dbCluster             *common.Cluster
		)

		imageURL := "http://192.168.111.35:6181/images/rhcos-48.84.202106091622-0-openstack.x86_64.qcow2/cached-rhcos-48.84.202106091622-0-openstack.x86_64.qcow2"

		BeforeEach(func() {
			macStr := "12-34-56-78-9A-BC"
			agent = newAgent("bmac-agent", testNamespace, v1beta1.AgentSpec{Approved: true})
			agent.Status.Inventory = v1beta1.HostInventory{
				Memory: v1beta1.HostMemory{
					PhysicalBytes: 2,
				},
				Interfaces: []v1beta1.HostInterface{
					{
						Name: "eth0",
						IPV4Addresses: []string{
							"1.2.3.4",
						},
						IPV6Addresses: []string{
							"1001:db8::10/120",
						},
						MacAddress: macStr,
					},
				},
				Disks: []v1beta1.HostDisk{
					{Path: "/dev/sda", Bootable: true},
					{Path: "/dev/sdb", Bootable: false},
				},
			}
			clusterName := "test-cluster"
			pullSecretName := "pull-secret"

			agent.Status.Role = models.HostRoleWorker
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{Name: clusterName, Namespace: testNamespace}
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL := "http://buzz.lightyear.io/discovery-image.iso"
			infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{ISODownloadURL: isoImageURL}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			image := &bmh_v1alpha1.Image{URL: isoImageURL}
			bmhName = "bmh-reconcile"
			host = newBMH(bmhName, &bmh_v1alpha1.BareMetalHostSpec{Image: image, BootMACAddress: macStr, BMC: bmh_v1alpha1.BMCDetails{CredentialsName: fmt.Sprintf(adminKubeConfigStringTemplate, clusterName)}})
			annotations := make(map[string]string)
			annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES] = `{"ignition":{"version":"3.1.0", "security": {"tls":{"certificateAuthorities":[{"source":"data:text/plain;charset=utf-8;base64,c29tZSBjZXJ0aWZpY2F0ZQ=="}]}}}}`
			host.ObjectMeta.SetAnnotations(annotations)

			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = infraEnv.Name
			host.ObjectMeta.Labels = labels

			Expect(c.Create(ctx, host)).To(BeNil())

			defaultClusterSpec := getDefaultClusterDeploymentSpec(clusterName, "test-cluster-aci", pullSecretName)
			cluster = newClusterDeployment(clusterName, testNamespace, defaultClusterSpec)
			cluster.Spec.Installed = true
			Expect(c.Create(ctx, cluster)).ShouldNot(HaveOccurred())
			clusterInstall = newAgentClusterInstall(cluster.Spec.ClusterInstallRef.Name, testNamespace, hiveext.AgentClusterInstallSpec{PlatformType: hiveext.BareMetalPlatformType}, cluster)
			Expect(c.Create(ctx, clusterInstall)).ShouldNot(HaveOccurred())

			db, _ = common.PrepareTestDB()
			id := strfmt.UUID(uuid.New().String())
			dbCluster = &common.Cluster{
				Cluster: models.Cluster{
					ID: &id,
				},
				KubeKeyName:      cluster.Name,
				KubeKeyNamespace: cluster.Namespace,
			}
			Expect(db.Create(dbCluster).Error).ToNot(HaveOccurred())
			mockInstallerInternal.EXPECT().GetClusterByKubeKey(gomock.Any()).Return(dbCluster, nil).AnyTimes()
			secretName = fmt.Sprintf(adminKubeConfigStringTemplate, clusterName)
			adminKubeconfigSecret = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: cluster.Namespace,
				},
				Data: map[string][]byte{
					"kubeconfig": []byte(BASIC_KUBECONFIG),
				},
			}
			Expect(c.Create(ctx, adminKubeconfigSecret)).ShouldNot(HaveOccurred())

			spokeMachine := &machinev1beta1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-bmh-reconcile",
					Namespace: testNamespace,
					Labels: map[string]string{
						machinev1beta1.MachineClusterIDLabel: clusterName,
						MACHINE_ROLE:                         string(models.HostRoleWorker),
						MACHINE_TYPE:                         string(models.HostRoleWorker),
					},
				},
			}
			Expect(c.Create(ctx, spokeMachine)).To(BeNil())

			spokeMachineMaster := &machinev1beta1.Machine{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "machine.openshift.io/v1beta1",
					Kind:       "Machine",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "spoke-machine-master-0",
					Namespace: testNamespace,
					Labels: map[string]string{
						machinev1beta1.MachineClusterIDLabel: clusterName,
						MACHINE_ROLE:                         string(models.HostRoleMaster),
						MACHINE_TYPE:                         string(models.HostRoleMaster),
					},
				},
				Spec: machinev1beta1.MachineSpec{
					ProviderSpec: machinev1beta1.ProviderSpec{
						Value: &runtime.RawExtension{
							Raw: []byte(fmt.Sprintf(`{
												"image": {
												"checksum": "%s.md5sum",
												"url": "%s"
												}}`, imageURL, imageURL)),
						},
					},
				},
			}
			Expect(bmhr.spokeClient.Create(ctx, spokeMachineMaster)).To(BeNil())
		})

		AfterEach(func() {
			Expect(c.Delete(ctx, host)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, agent)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, cluster)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, infraEnv)).ShouldNot(HaveOccurred())
		})

		Context("Day 2 host", func() {
			var host_day2 *bmh_v1alpha1.BareMetalHost
			var agent_day2 *v1beta1.Agent
			var infraEnv_day2 *v1beta1.InfraEnv
			BeforeEach(func() {
				macStr := "12-34-56-78-9A-AA"
				isoImageURL := "http://buzz.lightyear.io/discovery-image.iso"
				image := &bmh_v1alpha1.Image{URL: isoImageURL}
				infraEnv_day2 = newInfraEnvImage("testInfraEnv-day2", testNamespace, v1beta1.InfraEnvSpec{})
				infraEnv_day2.Status = v1beta1.InfraEnvStatus{ISODownloadURL: isoImageURL}
				Expect(c.Create(ctx, infraEnv_day2)).To(BeNil())
				bmhName = "bmh-reconcile-day2"
				host_day2 = newBMH(bmhName, &bmh_v1alpha1.BareMetalHostSpec{Image: image, BootMACAddress: macStr, BMC: bmh_v1alpha1.BMCDetails{CredentialsName: fmt.Sprintf(adminKubeConfigStringTemplate, cluster.Name)}})
				annotations := make(map[string]string)
				annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES] = `{"ignition":{"version":"3.1.0", "security": {"tls":{"certificateAuthorities":[{"source":"data:text/plain;charset=utf-8;base64,c29tZSBjZXJ0aWZpY2F0ZQ=="}]}}}}`

				host_day2.ObjectMeta.SetAnnotations(annotations)
				labels := make(map[string]string)
				labels[BMH_INFRA_ENV_LABEL] = infraEnv.Name
				host_day2.ObjectMeta.Labels = labels

				Expect(c.Create(ctx, host_day2)).To(BeNil())

				agent_day2 = newAgent("bmac-agent-day2", testNamespace, v1beta1.AgentSpec{Approved: true})
				agent_day2.Status.Inventory = v1beta1.HostInventory{
					Memory: v1beta1.HostMemory{
						PhysicalBytes: 2,
					},
					Interfaces: []v1beta1.HostInterface{
						{
							Name: "eth0",
							IPV4Addresses: []string{
								"1.2.3.4",
							},
							IPV6Addresses: []string{
								"1001:db8::10/120",
							},
							MacAddress: macStr,
						},
					},
					Disks: []v1beta1.HostDisk{
						{Path: "/dev/sda", Bootable: true},
						{Path: "/dev/sdb", Bootable: false},
					},
				}
				agent_day2.Status.Role = models.HostRoleWorker
				agent_day2.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{Name: cluster.Name, Namespace: testNamespace}
				Expect(c.Create(ctx, agent_day2)).To(BeNil())

			})
			It("should create spoke BMH for day 2 host with worker role when it's installing - happy flow", func() {

				agent_day2.Status.DebugInfo.State = models.HostStatusInstalling
				agent_day2.Status.Progress.CurrentStage = models.HostStageJoined
				Expect(c.Update(ctx, agent_day2)).To(BeNil())

				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{
						"ca-bundle.crt": TEST_CA_CERT,
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, configMap)).ShouldNot(HaveOccurred())
				Expect(c.Update(context.Background(), agent_day2)).ShouldNot(HaveOccurred())
				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host_day2))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				By("Checking if the BMH has the correct annotations")
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))

				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_AGENT_IGNITION_CONFIG_OVERRIDES))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).NotTo(Equal(""))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).To(ContainSubstring(base64.StdEncoding.EncodeToString([]byte(TEST_CA_CERT))))

				By("Checking the spoke BMH exists and is correct")
				machineName := fmt.Sprintf("%s-%s", cluster.Name, host_day2.Name)
				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				spokeClient := bmhr.spokeClient
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).To(BeNil())
				Expect(spokeBMH.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]).To(Equal(updatedHost.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]))
				Expect(spokeBMH.ObjectMeta.Annotations).ToNot(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations).ToNot(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations[BMH_INSPECT_ANNOTATION]).To(Equal("disabled"))
				Expect(spokeBMH.Spec.Image).To(Equal(updatedHost.Spec.Image))
				Expect(spokeBMH.Spec.ConsumerRef.Kind).To(Equal("Machine"))
				Expect(spokeBMH.Spec.ConsumerRef.Name).To(Equal(machineName))
				Expect(spokeBMH.Spec.ConsumerRef.Namespace).To(Equal(OPENSHIFT_MACHINE_API_NAMESPACE))
				Expect(spokeBMH.Spec.ConsumerRef.APIVersion).To(Equal(machinev1beta1.SchemeGroupVersion.String()))

				By("Checking the spoke Machine exists and is correct")
				spokeMachine := &machinev1beta1.Machine{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeMachine)
				Expect(err).To(BeNil())
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(machinev1beta1.MachineClusterIDLabel))
				Expect(spokeMachine.ObjectMeta.Annotations).To(HaveKey("metal3.io/BareMetalHost"))
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(MACHINE_ROLE))
				Expect(spokeMachine.ObjectMeta.Labels[MACHINE_ROLE]).To(Equal(string(models.HostRoleWorker)))
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(MACHINE_TYPE))
				Expect(spokeMachine.ObjectMeta.Labels[MACHINE_TYPE]).To(Equal(string(models.HostRoleWorker)))
				Expect(string(spokeMachine.Spec.ProviderSpec.Value.Raw)).To(ContainSubstring(imageURL))

				By("Checking the hub BMH is still reserved for its InfraEnv")
				hubHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: testNamespace}, hubHost)
				Expect(err).To(BeNil(), "should create spoke BMH for day 2 host with worker role when it's installing - happy flow")
				Expect(hubHost.Spec.ConsumerRef).ToNot(BeNil(), "should create spoke BMH for day 2 host with worker role when it's installing - happy flow")
				Expect(hubHost.Spec.ConsumerRef.APIVersion).To(Equal(aiv1beta1.GroupVersion.String()), "should create spoke BMH for day 2 host with worker role when it's installing - happy flow")
				Expect(hubHost.Spec.ConsumerRef.Kind).To(Equal("InfraEnv"), "should create spoke BMH for day 2 host with worker role when it's installing - happy flow")
				Expect(hubHost.Spec.ConsumerRef.Name).To(Equal("testInfraEnv"), "should create spoke BMH for day 2 host with worker role when it's installing - happy flow")
			})
			It("should backfill spoke BMH & Machine when a day 2 Agent completes after MCS cert injection", func() {
				// Replace the master Machine with one that uses customDeploy and empty image data,
				// matching the format generated by openshift-install since OCP 4.10
				spokeMachineMaster := &machinev1beta1.Machine{}
				var err error
				err = bmhr.spokeClient.Get(ctx, types.NamespacedName{Name: "spoke-machine-master-0", Namespace: testNamespace}, spokeMachineMaster)
				Expect(err).To(BeNil())
				Expect(bmhr.spokeClient.Delete(ctx, spokeMachineMaster)).To(BeNil())

				spokeMachineMasterCustomDeploy := &machinev1beta1.Machine{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "machine.openshift.io/v1beta1",
						Kind:       "Machine",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "spoke-machine-master-0",
						Namespace: testNamespace,
						Labels: map[string]string{
							machinev1beta1.MachineClusterIDLabel: cluster.Name,
							MACHINE_ROLE:                         string(models.HostRoleMaster),
							MACHINE_TYPE:                         string(models.HostRoleMaster),
						},
					},
					Spec: machinev1beta1.MachineSpec{
						ProviderSpec: machinev1beta1.ProviderSpec{
							Value: &runtime.RawExtension{
								Raw: []byte(`{
									"apiVersion": "baremetal.cluster.k8s.io/v1alpha1",
									"kind": "BareMetalMachineProviderSpec",
									"customDeploy": {"method": "install_coreos"},
									"image": {"checksum": "", "url": ""}
								}`),
							},
						},
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, spokeMachineMasterCustomDeploy)).To(BeNil())

				// Start with the host ready and installing. The first reconcile writes
				// hardware details; the next one injects the MCS certificate and stops.
				host_day2.Status.Provisioning.State = bmh_v1alpha1.StateReady
				Expect(c.Update(ctx, host_day2)).To(Succeed())
				agent_day2.Status.DebugInfo.State = models.HostStatusInstalling
				agent_day2.Status.Progress.CurrentStage = models.HostStageInstalling
				Expect(c.Update(ctx, agent_day2)).To(BeNil())

				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{
						"ca-bundle.crt": TEST_CA_CERT,
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, configMap)).ShouldNot(HaveOccurred())

				By("Reconciling Agent inventory before injecting the MCS certificate")
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host_day2))
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				Expect(c.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))

				By("Injecting the MCS certificate before creating spoke resources")
				result, err = bmhr.Reconcile(ctx, newBMHRequest(host_day2))
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(c.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).To(ContainSubstring(base64.StdEncoding.EncodeToString([]byte(TEST_CA_CERT))))
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))

				machineName := fmt.Sprintf("%s-%s", cluster.Name, host_day2.Name)
				spokeClient := bmhr.spokeClient
				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				spokeMachine := &machinev1beta1.Machine{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeMachine)
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())

				By("Completing the Agent before the next BMH reconcile")
				Expect(c.Get(ctx, types.NamespacedName{Name: agent_day2.Name, Namespace: agent_day2.Namespace}, agent_day2)).To(Succeed())
				agent_day2.Status.DebugInfo.State = models.HostStatusAddedToExistingCluster
				agent_day2.Status.Progress.CurrentStage = models.HostStageDone
				Expect(c.Update(ctx, agent_day2)).To(Succeed())

				result, err = bmhr.Reconcile(ctx, newBMHRequest(host_day2))
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				By("Checking the completed Agent's spoke BMH and Machine were backfilled despite empty image data")
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).To(BeNil())
				Expect(spokeBMH.Spec.ConsumerRef).NotTo(BeNil())
				Expect(spokeBMH.Spec.ConsumerRef.Name).To(Equal(machineName))

				Expect(c.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))

				err = spokeClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeMachine)
				Expect(err).To(BeNil())
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(MACHINE_ROLE))
				Expect(spokeMachine.ObjectMeta.Labels[MACHINE_ROLE]).To(Equal(string(models.HostRoleWorker)))
				Expect(spokeMachine.ObjectMeta.Annotations).To(HaveKey("metal3.io/BareMetalHost"))
			})
			It("should create spoke BMH & Machine for day 2 host with master role when it's installing - happy flow", func() {
				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{
						"ca-bundle.crt": TEST_CA_CERT,
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, configMap)).ShouldNot(HaveOccurred())

				By("Setting the role to master")
				annotations := make(map[string]string)
				annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES] = `{"ignition":{"version":"3.1.0", "security": {"tls":{"certificateAuthorities":[{"source":"data:text/plain;charset=utf-8;base64,c29tZSBjZXJ0aWZpY2F0ZQ=="}]}}}}`
				annotations[BMH_AGENT_ROLE] = "master"
				host_day2.ObjectMeta.SetAnnotations(annotations)
				Expect(c.Update(ctx, host_day2)).To(BeNil())
				agent_day2.Status.Role = "master"

				By("Updating the agent to installing")
				agent_day2.Status.DebugInfo.State = models.HostStatusInstalling
				agent_day2.Status.Progress.CurrentStage = models.HostStageJoined
				Expect(c.Update(context.Background(), agent_day2)).ShouldNot(HaveOccurred())
				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host_day2))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				By("Checking if the BMH has the correct annotations")
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_AGENT_IGNITION_CONFIG_OVERRIDES))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).NotTo(Equal(""))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).To(ContainSubstring(base64.StdEncoding.EncodeToString([]byte(TEST_CA_CERT))))

				By("Checking the spoke BMH exists and is correct")
				machineName := fmt.Sprintf("%s-%s", cluster.Name, host_day2.Name)
				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				spokeClient := bmhr.spokeClient
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).To(BeNil())
				Expect(spokeBMH.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]).To(Equal(updatedHost.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]))
				Expect(spokeBMH.ObjectMeta.Annotations).ToNot(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations).ToNot(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations[BMH_INSPECT_ANNOTATION]).To(Equal("disabled"))
				Expect(spokeBMH.Spec.Image).To(Equal(updatedHost.Spec.Image))
				Expect(spokeBMH.Spec.ConsumerRef.Kind).To(Equal("Machine"))
				Expect(spokeBMH.Spec.ConsumerRef.Name).To(Equal(machineName))
				Expect(spokeBMH.Spec.ConsumerRef.Namespace).To(Equal(OPENSHIFT_MACHINE_API_NAMESPACE))
				Expect(spokeBMH.Spec.ConsumerRef.APIVersion).To(Equal(machinev1beta1.SchemeGroupVersion.String()))

				By("Checking the spoke Machine exists and is correct")
				spokeMachine := &machinev1beta1.Machine{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeMachine)
				Expect(err).To(BeNil())
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(machinev1beta1.MachineClusterIDLabel))
				Expect(spokeMachine.ObjectMeta.Annotations).To(HaveKey("metal3.io/BareMetalHost"))
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(MACHINE_ROLE))
				Expect(spokeMachine.ObjectMeta.Labels[MACHINE_ROLE]).To(Equal(string(models.HostRoleMaster)))
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(MACHINE_TYPE))
				Expect(spokeMachine.ObjectMeta.Labels[MACHINE_TYPE]).To(Equal(string(models.HostRoleMaster)))
				Expect(string(spokeMachine.Spec.ProviderSpec.Value.Raw)).To(ContainSubstring(imageURL))

			})
			It("should not create spoke BMH for day 2 host if cluster does not exist", func() {
				agent_day2.Spec.ClusterDeploymentName = nil
				Expect(c.Update(ctx, agent_day2)).To(BeNil())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host_day2))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}
				By("Checking if the BMH does not have the detached annotation")
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))

				By("Checking the spoke BMH does not exist")
				machineName := fmt.Sprintf("%s-%s", cluster.Name, host_day2.Name)
				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				spokeClient := bmhr.spokeClient
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).To(HaveOccurred())

				By("Checking the spoke Machine does not exist")
				spokeMachine := &machinev1beta1.Machine{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeMachine)
				Expect(err).To(HaveOccurred())
			})
			It("should not create spoke BMH for day 2 if cluster is not day 2", func() {
				pullSecretName := "pull-secret"
				clusterName := "fake-day2-test-cluster"
				defaultClusterSpec := getDefaultClusterDeploymentSpec(clusterName, "test-cluster-aci-day2", pullSecretName)
				fake_day2_cluster := newClusterDeployment(clusterName, testNamespace, defaultClusterSpec)
				fake_day2_cluster.Spec.Installed = false
				Expect(c.Create(ctx, fake_day2_cluster)).ShouldNot(HaveOccurred())
				clusterInstall = newAgentClusterInstall(fake_day2_cluster.Spec.ClusterInstallRef.Name, testNamespace, hiveext.AgentClusterInstallSpec{}, fake_day2_cluster)
				Expect(c.Create(ctx, clusterInstall)).ShouldNot(HaveOccurred())
				agent_day2.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{Name: clusterName, Namespace: testNamespace}
				Expect(c.Update(ctx, agent_day2)).To(BeNil())

				By("Checking if the BMH does not have the detached annotation")
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))

				By("Checking the spoke BMH does not exist")
				machineName := fmt.Sprintf("%s-%s", cluster.Name, host_day2.Name)
				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				spokeClient := bmhr.spokeClient
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host_day2.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).To(HaveOccurred())

				By("Checking the spoke Machine does not exist")
				spokeMachine := &machinev1beta1.Machine{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeMachine)
				Expect(err).To(HaveOccurred())
			})
		})

		Context("when agent role worker and cluster deployment is set", func() {
			It("should not create spoke BMH when agent is not installing", func() {
				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{
						"ca-bundle.crt": TEST_CA_CERT,
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, configMap)).ShouldNot(HaveOccurred())
				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_AGENT_IGNITION_CONFIG_OVERRIDES))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).NotTo(Equal(""))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).To(ContainSubstring(base64.StdEncoding.EncodeToString([]byte(TEST_CA_CERT))))

				machineName := fmt.Sprintf("%s-%s", cluster.Name, host.Name)

				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				spokeClient := bmhr.spokeClient
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).NotTo(BeNil())

				spokeMachine := &machinev1beta1.Machine{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeMachine)
				Expect(err).NotTo(BeNil())
			})
			It("should create spoke BMH when agent is installing", func() {

				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{
						"ca-bundle.crt": TEST_CA_CERT,
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, configMap)).ShouldNot(HaveOccurred())
				agent.Status.DebugInfo.State = models.HostStatusInstallingInProgress
				agent.Status.Progress.CurrentStage = models.HostStageJoined
				Expect(c.Update(context.Background(), agent)).ShouldNot(HaveOccurred())
				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_AGENT_IGNITION_CONFIG_OVERRIDES))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).NotTo(Equal(""))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).To(ContainSubstring(base64.StdEncoding.EncodeToString([]byte(TEST_CA_CERT))))

				machineName := fmt.Sprintf("%s-%s", cluster.Name, host.Name)

				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				spokeClient := bmhr.spokeClient
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).To(BeNil())
				Expect(spokeBMH.ObjectMeta.Annotations).To(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]).To(Equal(updatedHost.ObjectMeta.Annotations[BMH_HARDWARE_DETAILS_ANNOTATION]))
				Expect(spokeBMH.ObjectMeta.Annotations).ToNot(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations).ToNot(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(spokeBMH.ObjectMeta.Annotations[BMH_INSPECT_ANNOTATION]).To(Equal("disabled"))
				Expect(spokeBMH.Spec.Image).To(Equal(updatedHost.Spec.Image))
				Expect(spokeBMH.Spec.ConsumerRef.Kind).To(Equal("Machine"))
				Expect(spokeBMH.Spec.ConsumerRef.Name).To(Equal(machineName))
				Expect(spokeBMH.Spec.ConsumerRef.Namespace).To(Equal(OPENSHIFT_MACHINE_API_NAMESPACE))
				Expect(spokeBMH.Spec.ConsumerRef.APIVersion).To(Equal(machinev1beta1.SchemeGroupVersion.String()))

				spokeMachine := &machinev1beta1.Machine{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeMachine)
				Expect(err).To(BeNil())
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(machinev1beta1.MachineClusterIDLabel))
				Expect(spokeMachine.ObjectMeta.Annotations).To(HaveKey("metal3.io/BareMetalHost"))
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(MACHINE_ROLE))
				Expect(spokeMachine.ObjectMeta.Labels).To(HaveKey(MACHINE_TYPE))
				Expect(string(spokeMachine.Spec.ProviderSpec.Value.Raw)).To(ContainSubstring(imageURL))
			})
			It("should not set spoke BMH - None platform", func() {
				clusterInstall.Spec.Networking.UserManagedNetworking = swag.Bool(true)
				Expect(c.Update(ctx, clusterInstall)).ToNot(HaveOccurred())
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))

				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				spokeClient := bmhr.spokeClient
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).ToNot(BeNil())
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				spokeSecret := &corev1.Secret{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: adminKubeconfigSecret.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeSecret)
				Expect(err).ToNot(BeNil())
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})
			It("should not set spoke BMH - baremetal platform without MAPI", func() {
				By("setting the Agent state to installing")
				agent.Status.DebugInfo.State = models.HostStatusInstallingInProgress
				Expect(c.Update(context.Background(), agent)).ShouldNot(HaveOccurred())
				By("setting the cluster's capabilities to baremetal without MAPI")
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
				Expect(db.Model(&dbCluster).Update("install_config_overrides", installConfigData).Error).ShouldNot(HaveOccurred())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))

				By("verifying the spoke cluster doesn't have the BMH & Machine for this node")
				spokeBMH := &bmh_v1alpha1.BareMetalHost{}
				spokeClient := bmhr.spokeClient
				err = spokeClient.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeBMH)
				Expect(err).ToNot(BeNil())
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				spokeSecret := &corev1.Secret{}
				err = spokeClient.Get(ctx, types.NamespacedName{Name: adminKubeconfigSecret.Name, Namespace: OPENSHIFT_MACHINE_API_NAMESPACE}, spokeSecret)
				Expect(err).ToNot(BeNil())
				Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("validate label on Secrets", func() {
				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{
						"ca-bundle.crt": TEST_CA_CERT,
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, configMap)).ShouldNot(HaveOccurred())
				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				secret := &corev1.Secret{}
				By("Checking if the secret has the custom label")
				secretKey := types.NamespacedName{
					Name:      secretName,
					Namespace: cluster.Namespace,
				}
				Expect(c.Get(ctx, secretKey, secret)).To(BeNil())
				Expect(secret.Labels).To(HaveKeyWithValue(WatchResourceLabel, WatchResourceValue))
				Expect(secret.Labels).To(HaveKeyWithValue(BackupLabel, BackupLabelValue))
			})

			It("ClusterDeployment not set in Agent", func() {
				agent.Spec.ClusterDeploymentName = nil
				Expect(c.Update(ctx, agent)).To(BeNil())
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("should prefer machine-config-server-ca over kube-system/root-ca", func() {
				mcsCert := TEST_CA_CERT
				kubeCert := TEST_CA_CERT_2

				Expect(bmhr.spokeClient.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{"ca-bundle.crt": mcsCert},
				})).ShouldNot(HaveOccurred())
				Expect(bmhr.spokeClient.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "root-ca",
						Namespace: "kube-system",
					},
					Data: map[string]string{"ca.crt": kubeCert},
				})).ShouldNot(HaveOccurred())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_AGENT_IGNITION_CONFIG_OVERRIDES))

				overrides := updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]
				encodedMCS := base64.StdEncoding.EncodeToString([]byte(mcsCert))
				encodedKube := base64.StdEncoding.EncodeToString([]byte(kubeCert))
				Expect(overrides).To(ContainSubstring(encodedMCS))
				Expect(overrides).NotTo(ContainSubstring(encodedKube))
			})

			It("should fall back to kube-system/root-ca when machine-config-server-ca does not exist", func() {
				Expect(bmhr.spokeClient.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "root-ca",
						Namespace: "kube-system",
					},
					Data: map[string]string{"ca.crt": TEST_CA_CERT},
				})).ShouldNot(HaveOccurred())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_AGENT_IGNITION_CONFIG_OVERRIDES))
				encodedCert := base64.StdEncoding.EncodeToString([]byte(TEST_CA_CERT))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).To(ContainSubstring(encodedCert))
			})

			It("should fall back to Hypershift root CA storage", func() {
				_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).NotTo(HaveOccurred())
				_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(HaveOccurred())
				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-root-ca",
						Namespace: "openshift-config",
					},
					Data: map[string]string{
						"ca.crt": TEST_CA_CERT,
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, configMap)).ShouldNot(HaveOccurred())
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("should fall back to Hypershift root CA storage - .crt name", func() {
				_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).NotTo(HaveOccurred())
				_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(HaveOccurred())
				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kube-root-ca.crt",
						Namespace: "openshift-config",
					},
					Data: map[string]string{
						"ca.crt": TEST_CA_CERT,
					},
				}
				Expect(bmhr.spokeClient.Create(ctx, configMap)).ShouldNot(HaveOccurred())
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("should trim whitespace from certificate data", func() {
				certWithWhitespace := "  \n\t" + TEST_CA_CERT + "\n  \t\n"
				Expect(bmhr.spokeClient.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{"ca-bundle.crt": certWithWhitespace},
				})).ShouldNot(HaveOccurred())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_AGENT_IGNITION_CONFIG_OVERRIDES))

				overrides := updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]
				encodedTrimmed := base64.StdEncoding.EncodeToString([]byte(TEST_CA_CERT))
				encodedUntrimmed := base64.StdEncoding.EncodeToString([]byte(certWithWhitespace))
				Expect(overrides).To(ContainSubstring(encodedTrimmed))
				Expect(overrides).NotTo(ContainSubstring(encodedUntrimmed))
			})

			It("should reject invalid PEM certificate data", func() {
				Expect(bmhr.spokeClient.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{"ca-bundle.crt": "not-a-valid-certificate"},
				})).ShouldNot(HaveOccurred())

				// First reconcile advances past agent/cluster setup; cert validation runs on the second pass.
				_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("openshift-machine-config-operator/machine-config-server-ca contains invalid CA certificate data"))
			})

			It("should accept a certificate bundle with multiple PEM blocks", func() {
				certBundle := TEST_CA_CERT + "\n" + TEST_CA_CERT_2
				Expect(bmhr.spokeClient.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-config-server-ca",
						Namespace: "openshift-machine-config-operator",
					},
					Data: map[string]string{"ca-bundle.crt": certBundle},
				})).ShouldNot(HaveOccurred())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_AGENT_IGNITION_CONFIG_OVERRIDES))
				encodedBundle := base64.StdEncoding.EncodeToString([]byte(certBundle))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_AGENT_IGNITION_CONFIG_OVERRIDES]).To(ContainSubstring(encodedBundle))
			})
		})
	})

	Describe("Add detached annotation to a BMH if Agent installation is progressing or has completed", func() {
		var host *bmh_v1alpha1.BareMetalHost
		var agent *v1beta1.Agent
		var infraEnv *v1beta1.InfraEnv
		var isoImageURL string

		BeforeEach(func() {
			macStr := "12-34-56-78-9A-BC"

			agentSpec := v1beta1.AgentSpec{
				Approved: true,
			}
			agent = newAgent("bmac-agent", testNamespace, agentSpec)
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL = "http://buzz.lightyear.io/discovery-image.iso"
			infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{ISODownloadURL: isoImageURL}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			image := &bmh_v1alpha1.Image{URL: isoImageURL}
			host = newBMH("bmh-reconcile", &bmh_v1alpha1.BareMetalHostSpec{Image: image, BootMACAddress: macStr})
			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = "testInfraEnv"
			host.ObjectMeta.Labels = labels
			Expect(c.Create(ctx, host)).To(BeNil())
		})

		AfterEach(func() {
			Expect(c.Delete(ctx, host)).ShouldNot(HaveOccurred())
			Expect(c.Delete(ctx, agent)).ShouldNot(HaveOccurred())
		})

		Context("when Agent installation has started", func() {
			It("conditions list doesn't contain installed condition", func() {
				agent.Status.Conditions = []conditionsv1.Condition{
					{},
				}
				Expect(c.Update(ctx, agent)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).NotTo(Equal("assisted-service-controller"))
			})
			It("should not set the detached annotation value for BMHs not labeled with an infraenv", func() {
				host.SetAnnotations(map[string]string{BMH_DETACHED_ANNOTATION: "some-other-value"})
				delete(host.Labels, BMH_INFRA_ENV_LABEL)
				Expect(c.Update(ctx, host)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("some-other-value"))
			})
			It("should set the detached annotation if agent started rebooting", func() {
				agent.Status.Progress.CurrentStage = models.HostStageRebooting
				Expect(c.Update(ctx, agent)).To(BeNil())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
			})

			It("should set the detached annotation if agent has joined cluster", func() {
				agent.Status.Progress.CurrentStage = models.HostStageJoined

				Expect(c.Update(ctx, agent)).To(BeNil())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
			})

			It("should set the detached annotation if agent is installation has failed", func() {
				agent.Status.Progress.CurrentStage = models.HostStageFailed
				Expect(c.Update(ctx, agent)).To(BeNil())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
			})
		})

		Context("when Agent is installation has not started", func() {
			It("should not set the detached annotation if InstalledCondition is not set", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_PAUSED_ANNOTATION))
			})

			It("should not set the detached annotation if installation has not started", func() {
				agent.Status.Conditions = []conditionsv1.Condition{
					{
						Type:   v1beta1.InstalledCondition,
						Status: corev1.ConditionFalse,
						Reason: v1beta1.InstallationNotStartedReason,
					},
				}
				Expect(c.Update(ctx, agent)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_PAUSED_ANNOTATION))
			})
		})

		Context("when BMH is detached", func() {
			It("should not change the URL when it changes in the InfraEnv", func() {
				agent.Status.Progress.CurrentStage = models.HostStageFailed
				Expect(c.Update(ctx, agent)).To(BeNil())

				for range [3]int{} {
					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))
				}

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err := c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))

				infraEnv.Status = v1beta1.InfraEnvStatus{ISODownloadURL: "http://go.find.it"}
				Expect(c.Update(ctx, infraEnv)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
				Expect(updatedHost.Spec.Image.URL).To(Equal(isoImageURL))
				Expect(updatedHost.Spec.Image.URL).ToNot(Equal(infraEnv.Status.ISODownloadURL))
			})
			It("should still add paused and detached annotations when host management is enabled", func() {
				// Update Agent
				agent.Status.Progress.CurrentStage = models.HostStageJoined
				Expect(c.Update(ctx, agent)).To(BeNil())

				// Update BMH
				host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
				host.ObjectMeta.Annotations = make(map[string]string)
				host.ObjectMeta.Annotations[BMH_HOST_MANAGEMENT_ANNOTATION] = "true"
				Expect(c.Update(ctx, host)).To(Succeed())

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Check that the BMH still gets detached annotation
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.Annotations).NotTo(BeNil())
				Expect(updatedHost.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))

				// Simulate BMH's operational status is detached
				updatedHost.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
				Expect(c.Update(ctx, updatedHost)).To(Succeed())

				// Reconcile BMH when detached
				result, err = bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Check that the BMH has both the paused and detached annotations
				updatedHost = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.Annotations).NotTo(BeNil())
				Expect(updatedHost.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
			})
			It("should fail to remove paused and detached annotations when host management is enabled", func() {
				// Update BMH
				host.Status.Provisioning.State = bmh_v1alpha1.StateNone
				host.ObjectMeta.Annotations = make(map[string]string)
				host.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
				host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = "assisted-service-controller"
				host.ObjectMeta.Annotations[BMH_HOST_MANAGEMENT_ANNOTATION] = "true"
				Expect(c.Update(ctx, host)).To(Succeed())

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Check that the BMH still has the paused and detached annotations
				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.Annotations).NotTo(BeNil())
				Expect(updatedHost.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedHost.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
			})
		})

		Context("when Agent is unbound-pending-on-user-action", func() {
			BeforeEach(func() {
				agent.Status.Conditions = []conditionsv1.Condition{
					{
						Type:   v1beta1.BoundCondition,
						Status: corev1.ConditionTrue,
						Reason: v1beta1.UnbindingPendingUserActionReason,
					},
				}
				Expect(c.Update(ctx, agent)).To(BeNil())

				bmh := &bmh_v1alpha1.BareMetalHost{}
				_ = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, bmh)
				Expect(bmh.Spec.Image).NotTo(BeNil())
				bmh.ObjectMeta.Annotations = make(map[string]string)
				bmh.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = "assisted-service-controller"
				Expect(c.Update(ctx, bmh)).To(BeNil())
			})

			It("should remove the detached annotation and clear the ISO", func() {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedHost.ObjectMeta.Annotations).NotTo(HaveKey(BMH_HARDWARE_DETAILS_ANNOTATION))
				Expect(updatedHost.Spec.Image).To(BeNil())
			})
		})
	})

	Describe("Handle status annotation for BMHs", func() {
		var bmh, updatedBMH *bmh_v1alpha1.BareMetalHost
		var infraEnv *v1beta1.InfraEnv
		var agent *v1beta1.Agent

		BeforeEach(func() {
			// Create test InfraEnv
			infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
			isoImageURL := "http://buzz.lightyear.io/discovery-image.iso"
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &metav1.Time{Time: time.Now()},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			// Initialize test BMH
			macStr := "12-34-56-78-9A-BC"
			bmh = newBMH("testBMH", &bmh_v1alpha1.BareMetalHostSpec{
				BootMACAddress: macStr,
				Image:          &bmh_v1alpha1.Image{URL: isoImageURL},
			})
			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = "testInfraEnv"
			bmh.ObjectMeta.Labels = labels

			// Create test agent
			agentSpec := v1beta1.AgentSpec{Approved: false}
			agent = newAgent("bmac-agent", testNamespace, agentSpec)
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{{MacAddress: macStr}},
			}
			agent.Status.Progress.CurrentStage = models.HostStageDone
			Expect(c.Create(ctx, agent)).To(BeNil())
		})

		Context("when BMH is in provisioned state", func() {
			BeforeEach(func() {
				bmh.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
				bmh.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
				bmh.ObjectMeta.Annotations = make(map[string]string)
			})

			It("should add paused and status annotations if missing", func() {
				// Create BMH
				Expect(c.Create(ctx, bmh)).To(Succeed())

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Get updated BMH
				updatedBMH = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())

				// Ensure 'paused' and 'status' annotations are missing
				Expect(bmh.ObjectMeta.Annotations).To(Not(HaveKey(BMH_PAUSED_ANNOTATION)))
				Expect(bmh.ObjectMeta.Annotations).To(Not(HaveKey(BMH_STATUS_ANNOTATION)))

				// Ensure 'paused' annotation is added
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION]).To(Equal("assisted-service-controller"))

				// Ensure 'status' annotation is added
				statusJson, err := json.Marshal(updatedBMH.Status)
				Expect(err).To(BeNil())
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_STATUS_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION]).To(Equal(string(statusJson)))

				// Ensure the agent gets approved
				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.Approved).To(BeTrue())
			})

			It("should update status annotation if stale", func() {
				// Create BMH
				bmh.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
				originalStatusJson, err := json.Marshal(bmh.Status)
				Expect(err).To(BeNil())
				bmh.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION] = string(originalStatusJson)
				Expect(c.Create(ctx, bmh)).To(Succeed())

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Update BMH
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, bmh)
				Expect(err).To(BeNil())
				bmh.Status.PoweredOn = true
				Expect(c.Update(ctx, bmh)).To(BeNil())

				// Reconcile updated BMH
				result, err = bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Get updated BMH
				updatedBMH = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())

				// Ensure 'status' annotation is updated
				updatedStatusJson, err := json.Marshal(updatedBMH.Status)
				Expect(err).To(BeNil())
				Expect(updatedStatusJson).To(Not(Equal(originalStatusJson)))
				Expect(updatedBMH.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION]).To(Equal(string(updatedStatusJson)))

				// Ensure the agent gets approved
				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.Approved).To(BeTrue())
			})

			It("should keep paused and status annotations if already exist", func() {
				// Create BMH
				bmh.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
				statusJson, err := json.Marshal(bmh.Status)
				Expect(err).To(BeNil())
				bmh.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION] = string(statusJson)
				Expect(c.Create(ctx, bmh)).To(Succeed())

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Get updated BMH
				updatedBMH = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())

				// Ensure 'paused' annotation exists
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION]).To(Equal("assisted-service-controller"))

				// Ensure 'status' annotation exists
				statusJson, err = json.Marshal(updatedBMH.Status)
				Expect(err).To(BeNil())
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_STATUS_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION]).To(Equal(string(statusJson)))

				// Ensure the agent gets approved
				updatedAgent := &v1beta1.Agent{}
				err = c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)
				Expect(err).To(BeNil())
				Expect(updatedAgent.Spec.Approved).To(BeTrue())
			})

			It("should keep provisioned state when adding cluster-reference annotation", func() {
				// Add 'cluster-reference' annotation
				clusterRef := fmt.Sprintf("%s/%s", testNamespace, "testCluster")
				bmh.ObjectMeta.Annotations[BMH_CLUSTER_REFERENCE] = clusterRef

				// Add 'paused' annotation
				bmh.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"

				// Add 'status' annotation
				originalStatusJson, err := json.Marshal(bmh.Status)
				Expect(err).To(BeNil())
				bmh.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION] = string(originalStatusJson)

				// Create BMH
				Expect(c.Create(ctx, bmh)).To(Succeed())

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Get updated BMH
				updatedBMH = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())

				// Ensure annotations exist
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_CLUSTER_REFERENCE))
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_STATUS_ANNOTATION))

				// Ensure BMH is in 'provisioned' state
				Expect(updatedBMH.Status.Provisioning.State).To(Equal(bmh_v1alpha1.StateProvisioned))
			})

			It("should not add paused annotation if the BMH is not detached", func() {
				// Create BMH
				Expect(c.Create(ctx, bmh)).To(Succeed())
				bmh.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusOK

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Get updated BMH
				updatedBMH = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())

				// Ensure 'paused' annotation is not added
				Expect(bmh.ObjectMeta.Annotations).To(Not(HaveKey(BMH_PAUSED_ANNOTATION)))
			})
		})

		Context("when BMH's provisioning state is missing", func() {
			BeforeEach(func() {
				bmh.Status.Provisioning.State = bmh_v1alpha1.StateNone
				bmh.ObjectMeta.Annotations = make(map[string]string)
			})

			It("should remove paused annotation if also status annotation exists", func() {
				// Create BMH
				bmh.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
				statusJson, err := json.Marshal(bmh.Status)
				Expect(err).To(BeNil())
				bmh.ObjectMeta.Annotations[BMH_STATUS_ANNOTATION] = string(statusJson)
				Expect(c.Create(ctx, bmh)).To(Succeed())

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Get updated BMH
				updatedBMH = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())

				// Ensure 'paused' annotation is removed
				Expect(updatedBMH.ObjectMeta.Annotations).To(Not(HaveKey(BMH_PAUSED_ANNOTATION)))
			})

			It("should not remove paused annotation if status annotation doesn't exist", func() {
				// Create BMH
				bmh.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
				Expect(c.Create(ctx, bmh)).To(Succeed())

				// Reconcile BMH
				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				// Get updated BMH
				updatedBMH = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())

				// Ensure 'paused' annotation exists
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
			})
		})
	})

	Describe("Unbound Agent", func() {
		Context("when the BMH is provisioned", func() {
			var (
				bmh      *bmh_v1alpha1.BareMetalHost
				agent    *v1beta1.Agent
				infraEnv *v1beta1.InfraEnv
			)
			BeforeEach(func() {
				macStr := "12-34-56-78-9A-BC"
				agent = newAgent("bmac-agent", testNamespace, v1beta1.AgentSpec{})
				agent.Status.Inventory = v1beta1.HostInventory{
					ReportTime: &metav1.Time{Time: time.Now()},
					Memory: v1beta1.HostMemory{
						PhysicalBytes: 2,
					},
					Interfaces: []v1beta1.HostInterface{
						{
							Name: "eth0",
							IPV4Addresses: []string{
								"1.2.3.4",
							},
							IPV6Addresses: []string{
								"1001:db8::10/120",
							},
							MacAddress: macStr,
						},
					},
					Hostname: "worker",
				}
				infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
				infraEnv.Status.ISODownloadURL = "http://buzz.lightyear.io/discovery-image.iso"
				infraEnv.Status.CreatedTime = &metav1.Time{Time: time.Now().Add(-1 * time.Hour)}
				bmh = newBMH("bmh-reconcile", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: macStr})
				bmh.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
				bmh.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
				statusJson, err := json.Marshal(bmh.Status)
				Expect(err).To(BeNil())
				bmh.ObjectMeta.Labels = map[string]string{BMH_INFRA_ENV_LABEL: infraEnv.Name}
				bmh.ObjectMeta.Annotations = map[string]string{
					BMH_DETACHED_ANNOTATION:      "assisted-service-controller",
					BMH_PAUSED_ANNOTATION:        "assisted-service-controller",
					BMH_STATUS_ANNOTATION:        string(statusJson),
					BMH_SPOKE_CREATED_ANNOTATION: time.Now().String(),
				}
				bmh.Spec.Image = &bmh_v1alpha1.Image{
					URL: "http://buzz.lightyear.io/discovery-image.iso",
				}

				agent.Status.Conditions = []conditionsv1.Condition{
					{
						Type:   v1beta1.BoundCondition,
						Status: corev1.ConditionTrue,
						Reason: v1beta1.UnbindingPendingUserActionReason,
					},
				}
				Expect(c.Create(ctx, bmh)).To(BeNil())
				Expect(c.Create(ctx, infraEnv)).To(BeNil())
				Expect(c.Create(ctx, agent)).To(BeNil())
			})
			It("should reattach the BMH by removing annotations and clearing the Image field", func() {
				By("Reconciling the BMH")
				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedBMH := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())
				By("Checking that the annotations are removed")
				Expect(updatedBMH.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations).NotTo(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))
				By("Checking that the Image field is cleared")
				Expect(updatedBMH.Spec.Image).To(BeNil())

				By("Reconciling the BMH again should not re-add the removed annotations")
				result, err = bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedBMH = &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())

				By("Checking that the annotations are not re-added")
				Expect(updatedBMH.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations).NotTo(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))
				By("Checking that the Image field is not re-added")
				Expect(updatedBMH.Spec.Image).To(BeNil())
			})
			It("should not reattach if the BMH was not detached", func() {
				delete(bmh.ObjectMeta.Annotations, BMH_DETACHED_ANNOTATION)
				Expect(c.Update(ctx, bmh)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(bmh))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedBMH := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: bmh.Name, Namespace: testNamespace}, updatedBMH)
				Expect(err).To(BeNil())
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_STATUS_ANNOTATION))
				Expect(updatedBMH.ObjectMeta.Annotations).To(HaveKey(BMH_SPOKE_CREATED_ANNOTATION))
				Expect(updatedBMH.Spec.Image).NotTo(BeNil())
			})
		})
	})

	Describe("Multi-step mutation persistence", func() {
		It("should persist backup label, agent approval, and BMH label in one reconcile", func() {
			macStr := "12-34-56-78-9A-BC"

			agent := newAgent("bmac-agent-a1", testNamespace, v1beta1.AgentSpec{})
			agent.ObjectMeta.CreationTimestamp.Time = time.Now()
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL := "http://test.example.com/image.iso"
			infraEnv := newInfraEnvImage("testInfraEnv-a1", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &metav1.Time{Time: time.Now().Add(-10 * time.Hour)},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			// Pre-set image/annotations so reconcileBMH passes through without stopping.
			image := &bmh_v1alpha1.Image{URL: isoImageURL}
			host := newBMH("bmh-a1", &bmh_v1alpha1.BareMetalHostSpec{
				BootMACAddress:        macStr,
				Image:                 image,
				AutomatedCleaningMode: bmh_v1alpha1.CleaningModeDisabled,
			})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
			}
			host.ObjectMeta.Annotations = map[string]string{
				BMH_INSPECT_ANNOTATION: "disabled",
			}
			host.Status.Provisioning.State = bmh_v1alpha1.StateReady
			Expect(c.Create(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
			Expect(updatedHost.Labels).To(HaveKeyWithValue(BackupLabel, BackupLabelValue))
			Expect(updatedHost.Spec.Image).NotTo(BeNil())
			Expect(updatedHost.Spec.Image.URL).To(Equal(isoImageURL))
			Expect(updatedHost.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeDisabled))

			updatedAgent := &v1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).To(Succeed())
			Expect(updatedAgent.Spec.Approved).To(BeTrue())
			Expect(updatedAgent.ObjectMeta.Labels).To(HaveKeyWithValue(AGENT_BMH_LABEL, host.Name))
		})

		It("should persist finalizer, detached annotation, and paused annotation in one reconcile", func() {
			macStr := "AA-BB-CC-DD-EE-FF"

			agent := newAgent("bmac-agent-a2", testNamespace, v1beta1.AgentSpec{Approved: true})
			agent.ObjectMeta.CreationTimestamp.Time = time.Now()
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
			}
			agent.Status.Progress.CurrentStage = models.HostStageRebooting
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL := "http://test.example.com/image.iso"
			infraEnv := newInfraEnvImage("testInfraEnv-a2", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &metav1.Time{Time: time.Now().Add(-10 * time.Hour)},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			image := &bmh_v1alpha1.Image{URL: isoImageURL}
			host := newBMH("bmh-a2", &bmh_v1alpha1.BareMetalHostSpec{
				Image:          image,
				BootMACAddress: macStr,
			})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
			}
			// Simulate BMO having already set OperationalStatus after seeing the detached annotation.
			// StateProvisioned prevents removePausedAnnotation from stripping the paused annotation.
			host.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			Expect(c.Create(ctx, host)).To(BeNil())

			// Multiple reconciles needed to reach steady state.
			for range [3]int{} {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			}

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
			Expect(updatedHost.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME))
			Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
			Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
			Expect(updatedHost.ObjectMeta.Annotations).To(HaveKeyWithValue(BMH_PAUSED_ANNOTATION, "assisted-service-controller"))
		})

		It("should preserve annotations set by foreign controllers", func() {
			macStr := "FA-CE-FA-CE-FA-CE"

			agent := newAgent("bmac-agent-foreign", testNamespace, v1beta1.AgentSpec{})
			agent.ObjectMeta.CreationTimestamp.Time = time.Now()
			agent.ObjectMeta.Annotations = map[string]string{
				"foreign.example.com/managed-by": "other-controller",
				"another.io/config":              "keep-this",
			}
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL := "http://test.example.com/image.iso"
			infraEnv := newInfraEnvImage("testInfraEnv-foreign", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &metav1.Time{Time: time.Now().Add(-10 * time.Hour)},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			image := &bmh_v1alpha1.Image{URL: isoImageURL}
			host := newBMH("bmh-foreign", &bmh_v1alpha1.BareMetalHostSpec{
				BootMACAddress:        macStr,
				Image:                 image,
				AutomatedCleaningMode: bmh_v1alpha1.CleaningModeDisabled,
			})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
			}
			host.ObjectMeta.Annotations = map[string]string{
				BMH_INSPECT_ANNOTATION:              "disabled",
				"foreign.example.com/owned-by":      "some-other-operator",
				"metal3.io/some-foreign-annotation": "preserve-me",
			}
			host.Status.Provisioning.State = bmh_v1alpha1.StateReady
			Expect(c.Create(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
			// BMAC annotations were added
			Expect(updatedHost.Labels).To(HaveKeyWithValue(BackupLabel, BackupLabelValue))
			// Foreign annotations survived
			Expect(updatedHost.Annotations).To(HaveKeyWithValue("foreign.example.com/owned-by", "some-other-operator"))
			Expect(updatedHost.Annotations).To(HaveKeyWithValue("metal3.io/some-foreign-annotation", "preserve-me"))
			Expect(updatedHost.Annotations).To(HaveKeyWithValue(BMH_INSPECT_ANNOTATION, "disabled"))

			updatedAgent := &v1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).To(Succeed())
			// BMAC mutations applied
			Expect(updatedAgent.Spec.Approved).To(BeTrue())
			Expect(updatedAgent.ObjectMeta.Labels).To(HaveKeyWithValue(AGENT_BMH_LABEL, host.Name))
			// Foreign annotations survived
			Expect(updatedAgent.Annotations).To(HaveKeyWithValue("foreign.example.com/managed-by", "other-controller"))
			Expect(updatedAgent.Annotations).To(HaveKeyWithValue("another.io/config", "keep-this"))
		})
	})

	Describe("Idempotency", func() {
		It("second reconcile should be a no-op after initial setup", func() {
			macStr := "12-34-56-78-9A-BC"

			agent := newAgent("bmac-agent-b3", testNamespace, v1beta1.AgentSpec{})
			agent.ObjectMeta.CreationTimestamp.Time = time.Now()
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL := "http://test.example.com/image.iso"
			infraEnv := newInfraEnvImage("testInfraEnv-b3", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &metav1.Time{Time: time.Now().Add(-10 * time.Hour)},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			host := newBMH("bmh-b3", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: macStr})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
			}
			host.Status.Provisioning.State = bmh_v1alpha1.StateReady
			Expect(c.Create(ctx, host)).To(BeNil())

			// Multiple reconciles needed to reach steady state.
			for range [3]int{} {
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))
			}

			hostAfterFirst := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, hostAfterFirst)).To(Succeed())
			agentAfterFirst := &v1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, agentAfterFirst)).To(Succeed())

			Expect(agentAfterFirst.Spec.Approved).To(BeTrue())
			Expect(agentAfterFirst.ObjectMeta.Labels).To(HaveKey(AGENT_BMH_LABEL))

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			hostAfterSecond := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, hostAfterSecond)).To(Succeed())
			agentAfterSecond := &v1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, agentAfterSecond)).To(Succeed())

			Expect(hostAfterSecond.Spec.Image.URL).To(Equal(hostAfterFirst.Spec.Image.URL))
			Expect(hostAfterSecond.Labels).To(Equal(hostAfterFirst.Labels))
			Expect(hostAfterSecond.Spec.AutomatedCleaningMode).To(Equal(hostAfterFirst.Spec.AutomatedCleaningMode))
			Expect(agentAfterSecond.Spec.Approved).To(Equal(agentAfterFirst.Spec.Approved))
			Expect(agentAfterSecond.ObjectMeta.Labels[AGENT_BMH_LABEL]).To(Equal(agentAfterFirst.ObjectMeta.Labels[AGENT_BMH_LABEL]))

			Expect(hostAfterSecond.ResourceVersion).To(Equal(hostAfterFirst.ResourceVersion))
			Expect(agentAfterSecond.ResourceVersion).To(Equal(agentAfterFirst.ResourceVersion))
		})

		It("should not modify an already-detached BMH with finalizer and paused annotations", func() {
			macStr := "AA-BB-CC-DD-EE-F1"

			agent := newAgent("bmac-agent-b4", testNamespace, v1beta1.AgentSpec{Approved: true})
			agent.ObjectMeta.CreationTimestamp.Time = time.Now()
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
			}
			agent.Status.Progress.CurrentStage = models.HostStageRebooting
			Expect(c.Create(ctx, agent)).To(BeNil())

			isoImageURL := "http://test.example.com/image.iso"
			infraEnv := newInfraEnvImage("testInfraEnv-b4", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &metav1.Time{Time: time.Now().Add(-10 * time.Hour)},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			image := &bmh_v1alpha1.Image{URL: isoImageURL}
			host := newBMH("bmh-b4", &bmh_v1alpha1.BareMetalHostSpec{
				Image:          image,
				BootMACAddress: macStr,
			})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
				BackupLabel:         BackupLabelValue,
			}
			host.ObjectMeta.Annotations = map[string]string{
				BMH_DETACHED_ANNOTATION:         "assisted-service-controller",
				BMH_PAUSED_ANNOTATION:           "assisted-service-controller",
				BMH_HARDWARE_DETAILS_ANNOTATION: "{}",
				BMH_INSPECT_ANNOTATION:          "disabled",
			}
			host.Spec.ConsumerRef = &corev1.ObjectReference{
				APIVersion: aiv1beta1.GroupVersion.String(),
				Kind:       "InfraEnv",
				Namespace:  testNamespace,
				Name:       infraEnv.Name,
				UID:        infraEnv.UID,
			}
			host.ObjectMeta.Annotations[BMH_CONSUMER_CLAIM_ANNOTATION] = recordedBMHClaimReceipt(&corev1.ObjectReference{Namespace: testNamespace, Name: infraEnv.Name, UID: infraEnv.UID})
			host.ObjectMeta.Finalizers = []string{BMH_FINALIZER_NAME}
			Expect(c.Create(ctx, host)).To(BeNil())

			hostBefore := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, hostBefore)).To(Succeed())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			hostAfter := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, hostAfter)).To(Succeed())

			Expect(hostAfter.ObjectMeta.Annotations).To(HaveKeyWithValue(BMH_DETACHED_ANNOTATION, "assisted-service-controller"))
			Expect(hostAfter.ObjectMeta.Annotations).To(HaveKeyWithValue(BMH_PAUSED_ANNOTATION, "assisted-service-controller"))
			Expect(hostAfter.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME))
			Expect(hostAfter.ResourceVersion).To(Equal(hostBefore.ResourceVersion))
		})
	})

	Describe("Stop semantics", func() {
		It("should not approve agent when InfraEnv does not exist", func() {
			macStr := "12-34-56-78-9A-BC"

			agent := newAgent("bmac-agent-c5", testNamespace, v1beta1.AgentSpec{})
			agent.ObjectMeta.CreationTimestamp.Time = time.Now()
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			// BMH references a non-existent InfraEnv
			host := newBMH("bmh-c5", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: macStr})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: "non-existent-infraenv",
			}
			Expect(c.Create(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedAgent := &v1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, updatedAgent)).To(Succeed())
			Expect(updatedAgent.Spec.Approved).To(BeFalse())
			Expect(updatedAgent.ObjectMeta.Labels).NotTo(HaveKey(AGENT_BMH_LABEL))
		})

		It("should not update ISO URL on a detached BMH", func() {
			macStr := "AA-BB-CC-DD-EE-F2"

			agent := newAgent("bmac-agent-c6", testNamespace, v1beta1.AgentSpec{Approved: true})
			agent.ObjectMeta.CreationTimestamp.Time = time.Now()
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						Name:       "eth0",
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			oldURL := "http://test.example.com/old-image.iso"
			newURL := "http://test.example.com/new-image.iso"
			infraEnv := newInfraEnvImage("testInfraEnv-c6", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: newURL,
				CreatedTime:    &metav1.Time{Time: time.Now().Add(-10 * time.Hour)},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			image := &bmh_v1alpha1.Image{URL: oldURL}
			host := newBMH("bmh-c6", &bmh_v1alpha1.BareMetalHostSpec{
				Image:          image,
				BootMACAddress: macStr,
			})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
			}
			host.ObjectMeta.Annotations = map[string]string{
				BMH_DETACHED_ANNOTATION: "assisted-service-controller",
			}
			host.ObjectMeta.Finalizers = []string{BMH_FINALIZER_NAME}
			Expect(c.Create(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
			Expect(updatedHost.Spec.Image.URL).To(Equal(oldURL))
			Expect(updatedHost.Spec.Image.URL).NotTo(Equal(newURL))
		})

		It("should update BMH with ISO URL but not create agent labels when no agent matches", func() {
			isoImageURL := "http://test.example.com/image.iso"
			infraEnv := newInfraEnvImage("testInfraEnv-c7", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &metav1.Time{Time: time.Now().Add(-10 * time.Hour)},
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			// BMH with a MAC that does not match any agent
			host := newBMH("bmh-c7", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "FF-FF-FF-FF-FF-FF"})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
			}
			host.Status.Provisioning.State = bmh_v1alpha1.StateReady
			Expect(c.Create(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
			Expect(updatedHost.Spec.Image).NotTo(BeNil())
			Expect(updatedHost.Spec.Image.URL).To(Equal(isoImageURL))

			agentList := v1beta1.AgentList{}
			Expect(c.List(ctx, &agentList, client.InNamespace(testNamespace))).To(Succeed())
			for _, a := range agentList.Items {
				Expect(a.ObjectMeta.Labels).NotTo(HaveKey(AGENT_BMH_LABEL))
			}
		})
	})

	Describe("Error propagation", func() {
		It("should return an error when client Get fails for the InfraEnv", func() {
			mockClient := NewMockK8sClient(mockCtrl)

			originalClient := bmhr.Client
			originalAPIReader := bmhr.APIReader
			bmhr.Client = mockClient
			bmhr.APIReader = mockClient
			defer func() { bmhr.Client = originalClient; bmhr.APIReader = originalAPIReader }()

			host := newBMH("bmh-d8", &bmh_v1alpha1.BareMetalHostSpec{})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: "some-infraenv",
			}
			Expect(c.Create(ctx, host)).To(BeNil())

			mockClient.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(types.NamespacedName{}), gomock.AssignableToTypeOf(&bmh_v1alpha1.BareMetalHost{})).DoAndReturn(
				func(ctx context.Context, name types.NamespacedName, bmh *bmh_v1alpha1.BareMetalHost, opts ...client.GetOption) error {
					return c.Get(ctx, name, bmh, opts...)
				},
			)
			mockClient.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(types.NamespacedName{}), gomock.AssignableToTypeOf(&v1beta1.InfraEnv{})).Return(
				fmt.Errorf("simulated API server error"),
			)

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("simulated API server error"))
		})

		It("should return requeue when InfraEnv image was created recently and BMH should have finalizer", func() {
			isoImageURL := "http://test.example.com/fresh-image.iso"
			infraEnv := newInfraEnvImage("testInfraEnv-d9", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &metav1.Time{Time: time.Now()}, // very recent
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())

			host := newBMH("bmh-d9", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "FF-FF-FF-FF-FF-FE"})
			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
			}
			host.Status.Provisioning.State = bmh_v1alpha1.StateReady
			Expect(c.Create(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())
			Expect(updatedHost.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME))
		})
	})
})

var _ = Describe("bmac reconcile - converged flow enabled", func() {
	var (
		c        client.Client
		bmhr     *BMACReconciler
		ctx      = context.Background()
		mockCtrl *gomock.Controller
	)

	BeforeEach(func() {
		schemes := GetKubeClientSchemes()
		c = fakeclient.NewClientBuilder().WithScheme(schemes).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		bmhr = &BMACReconciler{
			Client:               c,
			APIReader:            c,
			Scheme:               scheme.Scheme,
			Log:                  common.GetTestLog(),
			spokeClient:          fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
			ConvergedFlowEnabled: true,
			PauseProvisionedBMHs: true,
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Context("when BMH does not have InfraEnv label", func() {
		var host *bmh_v1alpha1.BareMetalHost

		BeforeEach(func() {
			host = newBMH("bmh-without-infraenv", &bmh_v1alpha1.BareMetalHostSpec{})
			host.Status.Provisioning.State = bmh_v1alpha1.StateReady
			Expect(c.Create(ctx, host)).To(BeNil())
		})

		It("should not add backup label to BMH", func() {
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Labels).NotTo(HaveKey(BackupLabel))
		})
	})

	Context("with an existing infraEnv with ISODownloadURL", func() {
		var infraEnv *v1beta1.InfraEnv
		var isoImageURL string
		var isoTimestamp metav1.Time
		var host *bmh_v1alpha1.BareMetalHost

		BeforeEach(func() {
			isoImageURL = "http://buzz.lightyear.io/discovery-image.iso"
			isoTimestamp = metav1.Time{Time: time.Now().Add(-10 * time.Hour)}
			infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &isoTimestamp,
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			host = newBMH("bmh-reconcile", &bmh_v1alpha1.BareMetalHostSpec{})
			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = "testInfraEnv"
			host.ObjectMeta.Labels = labels
			Expect(c.Create(ctx, host)).To(BeNil())
		})

		AfterEach(func() {
			Expect(c.Delete(ctx, infraEnv)).ShouldNot(HaveOccurred())
		})

		It("should add backup label to BMH", func() {
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Labels).To(HaveKeyWithValue(BackupLabel, BackupLabelValue))
		})

		It("should not disable the BMH hardware inspection", func() {
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			// the only annotation is the claim receipt recorded by the reconcile itself
			Expect(updatedHost.ObjectMeta.Annotations).To(Equal(map[string]string{
				BMH_CONSUMER_CLAIM_ANNOTATION: recordedBMHClaimReceipt(&corev1.ObjectReference{Namespace: testNamespace, Name: infraEnv.Name, UID: infraEnv.UID}),
			}), "should not disable the BMH hardware inspection")
		})

		It("should not disable cleaning in the BMH", func() {

			host.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeMetadata
			Expect(c.Update(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeMetadata))
			// check that the host isn't detached; the only annotation is the claim receipt
			Expect(updatedHost.ObjectMeta.Annotations).To(Equal(map[string]string{
				BMH_CONSUMER_CLAIM_ANNOTATION: recordedBMHClaimReceipt(&corev1.ObjectReference{Namespace: testNamespace, Name: infraEnv.Name, UID: infraEnv.UID}),
			}), "should not disable cleaning in the BMH")
		})

		It("should set custom deploy method in the BMH when PPI is ready with assisted-service image", func() {
			// Create PPI with the Ready condition set by the assisted-service PPI controller
			ppi := &bmh_v1alpha1.PreprovisioningImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      host.Name,
					Namespace: host.Namespace,
				},
				Status: bmh_v1alpha1.PreprovisioningImageStatus{
					ImageUrl: isoImageURL,
					Conditions: []metav1.Condition{
						{
							Type:   string(bmh_v1alpha1.ConditionImageReady),
							Status: metav1.ConditionTrue,
							Reason: aiv1beta1.InfraEnvAvailableReason,
						},
					},
				},
			}
			Expect(c.Create(ctx, ppi)).To(BeNil())

			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{}
			Expect(c.Update(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Spec.CustomDeploy.Method).To(Equal(ASSISTED_DEPLOY_METHOD))
			// check that the host isn't detached; the only annotation is the claim receipt
			Expect(updatedHost.ObjectMeta.Annotations).To(Equal(map[string]string{
				BMH_CONSUMER_CLAIM_ANNOTATION: recordedBMHClaimReceipt(&corev1.ObjectReference{Namespace: testNamespace, Name: infraEnv.Name, UID: infraEnv.UID}),
			}), "should set custom deploy method in the BMH when PPI is ready with assisted-service image")
		})

		It("should not set custom deploy method when PPI does not exist", func() {
			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{}
			Expect(c.Update(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Spec.CustomDeploy.Method).ToNot(Equal(ASSISTED_DEPLOY_METHOD))
		})

		It("should not set custom deploy method when PPI is ready but set by BMO (not assisted-service)", func() {
			// Create PPI with BMO's IPA image and BMO's Ready condition (reason=ImageSuccess)
			ppi := &bmh_v1alpha1.PreprovisioningImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      host.Name,
					Namespace: host.Namespace,
				},
				Status: bmh_v1alpha1.PreprovisioningImageStatus{
					ImageUrl: "http://metal3-image-customization-service.openshift-machine-api.svc.cluster.local/some-ipa-image",
					Conditions: []metav1.Condition{
						{
							Type:   string(bmh_v1alpha1.ConditionImageReady),
							Status: metav1.ConditionTrue,
							Reason: "ImageSuccess",
						},
					},
				},
			}
			Expect(c.Create(ctx, ppi)).To(BeNil())

			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{}
			Expect(c.Update(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Spec.CustomDeploy.Method).ToNot(Equal(ASSISTED_DEPLOY_METHOD))
		})

		It("should not set custom deploy method when PPI Ready condition is not true", func() {
			// Create PPI with Ready=False (image not yet available)
			ppi := &bmh_v1alpha1.PreprovisioningImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      host.Name,
					Namespace: host.Namespace,
				},
				Status: bmh_v1alpha1.PreprovisioningImageStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(bmh_v1alpha1.ConditionImageReady),
							Status: metav1.ConditionFalse,
							Reason: "WaitingForInfraEnvImageToBeCreated",
						},
					},
				},
			}
			Expect(c.Create(ctx, ppi)).To(BeNil())

			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{}
			Expect(c.Update(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Spec.CustomDeploy.Method).ToNot(Equal(ASSISTED_DEPLOY_METHOD))
		})
		Context("with a provisioned agent", func() {
			var agent *v1beta1.Agent

			BeforeEach(func() {
				agentSpec := v1beta1.AgentSpec{
					Approved: true,
				}
				agent = newAgent("bmac-agent", testNamespace, agentSpec)
				macStr := "12-34-56-78-9A-BC"
				agent.Status.Inventory = v1beta1.HostInventory{
					Interfaces: []v1beta1.HostInterface{
						{
							MacAddress: macStr,
						},
					},
				}
				Expect(c.Create(ctx, agent)).To(BeNil())

				host.Spec.BootMACAddress = macStr
				host.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeDisabled
				host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{Method: ASSISTED_DEPLOY_METHOD}
				host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			})
			It("should set detached annotation on the BMH", func() {
				Expect(c.Update(ctx, host)).To(BeNil())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
				Expect(err).To(BeNil())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))

				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
			})
			It("sets the detached annotation metadata with the BMH delete annotation", func() {
				host.Annotations = map[string]string{BMH_DELETE_ANNOTATION: "true"}
				Expect(c.Update(ctx, host)).To(Succeed())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				Expect(c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)).To(Succeed())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))

				args := &bmh_v1alpha1.DetachedAnnotationArguments{}
				Expect(json.Unmarshal([]byte(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]), &args)).To(Succeed())
				Expect(string(args.DeleteAction)).To(Equal(bmh_v1alpha1.DetachedDeleteActionDelay))
			})
			It("removes the metadata when the delete annotation is removed", func() {
				args := &bmh_v1alpha1.DetachedAnnotationArguments{
					DeleteAction: bmh_v1alpha1.DetachedDeleteActionDelay,
				}
				data, err := json.Marshal(args)
				Expect(err).To(BeNil())
				host.Annotations = map[string]string{BMH_DETACHED_ANNOTATION: string(data)}
				Expect(c.Update(ctx, host)).To(Succeed())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				Expect(c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)).To(Succeed())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))

				Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
			})
			It("adds the metadata when detached annotation is already present and the delete annotation is also present", func() {
				host.Annotations = map[string]string{
					BMH_DELETE_ANNOTATION:   "true",
					BMH_DETACHED_ANNOTATION: "assisted-service-controller",
				}
				Expect(c.Update(ctx, host)).To(Succeed())

				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).To(BeNil())
				Expect(result).To(Equal(ctrl.Result{}))

				updatedHost := &bmh_v1alpha1.BareMetalHost{}
				Expect(c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)).To(Succeed())
				Expect(updatedHost.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))

				args := &bmh_v1alpha1.DetachedAnnotationArguments{}
				Expect(json.Unmarshal([]byte(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]), &args)).To(Succeed())
				Expect(string(args.DeleteAction)).To(Equal(bmh_v1alpha1.DetachedDeleteActionDelay))
			})
			Context("when the agent is unbinding-pending-user-action", func() {
				BeforeEach(func() {
					agent.Status.Conditions = []conditionsv1.Condition{
						{
							Type:   v1beta1.BoundCondition,
							Status: corev1.ConditionTrue,
							Reason: v1beta1.UnbindingPendingUserActionReason,
						},
					}
					Expect(c.Update(ctx, agent)).To(BeNil())
				})
				It("clears customDeploy and unsets detached", func() {
					host.Annotations = map[string]string{
						BMH_DETACHED_ANNOTATION: "assisted-service-controller",
					}
					Expect(c.Update(ctx, host)).To(Succeed())

					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedHost := &bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)).To(BeNil())
					Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_DETACHED_ANNOTATION))
					Expect(updatedHost.ObjectMeta.Annotations).ToNot(HaveKey(BMH_PAUSED_ANNOTATION))
					Expect(updatedHost.Spec.CustomDeploy).To(BeNil())
				})
				It("resets customDeploy when the BMH is available", func() {
					// Create PPI with the Ready condition set by assisted-service
					ppi := &bmh_v1alpha1.PreprovisioningImage{
						ObjectMeta: metav1.ObjectMeta{
							Name:      host.Name,
							Namespace: host.Namespace,
						},
						Status: bmh_v1alpha1.PreprovisioningImageStatus{
							ImageUrl: isoImageURL,
							Conditions: []metav1.Condition{
								{
									Type:   string(bmh_v1alpha1.ConditionImageReady),
									Status: metav1.ConditionTrue,
									Reason: aiv1beta1.InfraEnvAvailableReason,
								},
							},
						},
					}
					Expect(c.Create(ctx, ppi)).To(BeNil())

					host.Spec.CustomDeploy = nil
					host.Status.Provisioning.State = bmh_v1alpha1.StateAvailable
					Expect(c.Update(ctx, host)).To(Succeed())

					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedHost := &bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)).To(BeNil())
					Expect(updatedHost.Spec.CustomDeploy).To(HaveValue(Equal(bmh_v1alpha1.CustomDeploy{Method: ASSISTED_DEPLOY_METHOD})))
				})
				It("doesn't reset customDeploy when the BMH is deprovisioning", func() {
					host.Spec.CustomDeploy = nil
					host.Status.Provisioning.State = bmh_v1alpha1.StateDeprovisioning
					Expect(c.Update(ctx, host)).To(Succeed())

					result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
					Expect(err).To(BeNil())
					Expect(result).To(Equal(ctrl.Result{}))

					updatedHost := &bmh_v1alpha1.BareMetalHost{}
					Expect(c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)).To(BeNil())
					Expect(updatedHost.Spec.CustomDeploy).To(BeNil())
				})
			})
		})

		It("should not set detached annotation on the BMH, BMH is still preparing", func() {
			agentSpec := v1beta1.AgentSpec{
				Approved: true,
			}
			agent := newAgent("bmac-agent", testNamespace, agentSpec)
			macStr := "12-34-56-78-9A-BC"
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())

			host.Spec.BootMACAddress = macStr
			host.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeDisabled
			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{Method: ASSISTED_DEPLOY_METHOD}
			host.Status.Provisioning.State = bmh_v1alpha1.StatePreparing
			Expect(c.Update(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.ObjectMeta.Annotations).To(Not(HaveKey(BMH_DETACHED_ANNOTATION)))
		})
		It("should not set the ISODownloadURL in the BMH", func() {
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Spec.Image).To(BeNil())
		})

		It("should not set custom deploy method in case the BMH is detached", func() {
			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{}
			delete(host.ObjectMeta.Labels, BMH_INFRA_ENV_LABEL)
			host.ObjectMeta.Annotations = make(map[string]string)
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = "assisted-service-controller"
			Expect(c.Update(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Spec.CustomDeploy.Method).ToNot(Equal(ASSISTED_DEPLOY_METHOD))
			// check that the host is still detached
			Expect(updatedHost.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("assisted-service-controller"))
		})

		It("should not set custom deploy method in case the BMH doesn't have InfraEnv label", func() {
			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{}
			delete(host.ObjectMeta.Labels, BMH_INFRA_ENV_LABEL)
			Expect(c.Update(ctx, host)).To(BeNil())

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: "bmh-reconcile", Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Spec.CustomDeploy.Method).ToNot(Equal(ASSISTED_DEPLOY_METHOD))
			// check that the host isn't detached
			Expect(updatedHost.ObjectMeta.Annotations).To(BeNil())
		})
	})
	Context("host management feature", func() {
		var infraEnv *v1beta1.InfraEnv
		var isoImageURL string
		var isoTimestamp metav1.Time
		var host *bmh_v1alpha1.BareMetalHost
		var agent *aiv1beta1.Agent

		BeforeEach(func() {
			agentSpec := v1beta1.AgentSpec{
				Approved: true,
			}
			agent = newAgent("bmac-agent", testNamespace, agentSpec)
			macStr := "12-34-56-78-9A-BC"
			agent.Status.Inventory = v1beta1.HostInventory{
				Interfaces: []v1beta1.HostInterface{
					{
						MacAddress: macStr,
					},
				},
			}
			Expect(c.Create(ctx, agent)).To(BeNil())
			isoImageURL = "http://buzz.lightyear.io/discovery-image.iso"
			isoTimestamp = metav1.Time{Time: time.Now().Add(-10 * time.Hour)}
			infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, v1beta1.InfraEnvSpec{})
			infraEnv.Status = v1beta1.InfraEnvStatus{
				ISODownloadURL: isoImageURL,
				CreatedTime:    &isoTimestamp,
			}
			Expect(c.Create(ctx, infraEnv)).To(BeNil())
			host = newBMH("bmh-reconcile", &bmh_v1alpha1.BareMetalHostSpec{})
			labels := make(map[string]string)
			labels[BMH_INFRA_ENV_LABEL] = "testInfraEnv"
			host.ObjectMeta.Labels = labels
			host.Spec.BootMACAddress = macStr
			host.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeDisabled
			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{Method: ASSISTED_DEPLOY_METHOD}
			Expect(c.Create(ctx, host)).To(BeNil())
		})

		AfterEach(func() {
			Expect(c.Delete(ctx, infraEnv)).ShouldNot(HaveOccurred())
		})
		It("should not remove paused and detached annotations when host management is not enabled", func() {
			// Update BMH
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			host.ObjectMeta.Annotations = make(map[string]string)
			host.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = "assisted-service-controller"
			Expect(c.Update(ctx, host)).To(Succeed())

			// Reconcile BMH
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH still has the paused and detached annotations
			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
			Expect(updatedHost.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
		})
		It("should remove paused and detached annotations when host management is enabled", func() {
			// Update BMH
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			host.ObjectMeta.Annotations = make(map[string]string)
			host.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = "assisted-service-controller"
			host.ObjectMeta.Annotations[BMH_HOST_MANAGEMENT_ANNOTATION] = "true"
			Expect(c.Update(ctx, host)).To(Succeed())

			// Reconcile BMH
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH has the paused and detached annotations removed
			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})
		It("should set paused and detached annotations when host management is disabled after it was enabled", func() {
			// Update BMH
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			host.ObjectMeta.Annotations = make(map[string]string)
			host.ObjectMeta.Annotations[BMH_HOST_MANAGEMENT_ANNOTATION] = "true"
			Expect(c.Update(ctx, host)).To(Succeed())

			// Reconcile BMH when host management enabled
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH doesn't have the paused and detached annotations
			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))

			// Remove the host management annotation
			delete(updatedHost.Annotations, BMH_HOST_MANAGEMENT_ANNOTATION)
			Expect(c.Update(ctx, updatedHost)).To(Succeed())

			// Reconcile BMH when host management annotation is removed
			result, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH has the detached annotation
			updatedHost = &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))

			// Simulate BMH's operational status is detached
			updatedHost.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
			Expect(c.Update(ctx, updatedHost)).To(Succeed())

			// Reconcile BMH when detached
			result, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH has both the paused and detached annotations
			updatedHost = &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
			Expect(updatedHost.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
		})
		It("should not change the annotations when host management is enabled, but the BMH does not need paused/detached yet (aka not provisioned)", func() {
			// Update BMH
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			host.ObjectMeta.Annotations = make(map[string]string)
			host.ObjectMeta.Annotations[BMH_HOST_MANAGEMENT_ANNOTATION] = "true"
			Expect(c.Update(ctx, host)).To(Succeed())

			// Reconcile BMH when host management enabled
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH doesn't have the paused and detached annotations
			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})
		It("should not add paused/detached annotations when host management is enabled and the BMH changes state not provisioned -> provisioned", func() {
			// Update BMH
			host.Status.Provisioning.State = bmh_v1alpha1.StateNone
			host.ObjectMeta.Annotations = make(map[string]string)
			host.ObjectMeta.Annotations[BMH_HOST_MANAGEMENT_ANNOTATION] = "true"
			Expect(c.Update(ctx, host)).To(Succeed())

			// Reconcile BMH when host management is enabled
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH doesn't have the paused and detached annotations
			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))

			// Update state of BMH to provisioned
			updatedHost.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			Expect(c.Update(ctx, updatedHost)).To(Succeed())

			// Reconcile BMH when it's provisioned and host management is enabled
			result, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH doesn't have the paused and detached annotations
			updatedHost = &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})
		It("should fail to remove paused and detached annotations when host management is enabled, but the bmh has delete annotation set", func() {
			// Update BMH
			host.Status.Provisioning.State = bmh_v1alpha1.StateNone
			host.ObjectMeta.Annotations = make(map[string]string)
			host.ObjectMeta.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = "assisted-service-controller"
			host.ObjectMeta.Annotations[BMH_HOST_MANAGEMENT_ANNOTATION] = "true"
			host.ObjectMeta.Annotations[BMH_DELETE_ANNOTATION] = "true"
			Expect(c.Update(ctx, host)).To(Succeed())

			// Reconcile BMH
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())
			Expect(result).To(Equal(ctrl.Result{}))

			// Check that the BMH still has the paused and detached annotations
			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			err = c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)
			Expect(err).To(BeNil())
			Expect(updatedHost.Annotations).NotTo(BeNil())
			Expect(updatedHost.Annotations).To(HaveKey(BMH_PAUSED_ANNOTATION))
			Expect(updatedHost.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))

		})
	})
})

var _ = Describe("handleBMHFinalizer", func() {
	var (
		bmhr              *BMACReconciler
		ctx               = context.Background()
		mockCtrl          *gomock.Controller
		mockClient        *MockK8sClient
		mockDrainer       *MockDrainer
		mockClientFactory *spoke_k8s_client.MockSpokeK8sClientFactory
		bmh               *bmh_v1alpha1.BareMetalHost
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockClient = NewMockK8sClient(mockCtrl)
		mockDrainer = NewMockDrainer(mockCtrl)
		mockClientFactory = spoke_k8s_client.NewMockSpokeK8sClientFactory(mockCtrl)
		bmhr = &BMACReconciler{
			Client:                mockClient,
			APIReader:             mockClient,
			Scheme:                scheme.Scheme,
			Log:                   common.GetTestLog(),
			ConvergedFlowEnabled:  true,
			PauseProvisionedBMHs:  true,
			Drainer:               mockDrainer,
			SpokeK8sClientFactory: mockClientFactory,
		}
		bmh = newBMH("testBMH", &bmh_v1alpha1.BareMetalHostSpec{})
		bmh.Labels = map[string]string{BMH_INFRA_ENV_LABEL: "testInfraEnv"}
		bmh.Annotations = map[string]string{BMH_DELETE_ANNOTATION: "true"}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("doesn't run when converged flow is not enabled", func() {
		bmhr.ConvergedFlowEnabled = false
		mockClient.EXPECT().Update(gomock.Any(), gomock.Any()).Times(0)
		result := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
		Expect(result.Stop(ctx)).To(BeFalse())
		_, err := result.Result()
		Expect(err).NotTo(HaveOccurred())
	})

	It("doesn't run when the BMH is not annotated", func() {
		bmh.Annotations = nil
		mockClient.EXPECT().Update(gomock.Any(), gomock.Any()).Times(0)
		result := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
		Expect(result.Stop(ctx)).To(BeFalse())
		_, err := result.Result()
		Expect(err).NotTo(HaveOccurred())
	})

	It("adds the finalizer to the BMH when it doesn't exist", func() {
		res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
		Expect(bmh.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME))
		_, err := res.Result()
		Expect(err).NotTo(HaveOccurred())
	})

	It("doesn't update the BMH when the finalizer already exists", func() {
		bmh.ObjectMeta.Finalizers = []string{BMH_FINALIZER_NAME}
		res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
		_, err := res.Result()
		Expect(err).NotTo(HaveOccurred())
	})

	Context("BMH is being deleted", func() {
		BeforeEach(func() {
			now := metav1.Now()
			bmh.ObjectMeta.Finalizers = []string{BMH_FINALIZER_NAME}
			bmh.DeletionTimestamp = &now
		})

		It("removes the finalizer and detached", func() {
			args := &bmh_v1alpha1.DetachedAnnotationArguments{
				DeleteAction: bmh_v1alpha1.DetachedDeleteActionDelay,
			}
			data, err := json.Marshal(args)
			Expect(err).To(BeNil())
			setAnnotation(&bmh.ObjectMeta, BMH_DETACHED_ANNOTATION, string(data))
			setAnnotation(&bmh.ObjectMeta, BMH_PAUSED_ANNOTATION, "assisted-service-controller")

			res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
			Expect(bmh.GetFinalizers()).NotTo(ContainElement(BMH_FINALIZER_NAME))
			Expect(bmh.GetAnnotations()).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
			Expect(bmh.GetAnnotations()).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			_, err = res.Result()
			Expect(err).NotTo(HaveOccurred())
		})

		It("removes detached if the finalizer is already gone", func() {
			args := &bmh_v1alpha1.DetachedAnnotationArguments{
				DeleteAction: bmh_v1alpha1.DetachedDeleteActionDelay,
			}
			data, err := json.Marshal(args)
			Expect(err).To(BeNil())
			setAnnotation(&bmh.ObjectMeta, BMH_DETACHED_ANNOTATION, string(data))
			setAnnotation(&bmh.ObjectMeta, BMH_PAUSED_ANNOTATION, "assisted-service-controller")
			bmh.ObjectMeta.Finalizers = nil

			res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
			Expect(bmh.GetAnnotations()).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
			Expect(bmh.GetAnnotations()).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			_, err = res.Result()
			Expect(err).NotTo(HaveOccurred())
		})

		It("removes the finalizer and paused", func() {
			setAnnotation(&bmh.ObjectMeta, BMH_PAUSED_ANNOTATION, "assisted-service-controller")

			res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
			Expect(bmh.GetFinalizers()).NotTo(ContainElement(BMH_FINALIZER_NAME))
			Expect(bmh.GetAnnotations()).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			_, err := res.Result()
			Expect(err).NotTo(HaveOccurred())
		})

		It("removes paused if the finalizer is already gone", func() {
			setAnnotation(&bmh.ObjectMeta, BMH_PAUSED_ANNOTATION, "assisted-service-controller")
			bmh.ObjectMeta.Finalizers = nil

			res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
			Expect(bmh.GetAnnotations()).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
			_, err := res.Result()
			Expect(err).NotTo(HaveOccurred())
		})

		It("removes the finalizer without delete annotations or paused", func() {
			bmh.Annotations = nil
			bmh.ObjectMeta.Finalizers = []string{BMH_FINALIZER_NAME}
			res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
			Expect(bmh.GetFinalizers()).NotTo(ContainElement(BMH_FINALIZER_NAME))
			_, err := res.Result()
			Expect(err).NotTo(HaveOccurred())
		})

		It("removes the finalizer when infraenv is not set", func() {
			bmh.Annotations = nil
			bmh.Labels = nil
			bmh.ObjectMeta.Finalizers = []string{BMH_FINALIZER_NAME}
			res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, nil)
			Expect(bmh.GetFinalizers()).NotTo(ContainElement(BMH_FINALIZER_NAME))
			_, err := res.Result()
			Expect(err).NotTo(HaveOccurred())
		})

		Context("with a matching agent", func() {
			var (
				agent           *v1beta1.Agent
				mockSpokeClient *spoke_k8s_client.MockSpokeK8sClient
			)

			BeforeEach(func() {
				agentSpec := v1beta1.AgentSpec{
					ClusterDeploymentName: &v1beta1.ClusterReference{Name: "test-cluster", Namespace: testNamespace},
					Hostname:              "agent.example.com",
				}
				agent = newAgent("test-agent", testNamespace, agentSpec)
				agent.Status.Inventory = aiv1beta1.HostInventory{
					Interfaces: []aiv1beta1.HostInterface{{Name: "eth0", MacAddress: "12-34-56-78-9A-BC"}},
				}
				bmh.Spec.BootMACAddress = "12-34-56-78-9A-BC"
				mockSpokeClient = spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)

				// The drain gate authorizes work only for a claimed host; seed a
				// BMAC reservation for the selected environment and mock the
				// fresh InfraEnv re-read used to verify it.
				uid := types.UID("5f1c3d6e-9a8b-4c5d-a6b7-8c9d0e1f2a3b")
				bmh.Spec.ConsumerRef = &corev1.ObjectReference{
					APIVersion: aiv1beta1.GroupVersion.String(),
					Kind:       "InfraEnv",
					Namespace:  testNamespace,
					Name:       "testInfraEnv",
					UID:        uid,
				}
				bmh.ObjectMeta.Annotations[BMH_CONSUMER_CLAIM_ANNOTATION] = testNamespace + "/testInfraEnv@" + string(uid)
				envKey := types.NamespacedName{Name: "testInfraEnv", Namespace: testNamespace}
				mockClient.EXPECT().Get(ctx, envKey, gomock.AssignableToTypeOf(&aiv1beta1.InfraEnv{})).DoAndReturn(
					func(_ context.Context, _ client.ObjectKey, env *aiv1beta1.InfraEnv, _ ...client.GetOption) error {
						env.UID = uid
						return nil
					}).AnyTimes()
				mockClient.EXPECT().List(ctx, gomock.AssignableToTypeOf(&aiv1beta1.AgentList{}), client.InNamespace(testNamespace)).DoAndReturn(
					func(_ context.Context, list *aiv1beta1.AgentList, _ ...client.ListOption) error {
						list.Items = []aiv1beta1.Agent{*agent.DeepCopy()}
						return nil
					}).AnyTimes()
			})

			setupSpokeClient := func() {
				// mock clusterdeployment
				cdKey := types.NamespacedName{Name: agent.Spec.ClusterDeploymentName.Name, Namespace: testNamespace}
				mockClient.EXPECT().Get(ctx, cdKey, gomock.AssignableToTypeOf(&hivev1.ClusterDeployment{})).DoAndReturn(
					func(_ context.Context, key client.ObjectKey, cd *hivev1.ClusterDeployment, _ ...client.GetOption) error {
						cd.Spec.ClusterMetadata = &hivev1.ClusterMetadata{
							AdminKubeconfigSecretRef: corev1.LocalObjectReference{Name: "clusterKubeConfig"},
						}
						return nil
					},
				).AnyTimes()

				// mock secret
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
				)

				// mock client and clientset
				clientset := &kubernetes.Clientset{}
				mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
					func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
						Expect(secret.Data["kubeconfig"]).To(Equal([]byte("definitely_a_kubeconfig")))
						return mockSpokeClient, clientset, nil
					},
				)
			}

			validateStartAnnotation := func(annotations map[string]string) {
				startString, ok := annotations[BMH_NODE_DRAIN_START_ANNOTATION]
				Expect(ok).To(BeTrue())
				_, err := time.Parse(time.RFC3339, startString)
				Expect(err).NotTo(HaveOccurred())
			}

			It("deletes an unbound agent and removes the finalizer", func() {
				agent.Spec.ClusterDeploymentName = nil
				mockClient.EXPECT().Delete(ctx, gomock.AssignableToTypeOf(&v1beta1.Agent{})).Return(nil)

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				Expect(bmh.GetFinalizers()).NotTo(ContainElement(BMH_FINALIZER_NAME))
				_, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
			})

			It("drains the node", func() {
				setupSpokeClient()
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: agent.Spec.Hostname},
				}
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(node, nil)

				mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
				mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), agent.Spec.Hostname).Return(nil)

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				innerResult, err := res.Result()
				// After a successful drain, the BMH is configured for cleaning and
				// the flow waits for the BMH to reach StateDeleting before proceeding.
				Expect(innerResult.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes
				Expect(err).NotTo(HaveOccurred())

				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess))
				validateStartAnnotation(bmh.GetAnnotations())
			})

			It("requeues if the drain fails", func() {
				setupSpokeClient()
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: agent.Spec.Hostname},
				}
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(node, nil)

				mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
				mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), agent.Spec.Hostname).Return(fmt.Errorf("drain failed"))

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				innerResult, err := res.Result()
				Expect(innerResult.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes
				Expect(err).NotTo(HaveOccurred())

				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusInProgress))
				validateStartAnnotation(bmh.GetAnnotations())
			})

			It("sets an error if the node can't be found", func() {
				setupSpokeClient()
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(nil, fmt.Errorf("failed to find node"))

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				innerResult, err := res.Result()
				Expect(innerResult.Requeue).To(BeFalse()) //nolint:staticcheck // Deprecated but require more changes
				Expect(err).To(HaveOccurred())

				annotations := bmh.GetAnnotations()
				Expect(annotations).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, HavePrefix("failed to drain node")))
				validateStartAnnotation(bmh.GetAnnotations())
			})

			It("starts a fresh drain timeout when the recorded target does not match the selected Agent", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_TIMEOUT_ANNOTATION, "1m")
				startTimestamp := time.Now().UTC().Add(-time.Hour * 2).Truncate(time.Second).Format(time.RFC3339)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, "other/other-agent@deadbeef#other-node")
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess)

				setupSpokeClient()
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: agent.Spec.Hostname},
				}
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(node, nil)
				mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
				mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), agent.Spec.Hostname).Return(nil)

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				_, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				// The stale success and expired budget belong to a different
				// target; this Agent received a drain attempt.
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent)))
				start, present := bmh.GetAnnotations()[BMH_NODE_DRAIN_START_ANNOTATION]
				Expect(present).To(BeTrue())
				Expect(start).NotTo(Equal(startTimestamp))
			})

			It("resets the drain budget when the ClusterDeployment changes with a recorded in-progress status", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_TIMEOUT_ANNOTATION, "1m")
				startTimestamp := time.Now().UTC().Add(-time.Hour * 2).Truncate(time.Second).Format(time.RFC3339)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, "test-namespace/other-agent@66666666-6666-6666-6666-666666666666@other-ns/other-cd")
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusInProgress)

				setupSpokeClient()
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: agent.Spec.Hostname},
				}
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(node, nil)
				mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
				mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), agent.Spec.Hostname).Return(nil)

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				_, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent)))
				start, present := bmh.GetAnnotations()[BMH_NODE_DRAIN_START_ANNOTATION]
				Expect(present).To(BeTrue())
				Expect(start).NotTo(Equal(startTimestamp))
			})

			It("resets the drain budget when the ClusterDeployment changes with a recorded drain timeout", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_TIMEOUT_ANNOTATION, "1m")
				startTimestamp := time.Now().UTC().Add(-time.Hour * 2).Truncate(time.Second).Format(time.RFC3339)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, "test-namespace/other-agent@66666666-6666-6666-6666-666666666666@other-ns/other-cd")
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusTimeout)

				setupSpokeClient()
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: agent.Spec.Hostname},
				}
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(node, nil)
				mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
				mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), agent.Spec.Hostname).Return(nil)

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				_, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent)))
				start, present := bmh.GetAnnotations()[BMH_NODE_DRAIN_START_ANNOTATION]
				Expect(present).To(BeTrue())
				Expect(start).NotTo(Equal(startTimestamp))
			})

			It("inherits the drain budget when a new Agent re-registers under the same ClusterDeployment", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_TIMEOUT_ANNOTATION, "1m")
				startTimestamp := time.Now().UTC().Add(-time.Hour * 2).Truncate(time.Second).Format(time.RFC3339)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp)
				cdName := agent.Spec.ClusterDeploymentName.Namespace + "/" + agent.Spec.ClusterDeploymentName.Name
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, "test-namespace/other-agent@66666666-6666-6666-6666-666666666666@"+cdName)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusInProgress)

				// No drain mocks configured: an expired budget must trip the
				// timeout without attempting a drain on the new Agent.
				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				_, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusTimeout))
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp))
			})

			It("does not reuse a drain result that has no target recorded", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess)

				setupSpokeClient()
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: agent.Spec.Hostname},
				}
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(node, nil)
				mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
				mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), agent.Spec.Hostname).Return(nil)

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				_, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess))
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent)))
			})

			It("stops cleanly when the drain timeout annotation is malformed", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_TIMEOUT_ANNOTATION, "abc")
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, time.Now().UTC().Truncate(time.Second).Format(time.RFC3339))

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				innerResult, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				Expect(innerResult.Requeue).To(BeFalse()) //nolint:staticcheck // Deprecated but require more changes
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, HavePrefix("failed to check node drain timeout")))
			})

			It("times out a stuck drain that has no target annotation recorded", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_TIMEOUT_ANNOTATION, "1m")
				startTimestamp := time.Now().UTC().Add(-time.Minute * 2).Truncate(time.Second).Format(time.RFC3339)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusInProgress)

				// No drain target was recorded yet (as is the case during any
				// in-flight drain). The expired budget must trip the timeout;
				// no drain attempt must be made.
				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				_, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusTimeout))
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp))
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent)))
			})

			It("pins the drain target on the first drain attempt so retries keep the budget", func() {
				setupSpokeClient()
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: agent.Spec.Hostname},
				}
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(node, nil)
				mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
				mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), agent.Spec.Hostname).Return(fmt.Errorf("drain failed"))

				validateStartAnnotation := func() string {
					start := bmh.GetAnnotations()[BMH_NODE_DRAIN_START_ANNOTATION]
					Expect(start).NotTo(BeEmpty())
					return start
				}
				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				innerResult, err := res.Result()
				Expect(innerResult.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes
				Expect(err).NotTo(HaveOccurred())
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent)))
				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusInProgress))
				start := validateStartAnnotation()

				// Second reconcile: the recorded start and target are kept.
				setupSpokeClient()
				mockSpokeClient.EXPECT().GetNode(gomock.Any(), agent.Spec.Hostname).Return(node, nil)
				mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
				mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), agent.Spec.Hostname).Return(fmt.Errorf("drain failed"))
				res = bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				innerResult, err = res.Result()
				Expect(innerResult.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes
				Expect(err).NotTo(HaveOccurred())
				Expect(bmh.GetAnnotations()[BMH_NODE_DRAIN_START_ANNOTATION]).To(Equal(start))
				Expect(bmh.GetAnnotations()[BMH_NODE_DRAIN_AGENT_ANNOTATION]).To(Equal(drainTargetKey(agent)))
			})

			It("does not re-mark a completed drain as timed out when the budget has expired", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent))
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_TIMEOUT_ANNOTATION, "1m")
				startTimestamp := time.Now().UTC().Add(-time.Hour * 2).Truncate(time.Second).Format(time.RFC3339)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp)

				// No drain mocks are configured: the drain must not run, and
				// gomock will fail the test if it does.
				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				innerResult, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				Expect(innerResult.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes
				Expect(bmh.GetAnnotations()[BMH_NODE_DRAIN_STATUS_ANNOTATION]).To(Equal(drainStatusSuccess))
			})

			It("doesn't run drain if the operation times out", func() {
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_TIMEOUT_ANNOTATION, "1m")
				startTimestamp := time.Now().UTC().Add(-time.Minute * 2).Truncate(time.Second).Format(time.RFC3339)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, startTimestamp)
				setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent))

				res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
				innerResult, err := res.Result()
				// After drain timeout, the BMH is configured for cleaning and
				// the flow waits for the BMH to reach StateDeleting before proceeding.
				Expect(innerResult.Requeue).To(BeTrue()) //nolint:staticcheck // Deprecated but require more changes
				Expect(err).NotTo(HaveOccurred())

				Expect(bmh.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusTimeout))
			})

			Context("draining has succeeded", func() {
				BeforeEach(func() {
					setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess)
					setAnnotation(&bmh.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(agent))
				})

				It("sets the BMH to clean and deprovisions", func() {
					setAnnotation(&bmh.ObjectMeta, BMH_DETACHED_ANNOTATION, "assisted-service-controller")
					setAnnotation(&bmh.ObjectMeta, BMH_PAUSED_ANNOTATION, "assisted-service-controller")
					bmh.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeDisabled
					bmh.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{Method: ASSISTED_DEPLOY_METHOD}

					res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
					Expect(bmh.GetAnnotations()).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
					Expect(bmh.GetAnnotations()).NotTo(HaveKey(BMH_PAUSED_ANNOTATION))
					Expect(bmh.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeMetadata))
					_, err := res.Result()
					Expect(err).NotTo(HaveOccurred())
				})

				It("cleans, deletes agent, and removes finalizer in one call when BMH is already in StateDeleting", func() {
					bmh.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeDisabled
					bmh.Status.Provisioning.State = bmh_v1alpha1.StateDeleting
					mockClient.EXPECT().Delete(ctx, gomock.AssignableToTypeOf(&v1beta1.Agent{})).Return(nil)

					res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)

					// All three effects happen in a single call:
					Expect(bmh.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeMetadata))
					Expect(bmh.GetFinalizers()).NotTo(ContainElement(BMH_FINALIZER_NAME))
					_, err := res.Result()
					Expect(err).NotTo(HaveOccurred())
				})

				Context("after the BMH is set for cleaning", func() {
					BeforeEach(func() {
						bmh.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeMetadata
					})

					It("waits for the BMH to be deprovisioned", func() {
						mockClient.EXPECT().Update(ctx, gomock.AssignableToTypeOf(&v1beta1.Agent{})).Times(0)
						mockClient.EXPECT().Delete(ctx, gomock.AssignableToTypeOf(&v1beta1.Agent{})).Times(0)

						res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
						Expect(bmh.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME))
						Expect(res.Stop(ctx)).To(BeTrue())
						recResult, err := res.Result()
						Expect(err).NotTo(HaveOccurred())
						Expect(recResult.RequeueAfter).To(Equal(defaultRequeueAfterOnError))
					})

					Context("BMH is deleting", func() {
						BeforeEach(func() {
							bmh.Status.Provisioning.State = bmh_v1alpha1.StateDeleting
						})
						It("deletes the agent", func() {
							mockClient.EXPECT().Delete(ctx, gomock.AssignableToTypeOf(&v1beta1.Agent{})).Return(nil)

							res := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent)
							Expect(bmh.GetFinalizers()).NotTo(ContainElement(BMH_FINALIZER_NAME))
							_, err := res.Result()
							Expect(err).NotTo(HaveOccurred())
						})

						It("fails when deleting the agent fails", func() {
							mockClient.EXPECT().Delete(ctx, gomock.AssignableToTypeOf(&v1beta1.Agent{})).Return(fmt.Errorf("agent delete failed"))
							setAnnotation(&agent.ObjectMeta, BMH_FINALIZER_NAME, "true")
							_, err := bmhr.handleBMHFinalizer(ctx, bmhr.Log, bmh, agent).Result()
							Expect(err).To(HaveOccurred())
						})
					})
				})
			})
		})
	})
})

var _ = Describe("getChecksumAndURL", func() {
	var (
		bmhr        *BMACReconciler
		spokeClient client.Client
		ctx         = context.Background()
	)

	BeforeEach(func() {
		schemes := GetKubeClientSchemes()
		spokeClient = fakeclient.NewClientBuilder().WithScheme(schemes).Build()
		bmhr = &BMACReconciler{}
	})

	createMasterMachine := func(rawSpec []byte) {
		m := &machinev1beta1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "master-0",
				Namespace: OPENSHIFT_MACHINE_API_NAMESPACE,
				Labels:    map[string]string{MACHINE_TYPE: string(models.HostRoleMaster)},
			},
		}
		if rawSpec != nil {
			m.Spec.ProviderSpec.Value = &runtime.RawExtension{Raw: rawSpec}
		}
		Expect(spokeClient.Create(ctx, m)).To(Succeed())
	}

	It("returns error when no master machines exist", func() {
		_, _, err, stop := bmhr.getChecksumAndURL(ctx, spokeClient)
		Expect(err).To(HaveOccurred())
		Expect(stop).To(BeTrue())
	})

	It("returns error when ProviderSpec.Value is nil", func() {
		createMasterMachine(nil)
		_, _, err, stop := bmhr.getChecksumAndURL(ctx, spokeClient)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("nil ProviderSpec"))
		Expect(stop).To(BeFalse())
	})

	It("returns error when image field is null", func() {
		createMasterMachine([]byte(`{"image": null}`))
		_, _, err, stop := bmhr.getChecksumAndURL(ctx, spokeClient)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("missing 'image' field"))
		Expect(stop).To(BeFalse())
	})

	It("returns error when image field is absent", func() {
		createMasterMachine([]byte(`{}`))
		_, _, err, stop := bmhr.getChecksumAndURL(ctx, spokeClient)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("missing 'image' field"))
		Expect(stop).To(BeFalse())
	})

	It("returns error when image field is not a map", func() {
		createMasterMachine([]byte(`{"image": "not-a-map"}`))
		_, _, err, stop := bmhr.getChecksumAndURL(ctx, spokeClient)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unexpected type"))
		Expect(stop).To(BeFalse())
	})

	It("returns empty strings when checksum is missing (valid for customDeploy)", func() {
		createMasterMachine([]byte(`{"image": {"url": "http://example.com/image"}}`))
		checksum, url, err, stop := bmhr.getChecksumAndURL(ctx, spokeClient)
		Expect(err).ToNot(HaveOccurred())
		Expect(stop).To(BeFalse())
		Expect(checksum).To(Equal(""))
		Expect(url).To(Equal("http://example.com/image"))
	})

	It("returns empty strings when url is missing (valid for customDeploy)", func() {
		createMasterMachine([]byte(`{"image": {"checksum": "abc123"}}`))
		checksum, url, err, stop := bmhr.getChecksumAndURL(ctx, spokeClient)
		Expect(err).ToNot(HaveOccurred())
		Expect(stop).To(BeFalse())
		Expect(checksum).To(Equal("abc123"))
		Expect(url).To(Equal(""))
	})

	It("returns checksum and url when both are present", func() {
		createMasterMachine([]byte(`{"image": {"checksum": "abc123", "url": "http://example.com/image"}}`))
		checksum, url, err, stop := bmhr.getChecksumAndURL(ctx, spokeClient)
		Expect(err).ToNot(HaveOccurred())
		Expect(stop).To(BeFalse())
		Expect(checksum).To(Equal("abc123"))
		Expect(url).To(Equal("http://example.com/image"))
	})
})

func newAgentWithClusterReference(name string, namespace string, ipv4address string, ipv6address string, macaddress string, clusterName string, agentBMHLabel string, creationTime time.Time) *v1beta1.Agent {
	agent := newAgent(name, namespace, v1beta1.AgentSpec{})
	agent.Status.Inventory = v1beta1.HostInventory{
		ReportTime: &metav1.Time{Time: time.Now()},
		Memory: v1beta1.HostMemory{
			PhysicalBytes: 2,
		},
		Interfaces: []v1beta1.HostInterface{
			{
				Name: "eth0",
				IPV4Addresses: []string{
					ipv4address,
				},
				IPV6Addresses: []string{
					ipv6address,
				},
				MacAddress: macaddress,
			},
		},
	}
	agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{Name: clusterName, Namespace: namespace}
	agent.ObjectMeta.Labels = make(map[string]string)
	agent.ObjectMeta.Labels[AgentLabelClusterDeploymentNamespace] = namespace
	if agentBMHLabel != "" {
		agent.ObjectMeta.Labels[AGENT_BMH_LABEL] = agentBMHLabel
	}
	agent.ObjectMeta.CreationTimestamp.Time = creationTime
	return agent
}

var _ = Describe("reconcileBMHStaleProvisioning", func() {
	var (
		c                     client.Client
		bmhr                  *BMACReconciler
		ctx                   = context.Background()
		mockCtrl              *gomock.Controller
		mockInstallerInternal *bminventory.MockInstallerInternals
		host                  *bmh_v1alpha1.BareMetalHost
		agent                 *aiv1beta1.Agent
	)

	BeforeEach(func() {
		schemes := GetKubeClientSchemes()
		c = fakeclient.NewClientBuilder().WithScheme(schemes).
			WithStatusSubresource(&bmh_v1alpha1.BareMetalHost{}).Build()
		mockCtrl = gomock.NewController(GinkgoT())
		mockInstallerInternal = bminventory.NewMockInstallerInternals(mockCtrl)
		bmhr = &BMACReconciler{
			Client:                              c,
			APIReader:                           c,
			Scheme:                              scheme.Scheme,
			Log:                                 common.GetTestLog(),
			spokeClient:                         fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
			ConvergedFlowEnabled:                false,
			PauseProvisionedBMHs:                true,
			StaleProvisioningRemediationEnabled: true,
			Installer:                           mockInstallerInternal,
		}

		host = newBMH("test-bmh", &bmh_v1alpha1.BareMetalHostSpec{
			BootMACAddress: "AA-BB-CC-DD-EE-FF",
		})
		host.ObjectMeta.Annotations = make(map[string]string)

		agentSpec := aiv1beta1.AgentSpec{Approved: true}
		agent = newAgent("test-agent", testNamespace, agentSpec)
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Describe("isStaleProvisioning helper", func() {
		It("returns true when agent is Done and BMH is in Provisioning (day 1)", func() {
			agent.Status.Progress.CurrentStage = models.HostStageDone
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
			Expect(isStaleProvisioning(agent, host)).To(BeTrue())
		})

		It("returns false when agent is not Done (day 1)", func() {
			agent.Status.Progress.CurrentStage = models.HostStageRebooting
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
			Expect(isStaleProvisioning(agent, host)).To(BeFalse())
		})

		It("returns false when BMH is not in Provisioning (day 1)", func() {
			agent.Status.Progress.CurrentStage = models.HostStageDone
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			Expect(isStaleProvisioning(agent, host)).To(BeFalse())
		})

		// day 2 cases: detection must use DebugInfo.State, not CurrentStage, to avoid
		// a false-positive race window between HostStageDone and Ironic reporting back.
		It("returns false for day 2 host when stage is Done but state is not AddedToExistingCluster", func() {
			agent.Status.Kind = models.HostKindAddToExistingClusterHost
			agent.Status.Progress.CurrentStage = models.HostStageDone
			agent.Status.DebugInfo.State = models.HostStatusInstalled // agent controller hasn't synced yet
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
			Expect(isStaleProvisioning(agent, host)).To(BeFalse())
		})

		It("returns true for day 2 host when state is AddedToExistingCluster and BMH is in Provisioning", func() {
			agent.Status.Kind = models.HostKindAddToExistingClusterHost
			agent.Status.Progress.CurrentStage = models.HostStageDone
			agent.Status.DebugInfo.State = models.HostStatusAddedToExistingCluster
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
			Expect(isStaleProvisioning(agent, host)).To(BeTrue())
		})

		It("returns false for day 2 host when BMH has already moved past Provisioning", func() {
			agent.Status.Kind = models.HostKindAddToExistingClusterHost
			agent.Status.Progress.CurrentStage = models.HostStageDone
			agent.Status.DebugInfo.State = models.HostStatusAddedToExistingCluster
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			Expect(isStaleProvisioning(agent, host)).To(BeFalse())
		})
	})

	Describe("prechecks", func() {
		var clusterDeployment *hivev1.ClusterDeployment

		BeforeEach(func() {
			bmhr.ConvergedFlowEnabled = true
			clusterDeployment = &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cd",
					Namespace: testNamespace,
				},
				Spec: hivev1.ClusterDeploymentSpec{
					Installed: true,
				},
			}
			Expect(c.Create(ctx, clusterDeployment)).To(Succeed())
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{
				Name:      clusterDeployment.Name,
				Namespace: clusterDeployment.Namespace,
			}
			agent.Status.Progress.CurrentStage = models.HostStageDone
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
		})

		It("is a no-op when stale provisioning remediation is disabled", func() {
			bmhr.StaleProvisioningRemediationEnabled = false
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})

		It("is a no-op when converged flow is disabled", func() {
			bmhr.ConvergedFlowEnabled = false
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})

		It("is a no-op when agent is nil", func() {
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, nil)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
		})

		It("is a no-op when cluster is not yet installed", func() {
			clusterDeployment.Spec.Installed = false
			Expect(c.Update(ctx, clusterDeployment)).To(Succeed())
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
		})

		It("is a no-op when agent stage is not Done", func() {
			agent.Status.Progress.CurrentStage = models.HostStageRebooting
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
		})

		It("is a no-op when BMH is not in StateProvisioning", func() {
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
		})

		It("is a no-op when detach annotation is already set by another actor", func() {
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = "some-other-controller"
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION]).To(Equal("some-other-controller"))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
		})

		It("cleans up marker and force-detach when agent is removed mid-remediation", func() {
			detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
			detachJson, err := json.Marshal(detachArg)
			Expect(err).NotTo(HaveOccurred())
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, nil)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})

		It("cleans up marker and force-detach when agent is unbound mid-remediation", func() {
			detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
			detachJson, err := json.Marshal(detachArg)
			Expect(err).NotTo(HaveOccurred())
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
			// Simulate unbound agent: no ClusterDeploymentName
			agent.Spec.ClusterDeploymentName = nil
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})

		It("cleans up marker and force-detach when converged flow disabled mid-remediation", func() {
			detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
			detachJson, err := json.Marshal(detachArg)
			Expect(err).NotTo(HaveOccurred())
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
			bmhr.ConvergedFlowEnabled = false
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})

		It("cleans up marker and force-detach when stale provisioning remediation disabled mid-remediation", func() {
			detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
			detachJson, err := json.Marshal(detachArg)
			Expect(err).NotTo(HaveOccurred())
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
			bmhr.StaleProvisioningRemediationEnabled = false
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})
	})

	Describe("Phase 1 — detection", func() {
		var clusterDeployment *hivev1.ClusterDeployment

		BeforeEach(func() {
			bmhr.ConvergedFlowEnabled = true
			clusterDeployment = &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cd",
					Namespace: testNamespace,
				},
				Spec: hivev1.ClusterDeploymentSpec{Installed: true},
			}
			Expect(c.Create(ctx, clusterDeployment)).To(Succeed())
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{
				Name:      clusterDeployment.Name,
				Namespace: clusterDeployment.Namespace,
			}
			agent.Status.Progress.CurrentStage = models.HostStageDone
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
		})

		It("sets marker and force-detach annotation, blocks pipeline (day 1)", func() {
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{stop: true}))
			Expect(host.ObjectMeta.Annotations).To(HaveKeyWithValue(BMH_STALE_PROVISIONING_ANNOTATION, staleProvisioningRemediating))
			detachJson, err := json.Marshal(bmh_v1alpha1.DetachedAnnotationArguments{Force: true})
			Expect(err).NotTo(HaveOccurred())
			Expect(host.ObjectMeta.Annotations).To(HaveKeyWithValue(BMH_DETACHED_ANNOTATION, string(detachJson)))
		})

		It("sets marker and force-detach annotation for day 2 (already-installed cluster)", func() {
			// day 2: Spec.Installed is already true; detection requires HostStatusAddedToExistingCluster
			agent.Status.Kind = models.HostKindAddToExistingClusterHost
			agent.Status.DebugInfo.State = models.HostStatusAddedToExistingCluster
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{stop: true}))
			Expect(host.ObjectMeta.Annotations).To(HaveKeyWithValue(BMH_STALE_PROVISIONING_ANNOTATION, staleProvisioningRemediating))
		})
	})

	Describe("Phase 2 — waiting for BMO to detach", func() {
		BeforeEach(func() {
			bmhr.ConvergedFlowEnabled = true
			agent.Status.Progress.CurrentStage = models.HostStageDone
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
			host.Status.OperationalStatus = "" // not yet detached
			detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
			detachJson, err := json.Marshal(detachArg)
			Expect(err).NotTo(HaveOccurred())
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
			// Need a ClusterDeployment for the precheck
			cd := &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cd", Namespace: testNamespace},
				Spec:       hivev1.ClusterDeploymentSpec{Installed: true},
			}
			Expect(c.Create(ctx, cd)).To(Succeed())
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: cd.Name, Namespace: cd.Namespace}
		})

		It("blocks the pipeline while OperationalStatus is not detached (marker=remediating)", func() {
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{stop: true}))
			// Marker and detach annotation unchanged
			Expect(host.ObjectMeta.Annotations).To(HaveKeyWithValue(BMH_STALE_PROVISIONING_ANNOTATION, staleProvisioningRemediating))
			Expect(host.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
		})

	})

	Describe("Phase 3 — apply status correction", func() {
		BeforeEach(func() {
			bmhr.ConvergedFlowEnabled = true
			agent.Status.Progress.CurrentStage = models.HostStageDone
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
			host.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
			detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
			detachJson, err := json.Marshal(detachArg)
			Expect(err).NotTo(HaveOccurred())
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
			cd := &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cd", Namespace: testNamespace},
				Spec:       hivev1.ClusterDeploymentSpec{Installed: true},
			}
			Expect(c.Create(ctx, cd)).To(Succeed())
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: cd.Name, Namespace: cd.Namespace}
			// Phase 3 calls r.Status().Patch(), so the BMH must exist in the fake client.
			Expect(c.Create(ctx, host)).To(Succeed())
		})

		It("patches live status to provisioned directly, keeps detach annotation for Phase 4", func() {
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{stop: true}))
			// Status patched via r.Status().Patch() on a deep copy — verify the
			// persisted object has the corrected state.
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: host.Namespace}, persisted)).To(Succeed())
			Expect(persisted.Status.Provisioning.State).To(Equal(bmh_v1alpha1.StateProvisioned))
			// No BMH_STATUS_ANNOTATION used.
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STATUS_ANNOTATION))
			// Detach annotation still present; Phase 4 will remove it on the next reconcile.
			Expect(host.ObjectMeta.Annotations).To(HaveKey(BMH_DETACHED_ANNOTATION))
			// Marker unchanged — still "remediating"; Phase 4 removes it.
			Expect(host.ObjectMeta.Annotations).To(HaveKeyWithValue(BMH_STALE_PROVISIONING_ANNOTATION, staleProvisioningRemediating))
		})

		It("rejects a stale status correction and leaves the live status untouched", func() {
			// Same preconditions as Phase 3, but the status patch conflicts with
			// an unrelated write. The patch must carry the observed resourceVersion,
			// the conflict must surface, and the persisted status must stay put.
			var captured []byte
			schemes := GetKubeClientSchemes()
			conflicting := fakeclient.NewClientBuilder().WithScheme(schemes).
				WithStatusSubresource(&bmh_v1alpha1.BareMetalHost{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if subResourceName == "status" {
							data, err := patch.Data(obj)
							Expect(err).ToNot(HaveOccurred(), "rejects a stale status correction and leaves the live status untouched")
							captured = data
							return k8serrors.NewConflict(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName(), fmt.Errorf("the object has been modified"))
						}
						return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
				}).Build()

			cd := &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cd", Namespace: testNamespace},
				Spec:       hivev1.ClusterDeploymentSpec{Installed: true},
			}
			conflictingHost := host.DeepCopy()
			conflictingHost.ResourceVersion = ""
			Expect(conflicting.Create(ctx, cd)).To(Succeed(), "rejects a stale status correction and leaves the live status untouched")
			Expect(conflicting.Create(ctx, conflictingHost)).To(Succeed(), "rejects a stale status correction and leaves the live status untouched")

			conflictingBmhr := &BMACReconciler{
				Client:                              conflicting,
				APIReader:                           conflicting,
				Scheme:                              scheme.Scheme,
				Log:                                 common.GetTestLog(),
				spokeClient:                         fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
				ConvergedFlowEnabled:                true,
				PauseProvisionedBMHs:                true,
				StaleProvisioningRemediationEnabled: true,
				Installer:                           mockInstallerInternal,
			}

			result := conflictingBmhr.reconcileBMHStaleProvisioning(ctx, conflictingBmhr.Log, conflictingHost, agent)
			stale, isStale := result.(reconcileError)
			Expect(isStale).To(BeTrue(), "expected the status patch conflict to surface as a reconcileError, got %T", result)
			Expect(stale.err).To(HaveOccurred(), "rejects a stale status correction and leaves the live status untouched")

			Expect(captured).ToNot(BeNil(), "the status patch attempt must have been recorded")
			meta := patchDataField(captured, "metadata")
			Expect(meta).To(HaveKeyWithValue("resourceVersion", conflictingHost.ResourceVersion), "rejects a stale status correction and leaves the live status untouched")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(conflicting.Get(ctx, types.NamespacedName{Name: conflictingHost.Name, Namespace: conflictingHost.Namespace}, persisted)).To(Succeed(), "rejects a stale status correction and leaves the live status untouched")
			Expect(persisted.Status.Provisioning.State).To(Equal(bmh_v1alpha1.StateProvisioning), "rejects a stale status correction and leaves the live status untouched")
		})
	})

	Describe("Phase 4 — re-attach BMO and complete remediation", func() {
		// State: Phase 3 patched the live status to StateProvisioned. The BMH has exited
		// StateProvisioning (isStaleProvisioning == false), the force-detach annotation is still
		// present (marker = "remediating"), and we now remove it to let BMO re-import the host.
		// This is intentionally a separate reconcile from Phase 3 to avoid coupling a status
		// subresource write and a metadata write in the same reconcile loop.
		var setupCD = func() {
			cd := &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cd", Namespace: testNamespace},
				Spec:       hivev1.ClusterDeploymentSpec{Installed: true},
			}
			Expect(c.Create(ctx, cd)).To(Succeed())
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: cd.Name, Namespace: cd.Namespace}
		}

		BeforeEach(func() {
			bmhr.ConvergedFlowEnabled = true
			agent.Status.Progress.CurrentStage = models.HostStageDone
			// Status has been patched — BMH is no longer in StateProvisioning.
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
			detachJson, err := json.Marshal(detachArg)
			Expect(err).NotTo(HaveOccurred())
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
		})

		It("removes force-detach annotation and waits when OperationalStatus is still detached", func() {
			host.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
			setupCD()
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{stop: true}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
			// Marker stays until OperationalStatus clears.
			Expect(host.ObjectMeta.Annotations).To(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
		})

		It("removes all annotations when OperationalStatus is already clear", func() {
			host.Status.OperationalStatus = ""
			setupCD()
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})

		It("completes remediation after waiting for OperationalStatus to clear", func() {
			// Simulate second reconcile after Phase 4 waited: detach annotation already
			// removed, OperationalStatus now cleared by BMO.
			delete(host.ObjectMeta.Annotations, BMH_DETACHED_ANNOTATION)
			host.Status.OperationalStatus = ""
			setupCD()
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})
	})

	Describe("external resolution — BMH exits StateProvisioning without our remediation", func() {
		// These cases cover BMH reaching a non-Provisioning state via an external actor
		// (e.g. Ironic eventually reporting back) while our marker is present.
		var setupCD = func() {
			cd := &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cd", Namespace: testNamespace},
				Spec:       hivev1.ClusterDeploymentSpec{Installed: true},
			}
			Expect(c.Create(ctx, cd)).To(Succeed())
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: cd.Name, Namespace: cd.Namespace}
		}

		BeforeEach(func() {
			bmhr.ConvergedFlowEnabled = true
			agent.Status.Progress.CurrentStage = models.HostStageDone
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			host.Status.OperationalStatus = ""
		})

		It("cleans up marker when resolved externally during phases 1-3 (marker=remediating)", func() {
			detachArg := bmh_v1alpha1.DetachedAnnotationArguments{Force: true}
			detachJson, err := json.Marshal(detachArg)
			Expect(err).NotTo(HaveOccurred())
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			host.ObjectMeta.Annotations[BMH_DETACHED_ANNOTATION] = string(detachJson)
			setupCD()
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})

		It("cleans up marker when force-detach was already consumed by BMO before external resolution", func() {
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			// detach annotation absent: BMO already consumed it
			setupCD()
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{}))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			Expect(host.ObjectMeta.Annotations).NotTo(HaveKey(BMH_DETACHED_ANNOTATION))
		})

		It("waits for OperationalStatus to clear when externally resolved but still detached", func() {
			// External actor resolved the BMH state, but OperationalStatus is still
			// "detached" — wait for BMO to finish before removing the marker.
			host.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
			host.ObjectMeta.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = staleProvisioningRemediating
			setupCD()
			result := bmhr.reconcileBMHStaleProvisioning(ctx, bmhr.Log, host, agent)
			Expect(result).To(Equal(reconcileComplete{stop: true}))
			Expect(host.ObjectMeta.Annotations).To(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
		})
	})

	Describe("pipeline ordering", func() {
		var (
			infraEnv *aiv1beta1.InfraEnv
		)

		BeforeEach(func() {
			bmhr.ConvergedFlowEnabled = true
			infraEnv = newInfraEnvImage("testInfraEnv", testNamespace, aiv1beta1.InfraEnvSpec{})
			infraEnv.Status = aiv1beta1.InfraEnvStatus{
				ISODownloadURL: "http://example.com/image.iso",
				CreatedTime:    &metav1.Time{Time: time.Now()},
			}
			Expect(c.Create(ctx, infraEnv)).To(Succeed())

			host.ObjectMeta.Labels = map[string]string{
				BMH_INFRA_ENV_LABEL: infraEnv.Name,
			}
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioning
			Expect(c.Create(ctx, host)).To(Succeed())

			macStr := "AA-BB-CC-DD-EE-FF"
			host.Spec.BootMACAddress = macStr
			agent.Status.Inventory = aiv1beta1.HostInventory{
				Interfaces: []aiv1beta1.HostInterface{{MacAddress: macStr}},
			}
			agent.Status.Progress.CurrentStage = models.HostStageDone

			cd := &hivev1.ClusterDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cd", Namespace: testNamespace},
				Spec:       hivev1.ClusterDeploymentSpec{Installed: true},
			}
			Expect(c.Create(ctx, cd)).To(Succeed())
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: cd.Name, Namespace: cd.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed())
		})

		It("stale provisioning blocks handlePauseAndDetachBMHAnnotations during Phase 1", func() {
			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(BeNil())

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())

			// Stale provisioning handler set force-detach
			Expect(updatedHost.Annotations).To(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
			detachVal := updatedHost.Annotations[BMH_DETACHED_ANNOTATION]
			var args bmh_v1alpha1.DetachedAnnotationArguments
			Expect(json.Unmarshal([]byte(detachVal), &args)).To(Succeed())
			Expect(args.Force).To(BeTrue())
			// handlePauseAndDetachBMHAnnotations must NOT have overwritten it with "assisted-service-controller"
			Expect(detachVal).NotTo(Equal("assisted-service-controller"))
		})

		It("normal flow resumes after remediation completes", func() {
			// Simulate post-remediation state: BMH is now Provisioned, marker cleaned up
			host.Status.Provisioning.State = bmh_v1alpha1.StateProvisioned
			host.Status.OperationalStatus = bmh_v1alpha1.OperationalStatusDetached
			Expect(c.Status().Update(ctx, host)).To(Succeed())

			// The Reconcile may error in later stages (e.g. MCS cert lookup), but
			// the deferred BMH patch ensures annotations are persisted regardless.
			bmhr.Reconcile(ctx, newBMHRequest(host)) //nolint:errcheck

			updatedHost := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Name: host.Name, Namespace: testNamespace}, updatedHost)).To(Succeed())

			// handlePauseAndDetachBMHAnnotations ran and set the standard detach value
			Expect(updatedHost.Annotations).To(HaveKeyWithValue(BMH_DETACHED_ANNOTATION, "assisted-service-controller"))
			Expect(updatedHost.Annotations).NotTo(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION))
		})
	})
})
