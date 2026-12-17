package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/ginkgo/extensions/table"
	. "github.com/onsi/gomega"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/bminventory"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/spoke_k8s_client"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/kubectl/pkg/drain"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// failingInfraEnvReader fails InfraEnv Get calls on demand. failAfter counts
// the number of successful InfraEnv reads to allow before failures kick in;
// use a pointer counter to let callers flip failures on and off mid-test.
type failingInfraEnvReader struct {
	client.Reader
	calls     *int
	failAfter *int
	fail      *bool
}

func (f *failingInfraEnvReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*aiv1beta1.InfraEnv); ok && *f.fail {
		*f.calls++
		if *f.calls > *f.failAfter {
			return k8serrors.NewServiceUnavailable("injected transient InfraEnv read failure")
		}
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

// flakyInfraEnvGetNotFound returns NotFound for a fixed set of InfraEnv Get call
// numbers (1-indexed); all other calls pass through. It simulates an InfraEnv
// vanishing mid-reconcile.
type flakyInfraEnvGetNotFound struct {
	client.Reader
	calls *int
	fail  map[int]bool
}

func (f *flakyInfraEnvGetNotFound) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*aiv1beta1.InfraEnv); ok {
		*f.calls++
		if f.fail[*f.calls] {
			return k8serrors.NewNotFound(schema.GroupResource{Group: aiv1beta1.GroupVersion.Group, Resource: "infraenvs"}, key.Name)
		}
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

// flakyPPIGetNotFound returns NotFound for the PreprovisioningImage Get at
// the recorded call numbers (1-indexed); all other calls pass through. It
// simulates a PPI deleted or replaced mid-reconcile.
type flakyPPIGetNotFound struct {
	client.Reader
	calls *int
	fail  map[int]bool
}

func (f *flakyPPIGetNotFound) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*bmh_v1alpha1.PreprovisioningImage); ok {
		*f.calls++
		if f.fail[*f.calls] {
			return k8serrors.NewNotFound(schema.GroupResource{Group: "metal3.io", Resource: "preprovisioningimages"}, key.Name)
		}
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

// listFailingClient injects a List failure for Agent and/or BMH lists.
type listFailingClient struct {
	client.Client
	failAgentList bool
	failBMHList   bool
}

func (l *listFailingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*aiv1beta1.AgentList); ok && l.failAgentList {
		return k8serrors.NewServiceUnavailable("injected agent list failure")
	}
	if _, ok := list.(*bmh_v1alpha1.BareMetalHostList); ok && l.failBMHList {
		return k8serrors.NewServiceUnavailable("injected bmh list failure")
	}
	return l.Client.List(ctx, list, opts...)
}

const sentinelFinalizer = "example.com/keep"

type recordedPatch struct {
	resource    string
	data        []byte
	subresource string
}

func patchDataField(data []byte, field string) map[string]interface{} {
	var top map[string]interface{}
	if err := json.Unmarshal(data, &top); err != nil {
		return nil
	}
	value, ok := top[field]
	if !ok {
		return nil
	}
	fields, ok := value.(map[string]interface{})
	if !ok {
		return nil
	}
	return fields
}

func patchSpecConsumerRefState(data []byte) (present bool, value interface{}) {
	spec := patchDataField(data, "spec")
	if spec == nil {
		return false, nil
	}
	value, present = spec["consumerRef"]
	return present, value
}

func patchResourceVersion(data []byte) int64 {
	md := patchDataField(data, "metadata")
	if md == nil {
		return -1
	}
	rv, ok := md["resourceVersion"].(string)
	if !ok {
		return -1
	}
	v, err := strconv.ParseInt(rv, 10, 64)
	if err != nil {
		return -1
	}
	return v
}

var _ = Describe("consumer claims", func() {
	var (
		c                     client.Client
		bmhr                  *BMACReconciler
		ctx                   = context.Background()
		mockCtrl              *gomock.Controller
		mockInstallerInternal *bminventory.MockInstallerInternals
		infraEnv              *aiv1beta1.InfraEnv
		records               *[]recordedPatch
	)

	getRecorder := func(records *[]recordedPatch) interceptor.Funcs {
		record := func(resource, subResource string, obj client.Object, patch client.Patch) {
			data, err := patch.Data(obj)
			Expect(err).ToNot(HaveOccurred(), "unexpected result")
			*records = append(*records, recordedPatch{resource: resource, data: data, subresource: subResource})
		}
		return interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				record(fmt.Sprintf("%T", obj), "", obj, patch)
				return cl.Patch(ctx, obj, patch, opts...)
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				record(subResourceName, subResourceName, obj, patch)
				return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}
	}

	newInfraEnv := func(name string) *aiv1beta1.InfraEnv {
		env := newInfraEnvImage(name, testNamespace, aiv1beta1.InfraEnvSpec{})
		env.Status = aiv1beta1.InfraEnvStatus{
			ISODownloadURL: "https://iso.example.com/discovery.iso",
			CreatedTime:    &metav1.Time{Time: time.Now().Add(-InfraEnvImageCooldownPeriod)},
		}
		return env
	}

	newLabelledBMH := func(name string, envName string) *bmh_v1alpha1.BareMetalHost {
		host := newBMH(name, &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "12-34-56-78-9A-BC"})
		host.Labels = map[string]string{BMH_INFRA_ENV_LABEL: envName}
		host.Status.Provisioning.State = bmh_v1alpha1.StateReady
		return host
	}

	newMatchingAgent := func(name string, env *aiv1beta1.InfraEnv, macAddress string, ownedByClaim bool) *aiv1beta1.Agent {
		agent := newAgent(name, testNamespace, aiv1beta1.AgentSpec{Approved: true})
		agent.Spec.Hostname = "test-host.example.com"
		agent.Status.Inventory = aiv1beta1.HostInventory{
			Interfaces: []aiv1beta1.HostInterface{
				{Name: "eth0", MacAddress: macAddress},
			},
			Disks: []aiv1beta1.HostDisk{{Path: "/dev/sda", Bootable: true}},
		}
		if ownedByClaim {
			agent.OwnerReferences = []metav1.OwnerReference{{
				Kind: "InfraEnv",
				Name: env.Name,
				UID:  env.UID,
			}}
		} else if env != nil {
			agent.OwnerReferences = []metav1.OwnerReference{{
				Kind: "InfraEnv",
				Name: env.Name,
				UID:  types.UID(uuid.New().String()),
			}}
		}
		return agent
	}

	claimHost := func(host *bmh_v1alpha1.BareMetalHost, env *aiv1beta1.InfraEnv) {
		host.Spec.ConsumerRef = &corev1.ObjectReference{
			APIVersion: aiv1beta1.GroupVersion.String(),
			Kind:       "InfraEnv",
			Namespace:  env.Namespace,
			Name:       env.Name,
			UID:        env.UID,
		}
		if host.Annotations == nil {
			host.Annotations = map[string]string{}
		}
		host.Annotations[BMH_CONSUMER_CLAIM_ANNOTATION] = recordedBMHClaimReceipt(&corev1.ObjectReference{Namespace: env.Namespace, Name: env.Name, UID: env.UID})
		host.Finalizers = append(host.GetFinalizers(), BMH_FINALIZER_NAME)
	}

	beforeEachBase := func() {
		schemes := GetKubeClientSchemes()
		records = &[]recordedPatch{}
		recorder := getRecorder(records)
		c = fakeclient.NewClientBuilder().WithScheme(schemes).WithInterceptorFuncs(recorder).Build()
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

		infraEnv = newInfraEnv("testInfraEnv")
		Expect(c.Create(ctx, infraEnv)).To(Succeed(), "unexpected result")
	}

	AfterEach(func() {
		mockCtrl.Finish()
	})

	countClaimWrites := func() int {
		count := 0
		for _, record := range *records {
			if present, _ := patchSpecConsumerRefState(record.data); present {
				count++
			}
		}
		return count
	}

	Context("consumer claim lifecycle", func() {
		BeforeEach(func() {
			beforeEachBase()
		})

		newClaimedHost := func(name string) *bmh_v1alpha1.BareMetalHost {
			host := newLabelledBMH(name, infraEnv.Name)
			claimHost(host, infraEnv)
			return host
		}

		It("releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched", func() {
			host := newClaimedHost("bmh-release-delabel")
			host.Spec.Image = &bmh_v1alpha1.Image{URL: "https://iso.example.com/discovery.iso"}
			host.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeMetadata
			host.Annotations["example.com/foreign"] = "keep"
			host.Finalizers = append(host.GetFinalizers(), "example.com/foreign")
			Expect(c.Create(ctx, host)).To(Succeed(), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			persisted.Labels = map[string]string{}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			Expect(result).To(Equal(ctrl.Result{}), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue("example.com/foreign", "keep"), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			Expect(updated.GetFinalizers()).To(ContainElement("example.com/foreign"), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			Expect(updated.Spec.Image.URL).To(Equal("https://iso.example.com/discovery.iso"), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
			Expect(updated.Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeMetadata), "releases the claim, receipt and finalizer when the opt-in label is removed, leaving everything else untouched")
		})

		It("releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed", func() {
			host := newClaimedHost("bmh-release-paused")
			host.Annotations["assisted.example.com/foreign"] = "keep"
			host.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
			Expect(c.Create(ctx, host)).To(Succeed(), "releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed")
			persisted.Labels = map[string]string{}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed")
			Expect(result).To(Equal(ctrl.Result{}), "releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_PAUSED_ANNOTATION), "the BMAC-written pause annotation must be retired on release")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue("assisted.example.com/foreign", "keep"), "releases the claim and retires the BMAC-written paused annotation when the opt-in label is removed")
		})

		It("releases its own bookkeeping from a host taken over by a foreign consumer, but never the foreign ref", func() {
			host := newClaimedHost("bmh-foreign-takeover")
			host.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
			host.Annotations[BMH_DETACHED_ANNOTATION] = `{"deleteAction":"delay"}`
			Expect(c.Create(ctx, host)).To(Succeed(), "releases its own bookkeeping from a host taken over by a foreign consumer, but never the foreign ref")

			live := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, live)).To(Succeed(), "releases its own bookkeeping from a host taken over by a foreign consumer, but never the foreign ref")
			live.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "test-machine"}
			Expect(c.Update(ctx, live)).To(Succeed(), "releases its own bookkeeping from a host taken over by a foreign consumer, but never the foreign ref")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases its own bookkeeping from a host taken over by a foreign consumer, but never the foreign ref")
			Expect(result).To(Equal(ctrl.Result{}), "releases its own bookkeeping from a host taken over by a foreign consumer, but never the foreign ref")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases its own bookkeeping from a host taken over by a foreign consumer, but never the foreign ref")
			Expect(updated.Spec.ConsumerRef.Name).To(Equal("test-machine"), "releases its own bookkeeping from a host taken over by a foreign consumer, but never the foreign ref")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "the receipt must be retired")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_PAUSED_ANNOTATION), "the BMAC-written pause must be retired")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "the BMAC finalizer must be retired")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_DETACHED_ANNOTATION, `{"deleteAction":"delay"}`), "the BMAC detach payload is left alone: the host may need BMO detach semantics to remain detached for the new consumer")
		})

		It("retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release", func() {
			host := newClaimedHost("bmh-release-stale-provisioning")
			host.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = "remediating"
			host.Annotations[BMH_DETACHED_ANNOTATION] = `{"force":true}`
			Expect(c.Create(ctx, host)).To(Succeed(), "retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release")
			persisted.Labels = map[string]string{}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release")
			Expect(result).To(Equal(ctrl.Result{}), "retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION), "retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_DETACHED_ANNOTATION), "retires the stale-provisioning remediation annotations a BMAC-written force-detach carries on release")
		})

		It("keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release", func() {
			host := newClaimedHost("bmh-release-foreign-detach")
			host.Annotations[BMH_STALE_PROVISIONING_ANNOTATION] = "remediating"
			host.Annotations[BMH_DETACHED_ANNOTATION] = `{"force":true,"deleteAction":"delay"}`
			Expect(c.Create(ctx, host)).To(Succeed(), "keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release")
			persisted.Labels = map[string]string{}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release")
			Expect(result).To(Equal(ctrl.Result{}), "keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_STALE_PROVISIONING_ANNOTATION), "keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_DETACHED_ANNOTATION, `{"force":true,"deleteAction":"delay"}`), "keeps a replaced force-detach payload but retires the stale-provisioning remediation marker on release")
		})

		It("releases the claim when the InfraEnv is gone", func() {
			host := newClaimedHost("bmh-release-env-gone")
			Expect(c.Create(ctx, host)).To(Succeed(), "releases the claim when the InfraEnv is gone")
			Expect(c.Delete(ctx, infraEnv)).To(Succeed(), "releases the claim when the InfraEnv is gone")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases the claim when the InfraEnv is gone")
			Expect(result).To(Equal(ctrl.Result{}), "releases the claim when the InfraEnv is gone")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases the claim when the InfraEnv is gone")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "releases the claim when the InfraEnv is gone")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "releases the claim when the InfraEnv is gone")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "releases the claim when the InfraEnv is gone")
		})

		It("releases the claim when the InfraEnv is terminating", func() {
			host := newClaimedHost("bmh-release-env-terminating")
			Expect(c.Create(ctx, host)).To(Succeed(), "releases the claim when the InfraEnv is terminating")

			terminatingEnv := &aiv1beta1.InfraEnv{}
			Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, terminatingEnv)).To(Succeed(), "releases the claim when the InfraEnv is terminating")
			terminatingEnv.Finalizers = []string{sentinelFinalizer}
			Expect(c.Update(ctx, terminatingEnv)).To(Succeed(), "releases the claim when the InfraEnv is terminating")
			Expect(c.Delete(ctx, terminatingEnv)).To(Succeed(), "releases the claim when the InfraEnv is terminating")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases the claim when the InfraEnv is terminating")
			Expect(result).To(Equal(ctrl.Result{}), "releases the claim when the InfraEnv is terminating")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases the claim when the InfraEnv is terminating")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "releases the claim when the InfraEnv is terminating")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "releases the claim when the InfraEnv is terminating")
		})

		It("releases the claim when the InfraEnv was restored under the same name with a new UID", func() {
			host := newClaimedHost("bmh-release-env-restored")
			Expect(c.Create(ctx, host)).To(Succeed(), "releases the claim when the InfraEnv was restored under the same name with a new UID")
			oldUID := infraEnv.UID

			Expect(c.Delete(ctx, infraEnv)).To(Succeed(), "releases the claim when the InfraEnv was restored under the same name with a new UID")

			restoredEnv := newInfraEnv("testInfraEnv")
			Expect(restoredEnv.UID).ToNot(Equal(oldUID), "releases the claim when the InfraEnv was restored under the same name with a new UID")
			Expect(c.Create(ctx, restoredEnv)).To(Succeed(), "releases the claim when the InfraEnv was restored under the same name with a new UID")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases the claim when the InfraEnv was restored under the same name with a new UID")
			Expect(result).To(Equal(ctrl.Result{}), "releases the claim when the InfraEnv was restored under the same name with a new UID")

			// First reconcile observes a different UID than the claim: it releases and stops.
			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases the claim when the InfraEnv was restored under the same name with a new UID")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "releases the claim when the InfraEnv was restored under the same name with a new UID")

			// Second reconcile claims the new InfraEnv instance afresh.
			_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases the claim when the InfraEnv was restored under the same name with a new UID")
			updated = &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases the claim when the InfraEnv was restored under the same name with a new UID")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "releases the claim when the InfraEnv was restored under the same name with a new UID")
			Expect(updated.Spec.ConsumerRef.UID).To(Equal(restoredEnv.UID), "releases the claim when the InfraEnv was restored under the same name with a new UID")
		})

		It("releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh", func() {
			host := newClaimedHost("bmh-release-relabel")
			Expect(c.Create(ctx, host)).To(Succeed(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")

			envB := newInfraEnv("testInfraEnvB")
			Expect(c.Create(ctx, envB)).To(Succeed(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")
			persisted.Labels[BMH_INFRA_ENV_LABEL] = envB.Name
			Expect(c.Update(ctx, persisted)).To(Succeed(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")
			Expect(result).To(Equal(ctrl.Result{}), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "expected the A claim to be released on relabel")

			_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")
			updated = &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")
			Expect(updated.Spec.ConsumerRef.Name).To(Equal(envB.Name), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")
			Expect(updated.Spec.ConsumerRef.UID).To(Equal(envB.UID), "releases the claim when the host is relabelled from InfraEnv A to B, then claims B afresh")
		})

		It("retries a transient InfraEnv read error instead of releasing the claim", func() {
			envReadCalls := 0
			envReadFailAfter := 0
			envReadFails := true
			flakyReader := &failingInfraEnvReader{Reader: c, calls: &envReadCalls, failAfter: &envReadFailAfter, fail: &envReadFails}

			host := newClaimedHost("bmh-release-transient")
			Expect(c.Create(ctx, host)).To(Succeed(), "retries a transient InfraEnv read error instead of releasing the claim")

			flakyBmhr := &BMACReconciler{
				Client:               c,
				APIReader:            flakyReader,
				Scheme:               scheme.Scheme,
				Log:                  common.GetTestLog(),
				ConvergedFlowEnabled: false,
				PauseProvisionedBMHs: true,
				Installer:            mockInstallerInternal,
			}

			_, err := flakyBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(HaveOccurred(), "retries a transient InfraEnv read error instead of releasing the claim")
			Expect(k8serrors.IsConflict(err)).To(BeFalse(), "retries a transient InfraEnv read error instead of releasing the claim")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retries a transient InfraEnv read error instead of releasing the claim")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "retries a transient InfraEnv read error instead of releasing the claim")

			envReadFails = false
			_, err = flakyBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retries a transient InfraEnv read error instead of releasing the claim")
			updated = &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retries a transient InfraEnv read error instead of releasing the claim")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "retries a transient InfraEnv read error instead of releasing the claim")
		})

		It("treats a malformed receipt as foreign and never clears the persisted ref", func() {
			host := newClaimedHost("bmh-malformed-receipt")
			host.Annotations[BMH_CONSUMER_CLAIM_ANNOTATION] = "malformed-receipt"
			host.Finalizers = append(host.GetFinalizers(), sentinelFinalizer)
			Expect(c.Create(ctx, host)).To(Succeed(), "treats a malformed receipt as foreign and never clears the persisted ref")
			originalRef := host.Spec.ConsumerRef.DeepCopy()

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "treats a malformed receipt as foreign and never clears the persisted ref")
			Expect(result).To(Equal(ctrl.Result{}), "treats a malformed receipt as foreign and never clears the persisted ref")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "treats a malformed receipt as foreign and never clears the persisted ref")
			Expect(updated.Spec.ConsumerRef).To(Equal(originalRef), "a malformed receipt must never cost a consumer its claim")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "treats a malformed receipt as foreign and never clears the persisted ref")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "treats a malformed receipt as foreign and never clears the persisted ref")
			Expect(updated.GetFinalizers()).To(ContainElement(sentinelFinalizer), "treats a malformed receipt as foreign and never clears the persisted ref")
		})

		It("performs no writes when the host is unselected and carries no bookkeeping of ours", func() {
			host := newBMH("bmh-unselected", &bmh_v1alpha1.BareMetalHostSpec{})
			Expect(c.Create(ctx, host)).To(Succeed(), "performs no writes when the host is unselected and carries no bookkeeping of ours")

			*records = nil
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "performs no writes when the host is unselected and carries no bookkeeping of ours")
			Expect(result).To(Equal(ctrl.Result{}), "performs no writes when the host is unselected and carries no bookkeeping of ours")
			Expect(*records).To(BeEmpty(), "performs no writes when the host is unselected and carries no bookkeeping of ours")
		})

		It("retires BMAC-private bookkeeping idempotently", func() {
			host := newClaimedHost("bmh-foreign-with-bookkeeping")
			host.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "test-machine"}
			Expect(c.Create(ctx, host)).To(Succeed(), "retires BMAC-private bookkeeping idempotently")

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retires BMAC-private bookkeeping idempotently")

			*records = nil
			_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retires BMAC-private bookkeeping idempotently")
			Expect(*records).To(BeEmpty(), "second cleanup pass must be a no-op")
		})

		It("leaves foreign refs alone during idempotent retirement", func() {
			host := newClaimedHost("bmh-foreign-ref-preserved")
			host.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "test-machine"}
			Expect(c.Create(ctx, host)).To(Succeed(), "leaves foreign refs alone during idempotent retirement")

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "leaves foreign refs alone during idempotent retirement")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "leaves foreign refs alone during idempotent retirement")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "a foreign consumerRef must never be cleared")
			Expect(updated.Spec.ConsumerRef.Kind).To(Equal("Machine"), "a foreign consumerRef must never be replaced")
		})

		It("retains the claim for a paused host with a valid selection", func() {
			host := newClaimedHost("bmh-paused-retains")
			host.Annotations[BMH_PAUSED_ANNOTATION] = "assisted-service-controller"
			Expect(c.Create(ctx, host)).To(Succeed(), "retains the claim for a paused host with a valid selection")

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retains the claim for a paused host with a valid selection")
			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retains the claim for a paused host with a valid selection")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "retains the claim for a paused host with a valid selection")
			Expect(updated.GetAnnotations()).To(HaveKey(BMH_PAUSED_ANNOTATION), "retains the claim for a paused host with a valid selection")
		})

		It("retains the claim for a detached host with a valid selection", func() {
			host := newClaimedHost("bmh-detached-retains")
			host.Annotations[BMH_DETACHED_ANNOTATION] = `{"deleteAction": "delay"}`
			Expect(c.Create(ctx, host)).To(Succeed(), "retains the claim for a detached host with a valid selection")

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retains the claim for a detached host with a valid selection")
			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retains the claim for a detached host with a valid selection")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "retains the claim for a detached host with a valid selection")
			Expect(updated.GetAnnotations()).To(HaveKey(BMH_DETACHED_ANNOTATION), "retains the claim for a detached host with a valid selection")
		})

		It("retains the claim for an unbinding agent with a valid selection", func() {
			host := newClaimedHost("bmh-unbinding-retains")
			Expect(c.Create(ctx, host)).To(Succeed(), "retains the claim for an unbinding agent with a valid selection")

			agent := newMatchingAgent("bmac-agent-unbinding", infraEnv, "12-34-56-78-9A-BC", true)
			agent.Status.Conditions = []conditionsv1.Condition{{
				Type:   aiv1beta1.BoundCondition,
				Status: corev1.ConditionTrue,
				Reason: aiv1beta1.UnbindingPendingUserActionReason,
			}}
			Expect(c.Create(ctx, agent)).To(Succeed(), "retains the claim for an unbinding agent with a valid selection")

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retains the claim for an unbinding agent with a valid selection")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retains the claim for an unbinding agent with a valid selection")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "retains the claim for an unbinding agent with a valid selection")
		})

	})

	Context("consumer claim deletion", func() {
		var (
			mockDrainer       *MockDrainer
			mockClientFactory *spoke_k8s_client.MockSpokeK8sClientFactory
			mockSpokeClient   *spoke_k8s_client.MockSpokeK8sClient
			clusterDeployment *hivev1.ClusterDeployment
			adminSecretName   string
		)

		setupSpoke := func() {
			adminSecretName = "test-cluster-admin-kubeconfig"
			adminKubeconfigSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      adminSecretName,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"kubeconfig": []byte("definitely_a_kubeconfig"),
				},
			}
			Expect(c.Create(ctx, adminKubeconfigSecret)).To(Succeed(), "creates the spoke kubeconfig secret dependency")
			clusterDeployment = newClusterDeployment("test-cluster", testNamespace, getDefaultClusterDeploymentSpec("test-cluster", "test-cluster-aci", "pull-secret"))
			clusterDeployment.Spec.ClusterMetadata = &hivev1.ClusterMetadata{
				AdminKubeconfigSecretRef: corev1.LocalObjectReference{Name: adminSecretName},
			}
			Expect(c.Create(ctx, clusterDeployment)).To(Succeed(), "creates the ClusterDeployment dependency")
		}

		newDeletingClaimedHost := func(name string, env *aiv1beta1.InfraEnv) *bmh_v1alpha1.BareMetalHost {
			host := newLabelledBMH(name, env.Name)
			host.Annotations = map[string]string{BMH_DELETE_ANNOTATION: "true"}
			claimHost(host, env)
			host.Finalizers = append(host.GetFinalizers(), sentinelFinalizer)
			return host
		}

		setupDeletingHost := func(host *bmh_v1alpha1.BareMetalHost) {
			Expect(c.Create(ctx, host)).To(Succeed(), "creates the terminating host under test")
			Expect(c.Delete(ctx, host)).To(Succeed(), "marks the host terminating under test")
		}

		BeforeEach(func() {
			beforeEachBase()
			bmhr.ConvergedFlowEnabled = true
			bmhr.StaleProvisioningRemediationEnabled = false
			mockDrainer = NewMockDrainer(mockCtrl)
			mockClientFactory = spoke_k8s_client.NewMockSpokeK8sClientFactory(mockCtrl)
			mockSpokeClient = spoke_k8s_client.NewMockSpokeK8sClient(mockCtrl)
			bmhr.Drainer = mockDrainer
			bmhr.SpokeK8sClientFactory = mockClientFactory
		})

		It("never acquires a claim for a labelled host whose InfraEnv is terminating", func() {
			host := newLabelledBMH("bmh-noclaim-terminating-env", infraEnv.Name)
			Expect(c.Create(ctx, host)).To(Succeed(), "never acquires a claim for a labelled host whose InfraEnv is terminating")

			terminatingEnv := &aiv1beta1.InfraEnv{}
			Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, terminatingEnv)).To(Succeed(), "never acquires a claim for a labelled host whose InfraEnv is terminating")
			terminatingEnv.Finalizers = []string{sentinelFinalizer}
			Expect(c.Update(ctx, terminatingEnv)).To(Succeed(), "never acquires a claim for a labelled host whose InfraEnv is terminating")
			Expect(c.Delete(ctx, terminatingEnv)).To(Succeed(), "never acquires a claim for a labelled host whose InfraEnv is terminating")

			*records = nil
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "never acquires a claim for a labelled host whose InfraEnv is terminating")
			Expect(result).To(Equal(ctrl.Result{}), "never acquires a claim for a labelled host whose InfraEnv is terminating")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "never acquires a claim for a labelled host whose InfraEnv is terminating")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "never acquires a claim for a labelled host whose InfraEnv is terminating")
			Expect(*records).To(BeEmpty(), "never acquires a claim for a labelled host whose InfraEnv is terminating")
		})

		It("never acquires a claim for a labelled host whose InfraEnv is gone", func() {
			host := newLabelledBMH("bmh-noclaim-env-gone", "someGoneEnv")
			Expect(c.Create(ctx, host)).To(Succeed(), "never acquires a claim for a labelled host whose InfraEnv is gone")

			*records = nil
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "never acquires a claim for a labelled host whose InfraEnv is gone")
			Expect(result).To(Equal(ctrl.Result{}), "never acquires a claim for a labelled host whose InfraEnv is gone")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "never acquires a claim for a labelled host whose InfraEnv is gone")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "never acquires a claim for a labelled host whose InfraEnv is gone")
			Expect(*records).To(BeEmpty(), "never acquires a claim for a labelled host whose InfraEnv is gone")
		})

		It("retires the BMAC force-detach payload only when the stale-provisioning marker is present", func() {
			host := newBMH("bmh-terminating-force-detach-marked", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "12-34-56-78-9A-BC"})
			host.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			host.Annotations = map[string]string{
				BMH_STALE_PROVISIONING_ANNOTATION: "remediating",
				BMH_DETACHED_ANNOTATION:           `{"force":true}`,
			}
			setupDeletingHost(host)

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retires the BMAC force-detach payload only when the stale-provisioning marker is present")
			Expect(result).To(Equal(ctrl.Result{}), "retires the BMAC force-detach payload only when the stale-provisioning marker is present")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retires the BMAC force-detach payload only when the stale-provisioning marker is present")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_DETACHED_ANNOTATION), "detach payload retired with marker")
		})

		It("keeps a bare force-detach payload on a terminating host without the stale-provisioning marker", func() {
			host := newBMH("bmh-terminating-force-detach-unmarked", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "12-34-56-78-9A-BC"})
			host.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			host.Annotations = map[string]string{
				BMH_DETACHED_ANNOTATION: `{"force":true}`,
			}
			setupDeletingHost(host)

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "keeps a bare force-detach payload on a terminating host without the stale-provisioning marker")
			Expect(result).To(Equal(ctrl.Result{}), "keeps a bare force-detach payload on a terminating host without the stale-provisioning marker")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "keeps a bare force-detach payload on a terminating host without the stale-provisioning marker")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_DETACHED_ANNOTATION, `{"force":true}`), "a bare force payload without the remediation marker is indistinguishable from an operator payload and is kept")
		})

		It("retires the legacy literal detach marker on a terminating host", func() {
			host := newBMH("bmh-terminating-detach-legacy", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "12-34-56-78-9A-BC"})
			host.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			host.Annotations = map[string]string{BMH_DETACHED_ANNOTATION: "assisted-service-controller"}
			setupDeletingHost(host)

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retires the legacy literal detach marker on a terminating host")
			Expect(result).To(Equal(ctrl.Result{}), "retires the legacy literal detach marker on a terminating host")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retires the legacy literal detach marker on a terminating host")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_DETACHED_ANNOTATION), "retires the legacy literal detach marker on a terminating host")
		})

		It("retires BMAC-written paused/detached markers and keeps others on a terminating host", func() {
			host := newBMH("bmh-terminating-paused-bmac", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "12-34-56-78-9A-BC"})
			host.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			host.Annotations = map[string]string{
				BMH_PAUSED_ANNOTATION:   "assisted-service-controller",
				BMH_DETACHED_ANNOTATION: `{"deleteAction":"delay"}`,
			}
			setupDeletingHost(host)

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retires BMAC-written paused/detached markers and keeps others on a terminating host")
			Expect(result).To(Equal(ctrl.Result{}), "retires BMAC-written paused/detached markers and keeps others on a terminating host")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retires BMAC-written paused/detached markers and keeps others on a terminating host")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_PAUSED_ANNOTATION), "BMAC-written pause must be retired on the terminating unclaimed host")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_DETACHED_ANNOTATION), "BMAC-written detach must be retired on the terminating unclaimed host")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "retires BMAC-written paused/detached markers and keeps others on a terminating host")
			Expect(updated.GetFinalizers()).To(ContainElement(sentinelFinalizer), "retires BMAC-written paused/detached markers and keeps others on a terminating host")
		})

		It("keeps foreign paused/detached values on a terminating host", func() {
			host := newBMH("bmh-terminating-paused-foreign", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "12-34-56-78-9A-BC"})
			host.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			host.Annotations = map[string]string{
				BMH_PAUSED_ANNOTATION:   "other-controller",
				BMH_DETACHED_ANNOTATION: `{"force":true,"deleteAction":"delay"}`,
			}
			setupDeletingHost(host)

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "keeps foreign paused/detached values on a terminating host")
			Expect(result).To(Equal(ctrl.Result{}), "keeps foreign paused/detached values on a terminating host")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "keeps foreign paused/detached values on a terminating host")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_PAUSED_ANNOTATION, "other-controller"), "keeps foreign paused/detached values on a terminating host")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_DETACHED_ANNOTATION, `{"force":true,"deleteAction":"delay"}`), "keeps foreign paused/detached values on a terminating host")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "keeps foreign paused/detached values on a terminating host")
			Expect(updated.GetFinalizers()).To(ContainElement(sentinelFinalizer), "keeps foreign paused/detached values on a terminating host")
		})

		It("retains the claim and finalizer while deprovisioning is pending, releases on completion", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-delete-pending", infraEnv)
			setupDeletingHost(host)

			agent := newMatchingAgent("bmac-agent-delete-pending", infraEnv, "12-34-56-78-9A-BC", true)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "retains the claim and finalizer while deprovisioning is pending, releases on completion")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host.example.com").Return(nil)

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retains the claim and finalizer while deprovisioning is pending, releases on completion")
			Expect(result.RequeueAfter).To(Equal(defaultRequeueAfterOnError), "retains the claim and finalizer while deprovisioning is pending, releases on completion")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retains the claim and finalizer while deprovisioning is pending, releases on completion")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "claim must be retained while waiting for deprovisioning")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "retains the claim and finalizer while deprovisioning is pending, releases on completion")

			// BMH reaches the deleting state: the next reconcile completes terminal cleanup.
			updated.Status.Provisioning.State = bmh_v1alpha1.StateDeleting
			Expect(c.Update(ctx, updated)).To(Succeed(), "retains the claim and finalizer while deprovisioning is pending, releases on completion")

			_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retains the claim and finalizer while deprovisioning is pending, releases on completion")

			updated = &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retains the claim and finalizer while deprovisioning is pending, releases on completion")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "claim must be released together with the finalizer")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "retains the claim and finalizer while deprovisioning is pending, releases on completion")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "retains the claim and finalizer while deprovisioning is pending, releases on completion")
			Expect(updated.GetFinalizers()).To(ContainElement(sentinelFinalizer), "retains the claim and finalizer while deprovisioning is pending, releases on completion")

			// The fake client keeps terminating objects around until their finalizers clear
			deletedAgent := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, deletedAgent)).To(Succeed(), "retains the claim and finalizer while deprovisioning is pending, releases on completion")
			Expect(deletedAgent.DeletionTimestamp).ToNot(BeNil(), "agent must be deleted during BMH removal")
		})

		It("does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-delete-foreign-agent", infraEnv)
			setupDeletingHost(host)

			// Selection moved to a different InfraEnv before the deprovision finished
			envB := newInfraEnv("testInfraEnvForeign")
			Expect(c.Create(ctx, envB)).To(Succeed(), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")
			persisted.Labels = map[string]string{BMH_INFRA_ENV_LABEL: envB.Name}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")

			// The agent is owned by the previously selected InfraEnv (the claim target), not by envB.
			agent := newMatchingAgent("bmac-agent-delete-foreign", infraEnv, "12-34-56-78-9A-BC", false)
			agent.OwnerReferences = []metav1.OwnerReference{{
				Kind: "InfraEnv",
				Name: envB.Name,
				UID:  envB.UID,
			}}
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")
			Expect(result).To(Equal(ctrl.Result{}), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")

			// The agent must be left untouched: no drain, no delete.
			untouched := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, untouched)).To(Succeed(), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")
			Expect(untouched.Spec).To(Equal(agent.Spec), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")
			Expect(untouched.GetDeletionTimestamp()).To(BeNil(), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "claim must be released once the deletion cleanup finalizes")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")
			Expect(updated.GetFinalizers()).To(ContainElement(sentinelFinalizer), "does not drain or delete an Agent owned by another InfraEnv when the selection changed during deletion")
		})

		It("drains and deletes an Agent owned by the claimed InfraEnv even if the label moved during deletion", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-delete-owned-agent", infraEnv)
			setupDeletingHost(host)

			envB := newInfraEnv("testInfraEnvMoved")
			Expect(c.Create(ctx, envB)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even if the label moved during deletion")
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even if the label moved during deletion")
			persisted.Labels = map[string]string{BMH_INFRA_ENV_LABEL: envB.Name}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even if the label moved during deletion")

			// The agent is owned by the InfraEnv the claim references.
			agent := newMatchingAgent("bmac-agent-delete-owned", infraEnv, "12-34-56-78-9A-BC", true)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even if the label moved during deletion")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host.example.com").Return(nil)

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "drains and deletes an Agent owned by the claimed InfraEnv even if the label moved during deletion")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even if the label moved during deletion")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "claim must be retained while waiting for deprovisioning")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "drains and deletes an Agent owned by the claimed InfraEnv even if the label moved during deletion")
		})

		It("re-selects an Agent attributed through the recorded claim when the first candidate loses attribution", func() {
			host := newDeletingClaimedHost("bmh-delete-rescan", infraEnv)
			setupDeletingHost(host)

			// The newer ownerless Agent X wins initial attribution while the
			// InfraEnv is live; Y is older and attributed through ownership.
			now := time.Now().UTC()
			newer := now.Add(-time.Minute)
			older := now.Add(-time.Hour)
			x := newMatchingAgent("bmac-agent-delete-rescan-x", nil, "12-34-56-78-9A-BC", false)
			x.UID = types.UID("55555555-5555-5555-5555-555555555555")
			x.Spec.ClusterDeploymentName = nil
			x.CreationTimestamp = metav1.NewTime(newer)
			y := newMatchingAgent("bmac-agent-delete-rescan-y", infraEnv, "12-34-56-78-9A-BC", true)
			y.UID = types.UID("66666666-6666-6666-6666-666666666666")
			y.Spec.ClusterDeploymentName = nil
			y.CreationTimestamp = metav1.NewTime(older)
			Expect(c.Create(ctx, x)).To(Succeed(), "re-selects an Agent attributed through the recorded claim when the first candidate loses attribution")
			Expect(c.Create(ctx, y)).To(Succeed(), "re-selects an Agent attributed through the recorded claim when the first candidate loses attribution")

			// Read numbering: #1 claim gate, #2 X attribution inside the
			// selector, #3 X attribution in the outer re-validation loop (the
			// one NotFound we want), #4 Y attribution inside the selector,
			// #5 outer attribution of Y, #6 the trailing check.
			envCalls := 0
			flaky := &flakyInfraEnvGetNotFound{Reader: c, calls: &envCalls, fail: map[int]bool{3: true}}
			flakyBmhr := &BMACReconciler{
				Client:               c,
				APIReader:            flaky,
				Scheme:               scheme.Scheme,
				Log:                  common.GetTestLog(),
				spokeClient:          fakeclient.NewClientBuilder().WithScheme(GetKubeClientSchemes()).Build(),
				ConvergedFlowEnabled: true,
				PauseProvisionedBMHs: true,
				Installer:            mockInstallerInternal,
				Drainer:              mockDrainer,
			}

			_, err := flakyBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "re-selects an Agent attributed through the recorded claim when the first candidate loses attribution")

			untouched := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: x.Name}, untouched)).To(Succeed(), "re-selects an Agent attributed through the recorded claim when the first candidate loses attribution")
			Expect(untouched.GetDeletionTimestamp()).To(BeNil(), "the candidate that lost attribution must be left alone")

			// Y has no ClusterDeploymentName, so no drain is required and the
			// deletion path runs to completion in this reconcile.
			deletedY := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: y.Name}, deletedY)).To(Succeed(), "re-selects an Agent attributed through the recorded claim when the first candidate loses attribution")
			Expect(deletedY.GetDeletionTimestamp()).ToNot(BeNil(), "the re-selected Agent must be deleted once the claim attributes it")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "re-selects an Agent attributed through the recorded claim when the first candidate loses attribution")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "after terminal cleanup the claim and finalizer are released")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "the finalizer is released in the same version-checked write")
		})

		It("drains and deletes an Agent with a claim-matching and a foreign InfraEnv owner ref when the selection is gone", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-mixed-owner-gone-selection", infraEnv)
			setupDeletingHost(host)

			// The opt-in label is removed during deletion; the Agent carries
			// both the claimed InfraEnv and a foreign one as owners. The
			// claim is retained and at least one owner matches, so it is ours.
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "drains and deletes an Agent with a claim-matching and a foreign InfraEnv owner ref when the selection is gone")
			persisted.Labels = map[string]string{}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "drains and deletes an Agent with a claim-matching and a foreign InfraEnv owner ref when the selection is gone")

			agent := newMatchingAgent("bmac-agent-mixed-gone", infraEnv, "12-34-56-78-9A-BC", true)
			agent.OwnerReferences = append(agent.OwnerReferences, metav1.OwnerReference{
				Kind: "InfraEnv",
				Name: "testInfraEnvForeign",
				UID:  types.UID("99999999-9999-9999-9999-999999999999"),
			})
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "drains and deletes an Agent with a claim-matching and a foreign InfraEnv owner ref when the selection is gone")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host.example.com").Return(nil)

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "drains and deletes an Agent with a claim-matching and a foreign InfraEnv owner ref when the selection is gone")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "drains and deletes an Agent with a claim-matching and a foreign InfraEnv owner ref when the selection is gone")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "claim retained while deprovisioning is pending")
		})

		It("drains and deletes an Agent with no owner reference when the host is claimed", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-delete-ownerless", infraEnv)
			setupDeletingHost(host)

			agent := newMatchingAgent("bmac-agent-delete-ownerless", nil, "12-34-56-78-9A-BC", false)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "drains and deletes an Agent with no owner reference when the host is claimed")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host.example.com").Return(nil)

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "drains and deletes an Agent with no owner reference when the host is claimed")

			// The BMH has not reached StateDeleting yet, so the drain runs but
			// the agent is not deleted and the claim is retained.
			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "drains and deletes an Agent with no owner reference when the host is claimed")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "drains and deletes an Agent with no owner reference when the host is claimed")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "drains and deletes an Agent with no owner reference when the host is claimed")

			drained := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, drained)).To(Succeed(), "drains and deletes an Agent with no owner reference when the host is claimed")
			Expect(drained.GetDeletionTimestamp()).To(BeNil(), "the agent is removed after the BMH reaches StateDeleting")

			updated.Status.Provisioning.State = bmh_v1alpha1.StateDeleting
			Expect(c.Update(ctx, updated)).To(Succeed(), "drains and deletes an Agent with no owner reference when the host is claimed")

			_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "drains and deletes an Agent with no owner reference when the host is claimed")

			deletedAgent := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, deletedAgent)).To(Succeed(), "drains and deletes an Agent with no owner reference when the host is claimed")
			Expect(deletedAgent.GetDeletionTimestamp()).ToNot(BeNil(), "drains and deletes an Agent with no owner reference when the host is claimed")

			updated = &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "drains and deletes an Agent with no owner reference when the host is claimed")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "drains and deletes an Agent with no owner reference when the host is claimed")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "drains and deletes an Agent with no owner reference when the host is claimed")
		})

		It("drains the attributed Agent even when the recorded drain points at another Agent", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-delete-rescan-drain", infraEnv)
			setupDeletingHost(host)

			now := time.Now().UTC()
			newer := now.Add(-time.Minute)
			older := now.Add(-time.Hour)
			xAgent := newMatchingAgent("bmac-agent-delete-rescan-newer", nil, "12-34-56-78-9A-BC", false)
			xAgent.UID = types.UID("77777777-7777-7777-7777-777777777777")
			xAgent.Spec.ClusterDeploymentName = nil
			xAgent.CreationTimestamp = metav1.NewTime(newer)
			bAgent := newMatchingAgent("bmac-agent-delete-rescan-owned", infraEnv, "12-34-56-78-9A-BC", true)
			bAgent.UID = types.UID("88888888-8888-8888-8888-888888888888")
			bAgent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			bAgent.Spec.Hostname = "b-agent.example.com"
			bAgent.CreationTimestamp = metav1.NewTime(older)
			Expect(c.Create(ctx, xAgent)).To(Succeed(), "drains the attributed Agent even when the recorded drain points at another Agent")
			Expect(c.Create(ctx, bAgent)).To(Succeed(), "drains the attributed Agent even when the recorded drain points at another Agent")

			// The newest (unattributed) Agent's completed drain is recorded on the host.
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "drains the attributed Agent even when the recorded drain points at another Agent")
			setAnnotation(&persisted.ObjectMeta, BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess)
			setAnnotation(&persisted.ObjectMeta, BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(xAgent))
			setAnnotation(&persisted.ObjectMeta, BMH_NODE_DRAIN_START_ANNOTATION, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339))
			Expect(c.Update(ctx, persisted)).To(Succeed(), "drains the attributed Agent even when the recorded drain points at another Agent")

			// Fail the selector's attribution read (read #2: gate, then X) so
			// the newer ownerless Agent is rejected and the Agent owned by
			// the claimed InfraEnv is selected instead.
			envCalls := 0
			flaky := &flakyInfraEnvGetNotFound{Reader: c, calls: &envCalls, fail: map[int]bool{2: true}}
			flakyBmhr := &BMACReconciler{
				Client:                c,
				APIReader:             flaky,
				Scheme:                scheme.Scheme,
				Log:                   common.GetTestLog(),
				spokeClient:           fakeclient.NewClientBuilder().WithScheme(GetKubeClientSchemes()).Build(),
				ConvergedFlowEnabled:  true,
				PauseProvisionedBMHs:  true,
				Installer:             mockInstallerInternal,
				Drainer:               mockDrainer,
				SpokeK8sClientFactory: mockClientFactory,
			}

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "b-agent.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "b-agent.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "b-agent.example.com").Return(nil)

			_, err := flakyBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "drains the attributed Agent even when the recorded drain points at another Agent")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "drains the attributed Agent even when the recorded drain points at another Agent")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_AGENT_ANNOTATION, drainTargetKey(bAgent)), "the recorded drain must be re-attributed to the selected Agent's target")
			Expect(updated.GetAnnotations()).To(HaveKeyWithValue(BMH_NODE_DRAIN_STATUS_ANNOTATION, drainStatusSuccess), "the attributed Agent drains successfully")

			drained := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: xAgent.Name}, drained)).To(Succeed(), "drains the attributed Agent even when the recorded drain points at another Agent")
			Expect(drained.GetDeletionTimestamp()).To(BeNil(), "the unattributed Agent must be left alone")
		})

		It("refuses to drain or delete an ownerless Agent when the claimed InfraEnv is terminating", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-terminating-ownerless-agent", infraEnv)
			setupDeletingHost(host)

			// infraEnv is terminating; an ownerless Agent cannot be
			// attributed and must be left untouched.
			terminatingEnv := &aiv1beta1.InfraEnv{}
			Expect(c.Get(ctx, types.NamespacedName{Name: infraEnv.Name, Namespace: infraEnv.Namespace}, terminatingEnv)).To(Succeed(), "refuses to drain or delete an ownerless Agent when the claimed InfraEnv is terminating")
			terminatingEnv.Finalizers = []string{sentinelFinalizer}
			Expect(c.Update(ctx, terminatingEnv)).To(Succeed(), "refuses to drain or delete an ownerless Agent when the claimed InfraEnv is terminating")
			Expect(c.Delete(ctx, terminatingEnv)).To(Succeed(), "refuses to drain or delete an ownerless Agent when the claimed InfraEnv is terminating")

			agent := newMatchingAgent("bmac-agent-terminating-ownerless", nil, "12-34-56-78-9A-BC", false)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "refuses to drain or delete an ownerless Agent when the claimed InfraEnv is terminating")

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "refuses to drain or delete an ownerless Agent when the claimed InfraEnv is terminating")

			untouched := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, untouched)).To(Succeed(), "refuses to drain or delete an ownerless Agent when the claimed InfraEnv is terminating")
			Expect(untouched.GetDeletionTimestamp()).To(BeNil(), "an ownerless Agent with a terminating claimed InfraEnv must not be deleted")
		})

		It("refuses to drain or delete an Agent with mixed InfraEnv owner refs under a live claimed InfraEnv", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-mixed-owner-refs", infraEnv)
			setupDeletingHost(host)

			agent := newMatchingAgent("bmac-agent-mixed-owners", infraEnv, "12-34-56-78-9A-BC", true)
			agent.OwnerReferences = append(agent.OwnerReferences, metav1.OwnerReference{
				Kind: "InfraEnv",
				Name: "testInfraEnvForeign",
				UID:  types.UID("99999999-9999-9999-9999-999999999999"),
			})
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "refuses to drain or delete an Agent with mixed InfraEnv owner refs under a live claimed InfraEnv")

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "refuses to drain or delete an Agent with mixed InfraEnv owner refs under a live claimed InfraEnv")

			untouched := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, untouched)).To(Succeed(), "refuses to drain or delete an Agent with mixed InfraEnv owner refs under a live claimed InfraEnv")
			Expect(untouched.GetDeletionTimestamp()).To(BeNil(), "an Agent with a foreign InfraEnv owner ref must be left alone even under a live selection")
		})

		It("removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent", func() {
			host := newDeletingClaimedHost("bmh-delete-foreign-consumer", infraEnv)
			host.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "test-machine"}
			host.Annotations = map[string]string{
				BMH_DELETE_ANNOTATION:         "true",
				BMH_CONSUMER_CLAIM_ANNOTATION: "stale-receipt",
			}
			setupDeletingHost(host)

			agent := newMatchingAgent("bmac-agent-delete-foreign-consumer", infraEnv, "12-34-56-78-9A-BC", false)
			Expect(c.Create(ctx, agent)).To(Succeed(), "removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent")

			// No drain is expected for a foreign-owned host.
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent")
			Expect(result).To(Equal(ctrl.Result{}), "removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent")
			Expect(updated.Spec.ConsumerRef).To(Equal(host.Spec.ConsumerRef), "a foreign consumer ref must never be touched")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent")
			Expect(updated.GetFinalizers()).To(ContainElement(sentinelFinalizer), "removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent")

			untouched := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, untouched)).To(Succeed(), "removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent")
			Expect(untouched.GetDeletionTimestamp()).To(BeNil(), "removes the finalizer and releases the claim without touching a foreign consumer ref or a foreign Agent")
		})

		It("drains and deletes the older attributed Agent when a newer Agent also matches by MAC", func() {
			setupSpoke()

			// A claim is retained on env A; the label moves to env B. Two MAC-matching Agents exist: an older A-owned one and a newer B-owned one.
			host := newDeletingClaimedHost("bmh-delete-attributed-ordering", infraEnv)
			setupDeletingHost(host)

			envB := newInfraEnv("testInfraEnvRelabelled")
			Expect(c.Create(ctx, envB)).To(Succeed(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")
			persisted.Labels = map[string]string{BMH_INFRA_ENV_LABEL: envB.Name}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")

			olderAgent := newMatchingAgent("bmac-agent-delete-older", infraEnv, "12-34-56-78-9A-BC", true)
			olderAgent.Spec.Hostname = "test-host-older.example.com"
			olderAgent.CreationTimestamp = metav1.NewTime(metav1.Now().Add(-2 * time.Second))
			olderAgent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, olderAgent)).To(Succeed(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")

			newerAgent := newMatchingAgent("bmac-agent-delete-newer", envB, "12-34-56-78-9A-BC", true)
			newerAgent.Spec.Hostname = "test-host-newer.example.com"
			newerAgent.CreationTimestamp = metav1.NewTime(time.Now())
			newerAgent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, newerAgent)).To(Succeed(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")

			// Sanity check: the foreign-owned Agent sorts first in the unfiltered MAC-match list.
			matched, matchErr := bmhr.agentsByMAC(ctx, host)
			Expect(matchErr).ToNot(HaveOccurred(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")
			Expect(matched).ToNot(BeEmpty(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")
			Expect(matched[0].Name).To(Equal(newerAgent.Name), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host-older.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host-older.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host-older.example.com").Return(nil)

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")

			// The older, attributed Agent is the one acted on. The newer B-owned Agent must be untouched.
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: newerAgent.Name}, newerAgent)).To(Succeed(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")
			Expect(newerAgent.DeletionTimestamp.IsZero()).To(BeTrue(), "drains and deletes the older attributed Agent when a newer Agent also matches by MAC")
		})

		It("drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-delete-same-selection-ordering", infraEnv)
			setupDeletingHost(host)

			envB := newInfraEnv("testInfraEnvNotClaimOwner")
			Expect(c.Create(ctx, envB)).To(Succeed(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")

			olderA := newMatchingAgent("bmac-agent-delete-a-owned", infraEnv, "12-34-56-78-9A-BC", true)
			olderA.Spec.Hostname = "test-host-a-owned.example.com"
			olderA.CreationTimestamp = metav1.NewTime(metav1.Now().Add(-2 * time.Second))
			olderA.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, olderA)).To(Succeed(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")

			newerB := newMatchingAgent("bmac-agent-delete-b-owned", envB, "12-34-56-78-9A-BC", true)
			newerB.Spec.Hostname = "test-host-b-owned.example.com"
			newerB.CreationTimestamp = metav1.NewTime(time.Now())
			newerB.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, newerB)).To(Succeed(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")

			// Sanity check: the foreign-owned Agent sorts first in the unfiltered MAC-match list.
			matched, matchErr := bmhr.agentsByMAC(ctx, host)
			Expect(matchErr).ToNot(HaveOccurred(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")
			Expect(matched).ToNot(BeEmpty(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")
			Expect(matched[0].Name).To(Equal(newerB.Name), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host-a-owned.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host-a-owned.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host-a-owned.example.com").Return(nil)

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")

			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: newerB.Name}, newerB)).To(Succeed(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")
			Expect(newerB.DeletionTimestamp.IsZero()).To(BeTrue(), "drains and deletes the A-owned Agent, not a newer B-owned Agent, when the selection is unchanged")
		})
		It("drains and deletes an Agent owned by the claimed InfraEnv even when the label is removed during deletion", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-delete-delabelled", infraEnv)
			setupDeletingHost(host)

			// The opt-in label is removed mid-deletion; the Agent is still owned
			// by the claimed InfraEnv.
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even when the label is removed during deletion")
			persisted.Labels = map[string]string{}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even when the label is removed during deletion")

			agent := newMatchingAgent("bmac-agent-delete-delabelled", infraEnv, "12-34-56-78-9A-BC", true)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even when the label is removed during deletion")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host.example.com").Return(nil)

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "drains and deletes an Agent owned by the claimed InfraEnv even when the label is removed during deletion")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "drains and deletes an Agent owned by the claimed InfraEnv even when the label is removed during deletion")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "claim must be retained while waiting for deprovisioning")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "drains and deletes an Agent owned by the claimed InfraEnv even when the label is removed during deletion")
		})

		It("completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer", func() {
			host := newDeletingClaimedHost("bmh-delete-claim-no-finalizer", infraEnv)
			// claim survives, BMAC finalizer is gone (e.g. another actor retired it)
			Expect(c.Create(ctx, host)).To(Succeed(), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
			hostCopy := host.DeepCopy()
			hostCopy.Finalizers = []string{sentinelFinalizer}
			Expect(c.Update(ctx, hostCopy)).To(Succeed(), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
			Expect(c.Delete(ctx, hostCopy)).To(Succeed(), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")

			// paused annotation must be retired along with the claim
			paused := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, paused)).To(Succeed(), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
			setAnnotation(&paused.ObjectMeta, BMH_PAUSED_ANNOTATION, "assisted-service-controller")
			Expect(c.Update(ctx, paused)).To(Succeed(), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")

			*records = nil
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
			Expect(result).To(Equal(ctrl.Result{}), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_PAUSED_ANNOTATION), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
			Expect(updated.GetFinalizers()).To(Equal([]string{sentinelFinalizer}), "completes terminal metadata cleanup for a deleting host with a surviving claim but no BMAC finalizer")
		})

		It("never re-acquires a claim on a terminating host whose BMAC finalizer is already gone", func() {
			host := newDeletingClaimedHost("bmh-delete-never-readded", infraEnv)
			Expect(c.Create(ctx, host)).To(Succeed(), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
			// Simulate a completed earlier cleanup: claim released, BMAC finalizer gone.
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
			persisted.Spec.ConsumerRef = nil
			delete(persisted.Annotations, BMH_CONSUMER_CLAIM_ANNOTATION)
			persisted.Finalizers = []string{sentinelFinalizer}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
			Expect(c.Delete(ctx, persisted)).To(Succeed(), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")

			for i := 0; i < 3; i++ {
				*records = nil
				result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
				Expect(err).ToNot(HaveOccurred(), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
				Expect(result).To(Equal(ctrl.Result{}), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
				for _, record := range *records {
					_, value := patchSpecConsumerRefState(record.data)
					Expect(value).To(BeNil(), "the claim must not be re-acquired on a terminating host whose finalizer is gone")
				}
			}

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
			Expect(updated.GetFinalizers()).To(Equal([]string{sentinelFinalizer}), "never re-acquires a claim on a terminating host whose BMAC finalizer is already gone")
		})

		It("acquires a claim for pending deletion work on a pre-claim host, then releases it on completion", func() {
			setupSpoke()

			host := newLabelledBMH("bmh-delete-legacy-acquire", infraEnv.Name)
			host.Annotations = map[string]string{BMH_DELETE_ANNOTATION: "true"}
			host.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			Expect(c.Create(ctx, host)).To(Succeed(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")
			Expect(c.Delete(ctx, host)).To(Succeed(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")

			agent := newMatchingAgent("bmac-agent-delete-legacy-acquire", infraEnv, "12-34-56-78-9A-BC", true)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host.example.com").Return(nil)

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")
			Expect(result.RequeueAfter).To(Equal(defaultRequeueAfterOnError), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "the legacy cleanup path must acquire a claim before destructive work")
			Expect(updated.Spec.ConsumerRef.UID).To(Equal(infraEnv.UID), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")

			// the host reaches the deleting state; the next reconcile completes and releases
			updated.Status.Provisioning.State = bmh_v1alpha1.StateDeleting
			Expect(c.Update(ctx, updated)).To(Succeed(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")

			_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")

			updated = &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")
			Expect(updated.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")
			Expect(updated.GetFinalizers()).To(Equal([]string{sentinelFinalizer}), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")

			deletedAgent := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, deletedAgent)).To(Succeed(), "acquires a claim for pending deletion work on a pre-claim host, then releases it on completion")
			Expect(deletedAgent.DeletionTimestamp).ToNot(BeNil(), "agent must be deleted during BMH removal")
		})

		It("leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion", func() {
			setupSpoke()

			envB := newInfraEnv("testInfraEnvDeletionB")
			Expect(c.Create(ctx, envB)).To(Succeed(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")

			host := newDeletingClaimedHost("bmh-delete-different-env-agent", infraEnv)
			setupDeletingHost(host)

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")
			persisted.Labels = map[string]string{BMH_INFRA_ENV_LABEL: envB.Name}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")

			agent := newMatchingAgent("bmac-agent-delete-different-env", envB, "12-34-56-78-9A-BC", true)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")
			Expect(result).To(Equal(ctrl.Result{}), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")

			untouched := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, untouched)).To(Succeed(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")
			Expect(untouched.Spec).To(Equal(agent.Spec), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")
			Expect(untouched.GetDeletionTimestamp()).To(BeNil(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "leaves an agent owned by a different InfraEnv untouched when the selection changed during deletion")
		})

		It("retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work", func() {
			setupSpoke()

			host := newDeletingClaimedHost("bmh-delete-transient-read", infraEnv)
			setupDeletingHost(host)

			agent := newMatchingAgent("bmac-agent-delete-transient", infraEnv, "12-34-56-78-9A-BC", true)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}
			Expect(c.Create(ctx, agent)).To(Succeed(), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-host.example.com"}}
			mockSpokeClient.EXPECT().GetNode(gomock.Any(), "test-host.example.com").Return(node, nil)
			mockClientFactory.EXPECT().ClientAndSetFromSecret(gomock.Any(), gomock.AssignableToTypeOf(&corev1.Secret{})).DoAndReturn(
				func(_ *hivev1.ClusterDeployment, secret *corev1.Secret) (spoke_k8s_client.SpokeK8sClient, *kubernetes.Clientset, error) {
					return mockSpokeClient, &kubernetes.Clientset{}, nil
				})
			mockDrainer.EXPECT().RunCordonOrUncordon(gomock.AssignableToTypeOf(&drain.Helper{}), node, true).Return(nil)
			mockDrainer.EXPECT().RunNodeDrain(gomock.AssignableToTypeOf(&drain.Helper{}), "test-host.example.com").Return(nil)

			envReadCalls := 0
			envReadFailAfter := 1 // allow the gate's read; fail the attribution read
			envReadFails := true
			flakyReader := &failingInfraEnvReader{Reader: c, calls: &envReadCalls, failAfter: &envReadFailAfter, fail: &envReadFails}

			flakyBmhr := &BMACReconciler{
				Client:                c,
				APIReader:             flakyReader,
				Scheme:                scheme.Scheme,
				Log:                   common.GetTestLog(),
				spokeClient:           fakeclient.NewClientBuilder().WithScheme(GetKubeClientSchemes()).Build(),
				ConvergedFlowEnabled:  true,
				PauseProvisionedBMHs:  true,
				Installer:             mockInstallerInternal,
				Drainer:               mockDrainer,
				SpokeK8sClientFactory: mockClientFactory,
			}

			_, err := flakyBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(HaveOccurred(), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")

			// nothing irreversible happened: agent intact, claim retained, finalizer retained
			unchanged := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, unchanged)).To(Succeed(), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")
			Expect(unchanged.Spec).To(Equal(agent.Spec), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")
			Expect(unchanged.GetDeletionTimestamp()).To(BeNil(), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")
			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")
			Expect(updated.Spec.ConsumerRef).ToNot(BeNil(), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")

			// transient failure clears: the deletion proceeds normally
			envReadFails = false
			_, err = flakyBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")

			updated = &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")
			Expect(updated.GetFinalizers()).To(ContainElement(BMH_FINALIZER_NAME), "retries the reconcile on a transient InfraEnv read error instead of irreversibly skipping Agent work")
		})

		It("stops cleanly when the BMH vanishes between the read and the claim write", func() {
			schemes := GetKubeClientSchemes()
			notFoundOnClaim := true
			nfRecords := &[]recordedPatch{}
			nfPatch := interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					data, err := patch.Data(obj)
					Expect(err).ToNot(HaveOccurred(), "stops cleanly when the BMH vanishes between the read and the claim write")
					if spec := patchDataField(data, "spec"); spec != nil {
						if _, hasRef := spec["consumerRef"]; hasRef && notFoundOnClaim {
							*nfRecords = append(*nfRecords, recordedPatch{resource: fmt.Sprintf("%T", obj), data: data})
							return k8serrors.NewNotFound(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName())
						}
					}
					*nfRecords = append(*nfRecords, recordedPatch{resource: fmt.Sprintf("%T", obj), data: data})
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}
			nf := fakeclient.NewClientBuilder().WithScheme(schemes).WithInterceptorFuncs(nfPatch).Build()

			host := newLabelledBMH("bmh-claim-notfound", infraEnv.Name)
			Expect(nf.Create(ctx, host)).To(Succeed(), "stops cleanly when the BMH vanishes between the read and the claim write")
			envCopy := infraEnv.DeepCopy()
			envCopy.ResourceVersion = ""
			Expect(nf.Create(ctx, envCopy)).To(Succeed(), "stops cleanly when the BMH vanishes between the read and the claim write")

			nfBmhr := &BMACReconciler{
				Client:               nf,
				APIReader:            nf,
				Scheme:               scheme.Scheme,
				Log:                  common.GetTestLog(),
				spokeClient:          fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
				ConvergedFlowEnabled: false,
				PauseProvisionedBMHs: true,
				Installer:            mockInstallerInternal,
			}
			result, err := nfBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "stops cleanly when the BMH vanishes between the read and the claim write")
			Expect(result).To(Equal(ctrl.Result{}), "stops cleanly when the BMH vanishes between the read and the claim write")
			Expect(*nfRecords).To(HaveLen(1), "exactly the attempted claim patch must be recorded; workload writes must not follow")
		})

		It("stops cleanly when the BMH vanishes between the read and the release write", func() {
			host := newLabelledBMH("bmh-release-notfound", infraEnv.Name)
			claimHost(host, infraEnv)
			Expect(c.Create(ctx, host)).To(Succeed(), "stops cleanly when the BMH vanishes between the read and the release write")
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "stops cleanly when the BMH vanishes between the read and the release write")
			persisted.Labels = map[string]string{}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "stops cleanly when the BMH vanishes between the read and the release write")

			claimedCopy := persisted.DeepCopy()
			claimedCopy.ResourceVersion = ""
			envCopy := infraEnv.DeepCopy()
			envCopy.ResourceVersion = ""

			schemes := GetKubeClientSchemes()
			notFoundOnRelease := true
			nf := fakeclient.NewClientBuilder().WithScheme(schemes).WithObjects(claimedCopy, envCopy).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					data, err := patch.Data(obj)
					Expect(err).ToNot(HaveOccurred(), "stops cleanly when the BMH vanishes between the read and the release write")
					if spec := patchDataField(data, "spec"); spec != nil {
						if v, hasRef := spec["consumerRef"]; hasRef && v == nil && notFoundOnRelease {
							return k8serrors.NewNotFound(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName())
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			nfBmhr := &BMACReconciler{
				Client:               nf,
				APIReader:            nf,
				Scheme:               scheme.Scheme,
				Log:                  common.GetTestLog(),
				spokeClient:          fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
				ConvergedFlowEnabled: false,
				PauseProvisionedBMHs: true,
				Installer:            mockInstallerInternal,
			}
			result, err := nfBmhr.Reconcile(ctx, newBMHRequest(claimedCopy))
			Expect(err).ToNot(HaveOccurred(), "stops cleanly when the BMH vanishes between the read and the release write")
			Expect(result).To(Equal(ctrl.Result{}), "stops cleanly when the BMH vanishes between the read and the release write")
		})

		It("returns the conflict error on a failed release write and completes on retry", func() {
			host := newLabelledBMH("bmh-release-conflict", infraEnv.Name)
			claimHost(host, infraEnv)
			Expect(c.Create(ctx, host)).To(Succeed(), "returns the conflict error on a failed release write and completes on retry")
			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "returns the conflict error on a failed release write and completes on retry")
			persisted.Labels = map[string]string{}
			Expect(c.Update(ctx, persisted)).To(Succeed(), "returns the conflict error on a failed release write and completes on retry")

			claimedCopy := persisted.DeepCopy()
			claimedCopy.ResourceVersion = ""
			envCopy := infraEnv.DeepCopy()
			envCopy.ResourceVersion = ""

			schemes := GetKubeClientSchemes()
			injectConflict := true
			conflicting := fakeclient.NewClientBuilder().WithScheme(schemes).WithObjects(claimedCopy, envCopy).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					data, err := patch.Data(obj)
					Expect(err).ToNot(HaveOccurred(), "returns the conflict error on a failed release write and completes on retry")
					if spec := patchDataField(data, "spec"); spec != nil {
						if v, hasRef := spec["consumerRef"]; hasRef && v == nil && injectConflict {
							injectConflict = false
							return k8serrors.NewConflict(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName(), fmt.Errorf("the object has been modified"))
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			conflictingBmhr := &BMACReconciler{
				Client:               conflicting,
				APIReader:            conflicting,
				Scheme:               scheme.Scheme,
				Log:                  common.GetTestLog(),
				spokeClient:          fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
				ConvergedFlowEnabled: false,
				PauseProvisionedBMHs: true,
				Installer:            mockInstallerInternal,
			}

			_, err := conflictingBmhr.Reconcile(ctx, newBMHRequest(claimedCopy))
			Expect(err).To(HaveOccurred(), "returns the conflict error on a failed release write and completes on retry")
			Expect(k8serrors.IsConflict(err)).To(BeTrue(), "returns the conflict error on a failed release write and completes on retry")

			_, err = conflictingBmhr.Reconcile(ctx, newBMHRequest(claimedCopy))
			Expect(err).ToNot(HaveOccurred(), "returns the conflict error on a failed release write and completes on retry")
			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(conflicting.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "returns the conflict error on a failed release write and completes on retry")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "returns the conflict error on a failed release write and completes on retry")
		})

		It("fails the reconcile without patching when the Agent list fails", func() {
			schemes := GetKubeClientSchemes()
			*records = nil

			failingBmhr := &BMACReconciler{
				Client:               &listFailingClient{Client: c, failAgentList: true},
				APIReader:            c,
				Scheme:               scheme.Scheme,
				Log:                  common.GetTestLog(),
				spokeClient:          fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
				ConvergedFlowEnabled: false,
				PauseProvisionedBMHs: true,
				Installer:            mockInstallerInternal,
			}

			host := newLabelledBMH("bmh-findagent-list-failure", infraEnv.Name)
			claimHost(host, infraEnv)
			Expect(c.Create(ctx, host)).To(Succeed(), "fails the reconcile without patching when the Agent list fails")

			result, err := failingBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(HaveOccurred(), "fails the reconcile without patching when the Agent list fails")
			Expect(err.Error()).To(ContainSubstring("failed to list agents in namespace"), "fails the reconcile without patching when the Agent list fails")
			Expect(result).To(Equal(ctrl.Result{}), "fails the reconcile without patching when the Agent list fails")
			Expect(*records).To(BeEmpty(), "fails the reconcile without patching when the Agent list fails")
		})

		It("returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted", func() {
			setupSpoke()

			agent := newMatchingAgent("bmac-agent-delete-legacy-notfound", infraEnv, "12-34-56-78-9A-BC", true)
			agent.Spec.ClusterDeploymentName = &aiv1beta1.ClusterReference{Name: clusterDeployment.Name, Namespace: clusterDeployment.Namespace}

			schemes := GetKubeClientSchemes()
			notFoundOnClaim := true
			claimAttempts := 0
			nonClaimPatches := 0
			nf := fakeclient.NewClientBuilder().WithScheme(schemes).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					data, err := patch.Data(obj)
					Expect(err).ToNot(HaveOccurred(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")
					if spec := patchDataField(data, "spec"); spec != nil {
						if _, hasRef := spec["consumerRef"]; hasRef && notFoundOnClaim {
							claimAttempts++
							// Rejected write: do NOT forward the patch.
							return k8serrors.NewNotFound(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName())
						}
					} else {
						nonClaimPatches++
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			nfHost := newLabelledBMH("bmh-delete-legacy-notfound", infraEnv.Name)
			nfHost.Annotations = map[string]string{BMH_DELETE_ANNOTATION: "true"}
			nfHost.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			Expect(nf.Create(ctx, nfHost)).To(Succeed(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")
			Expect(nf.Delete(ctx, nfHost)).To(Succeed(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")

			terminating := &bmh_v1alpha1.BareMetalHost{}
			Expect(nf.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: nfHost.Name}, terminating)).To(Succeed(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")
			Expect(terminating.DeletionTimestamp.IsZero()).To(BeFalse(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")

			e := infraEnv.DeepCopy()
			e.ResourceVersion = ""
			Expect(nf.Create(ctx, e)).To(Succeed(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")
			a := agent.DeepCopy()
			a.ResourceVersion = ""
			Expect(nf.Create(ctx, a)).To(Succeed(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")

			nfBmhr := &BMACReconciler{
				Client:                nf,
				APIReader:             nf,
				Scheme:                scheme.Scheme,
				Log:                   common.GetTestLog(),
				spokeClient:           fakeclient.NewClientBuilder().WithScheme(schemes).Build(),
				ConvergedFlowEnabled:  true,
				PauseProvisionedBMHs:  true,
				Installer:             mockInstallerInternal,
				Drainer:               mockDrainer,
				SpokeK8sClientFactory: mockClientFactory,
			}

			result, err := nfBmhr.Reconcile(ctx, newBMHRequest(nfHost))
			Expect(err).ToNot(HaveOccurred(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")
			Expect(result).To(Equal(ctrl.Result{}), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")

			Expect(claimAttempts).To(Equal(1), "exactly one claim attempt must be rejected")
			Expect(nonClaimPatches).To(Equal(0), "no other patch (including BMAC bookkeeping) may be issued against the rejected claim")

			Expect(nf.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: nfHost.Name}, terminating)).To(Succeed(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")
			Expect(terminating.Spec.ConsumerRef).To(BeNil(), "the rejected claim must not have been applied to the stored host")
			Expect(metav1.HasAnnotation(terminating.ObjectMeta, BMH_CONSUMER_CLAIM_ANNOTATION)).To(BeFalse(), "the rejected claim must not have recorded its receipt")

			untouched := &aiv1beta1.Agent{}
			Expect(nf.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, untouched)).To(Succeed(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")
			Expect(untouched.GetDeletionTimestamp()).To(BeNil(), "returns cleanly without draining or deleting the Agent when the legacy deletion claim cannot be persisted")
		})
		It("retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim", func() {
			host := newBMH("bmh-delete-legacy", &bmh_v1alpha1.BareMetalHostSpec{BootMACAddress: "12-34-56-78-9A-BC"})
			host.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			setupDeletingHost(host)

			agent := newMatchingAgent("bmac-agent-delete-legacy", nil, "12-34-56-78-9A-BC", false)
			Expect(c.Create(ctx, agent)).To(Succeed(), "retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim")
			Expect(result).To(Equal(ctrl.Result{}), "retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim")
			Expect(updated.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim")
			Expect(updated.GetFinalizers()).To(ContainElement(sentinelFinalizer), "retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim")

			untouched := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: agent.Name}, untouched)).To(Succeed(), "retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim")
			Expect(untouched.GetDeletionTimestamp()).To(BeNil(), "retires only BMAC-private bookkeeping for a legacy deleting host with no live selection and no claim")
		})

		It("does not add a finalizer or a claim to a freshly deleting host that was never managed", func() {
			host := newBMH("bmh-delete-fresh", &bmh_v1alpha1.BareMetalHostSpec{})
			host.Finalizers = []string{sentinelFinalizer}
			setupDeletingHost(host)

			*records = nil
			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "does not add a finalizer or a claim to a freshly deleting host that was never managed")
			Expect(result).To(Equal(ctrl.Result{}), "does not add a finalizer or a claim to a freshly deleting host that was never managed")

			updated := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, updated)).To(Succeed(), "does not add a finalizer or a claim to a freshly deleting host that was never managed")
			Expect(updated.GetFinalizers()).To(Equal([]string{sentinelFinalizer}), "does not add a finalizer or a claim to a freshly deleting host that was never managed")
			Expect(updated.Spec.ConsumerRef).To(BeNil(), "does not add a finalizer or a claim to a freshly deleting host that was never managed")
			Expect(*records).To(BeEmpty(), "does not add a finalizer or a claim to a freshly deleting host that was never managed")
		})
	})
	Context("consumer claim acquisition", func() {
		BeforeEach(func() {
			beforeEachBase()
		})

		It("persists a claim before touching workload fields", func() {
			host := newLabelledBMH("bmh-claim", infraEnv.Name)
			Expect(c.Create(ctx, host)).To(Succeed(), "persists a claim before touching workload fields")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "persists a claim before touching workload fields")
			Expect(result).To(Equal(ctrl.Result{}), "persists a claim before touching workload fields")

			Expect(*records).ToNot(BeEmpty(), "persists a claim before touching workload fields")

			first := (*records)[0]
			firstData := patchDataField(first.data, "spec")
			Expect(firstData).To(HaveKey("consumerRef"), "persists a claim before touching workload fields")
			Expect(firstData).ToNot(HaveKey("image"), "persists a claim before touching workload fields")
			Expect(firstData).ToNot(HaveKey("online"), "persists a claim before touching workload fields")
			Expect(firstData).ToNot(HaveKey("automatedCleaningMode"), "persists a claim before touching workload fields")
			Expect(firstData).ToNot(HaveKey("customDeploy"), "persists a claim before touching workload fields")
			firstMeta := patchDataField(first.data, "metadata")
			Expect(firstMeta).To(HaveKey("resourceVersion"), "persists a claim before touching workload fields")
			Expect(firstMeta).To(HaveKey("annotations"), "persists a claim before touching workload fields")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "persists a claim before touching workload fields")
			Expect(persisted.Spec.ConsumerRef).ToNot(BeNil(), "persists a claim before touching workload fields")
			Expect(persisted.Spec.ConsumerRef.Kind).To(Equal("InfraEnv"), "persists a claim before touching workload fields")
			Expect(persisted.Spec.ConsumerRef.APIVersion).To(Equal(aiv1beta1.GroupVersion.String()), "persists a claim before touching workload fields")
			Expect(persisted.Spec.ConsumerRef.Namespace).To(Equal(testNamespace), "persists a claim before touching workload fields")
			Expect(persisted.Spec.ConsumerRef.Name).To(Equal(infraEnv.Name), "persists a claim before touching workload fields")
			Expect(persisted.Spec.ConsumerRef.UID).To(Equal(infraEnv.UID), "persists a claim before touching workload fields")
			Expect(persisted.Spec.ConsumerRef.ResourceVersion).To(BeEmpty(), "persists a claim before touching workload fields")
			Expect(persisted.Spec.ConsumerRef.FieldPath).To(BeEmpty(), "persists a claim before touching workload fields")
			Expect(persisted.GetAnnotations()).To(HaveKeyWithValue(BMH_CONSUMER_CLAIM_ANNOTATION, recordedBMHClaimReceipt(&corev1.ObjectReference{Namespace: infraEnv.Namespace, Name: infraEnv.Name, UID: infraEnv.UID})), "persists a claim before touching workload fields")

			Expect(persisted.Spec.Online).To(BeTrue(), "persists a claim before touching workload fields")
			Expect(persisted.Spec.Image).ToNot(BeNil(), "persists a claim before touching workload fields")
			Expect(persisted.Spec.Image.URL).To(Equal("https://iso.example.com/discovery.iso"), "persists a claim before touching workload fields")

			// The deferred patch after the claim must be based on the post-claim resourceVersion.
			Expect(len(*records)).To(BeNumerically(">=", 2), "persists a claim before touching workload fields")
			secondRV := patchResourceVersion((*records)[1].data)
			Expect(secondRV).To(BeNumerically(">", patchResourceVersion(first.data)), "persists a claim before touching workload fields")
		})

		It("persists a claim before customDeploy handling in the converged flow, with no agent present", func() {
			bmhr.ConvergedFlowEnabled = true
			host := newLabelledBMH("bmh-claim-converged", infraEnv.Name)
			host.Spec.CustomDeploy = &bmh_v1alpha1.CustomDeploy{}
			Expect(c.Create(ctx, host)).To(Succeed(), "persists a claim before customDeploy handling in the converged flow, with no agent present")

			ppi := &bmh_v1alpha1.PreprovisioningImage{
				ObjectMeta: metav1.ObjectMeta{Name: host.Name, Namespace: testNamespace},
				Status: bmh_v1alpha1.PreprovisioningImageStatus{
					ImageUrl: "https://iso.example.com/discovery.iso",
					Conditions: []metav1.Condition{
						{
							Type:   string(bmh_v1alpha1.ConditionImageReady),
							Status: metav1.ConditionTrue,
							Reason: aiv1beta1.InfraEnvAvailableReason,
						},
					},
				},
			}
			Expect(c.Create(ctx, ppi)).To(Succeed(), "persists a claim before customDeploy handling in the converged flow, with no agent present")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "persists a claim before customDeploy handling in the converged flow, with no agent present")
			Expect(result).To(Equal(ctrl.Result{}), "persists a claim before customDeploy handling in the converged flow, with no agent present")

			Expect(*records).ToNot(BeEmpty(), "persists a claim before customDeploy handling in the converged flow, with no agent present")
			first := (*records)[0]
			firstData := patchDataField(first.data, "spec")
			Expect(firstData).To(HaveKey("consumerRef"), "persists a claim before customDeploy handling in the converged flow, with no agent present")
			Expect(firstData).ToNot(HaveKey("customDeploy"), "persists a claim before customDeploy handling in the converged flow, with no agent present")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "persists a claim before customDeploy handling in the converged flow, with no agent present")
			Expect(persisted.Spec.ConsumerRef).ToNot(BeNil(), "persists a claim before customDeploy handling in the converged flow, with no agent present")
			Expect(persisted.Spec.ConsumerRef.UID).To(Equal(infraEnv.UID), "persists a claim before customDeploy handling in the converged flow, with no agent present")
			Expect(persisted.Spec.CustomDeploy).ToNot(BeNil(), "persists a claim before customDeploy handling in the converged flow, with no agent present")
			Expect(persisted.Spec.CustomDeploy.Method).To(Equal(ASSISTED_DEPLOY_METHOD), "persists a claim before customDeploy handling in the converged flow, with no agent present")
		})

		It("does not write a claim again on repeat reconcile", func() {
			host := newLabelledBMH("bmh-claim-idempotent", infraEnv.Name)
			Expect(c.Create(ctx, host)).To(Succeed(), "does not write a claim again on repeat reconcile")

			_, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "does not write a claim again on repeat reconcile")
			Expect(countClaimWrites()).To(Equal(1), "does not write a claim again on repeat reconcile")

			*records = nil
			_, err = bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "does not write a claim again on repeat reconcile")
			Expect(countClaimWrites()).To(Equal(0), "does not write a claim again on repeat reconcile")
		})

		DescribeTable("leaves foreign consumers untouched", func(mutate func(*bmh_v1alpha1.BareMetalHost), retiresBookkeeping bool, description string) {
			host := newLabelledBMH("bmh-foreign", infraEnv.Name)
			mutate(host)
			Expect(c.Create(ctx, host)).To(Succeed(), "does not write a claim again on repeat reconcile")

			correspondingAgent := newMatchingAgent("bmac-agent-foreign", infraEnv, "12-34-56-78-9A-BC", false)
			Expect(c.Create(ctx, correspondingAgent)).To(Succeed(), "does not write a claim again on repeat reconcile")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "reconcile should not fail for host %s: %v", description, err)
			Expect(result).To(Equal(ctrl.Result{}), "does not write a claim again on repeat reconcile")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "does not write a claim again on repeat reconcile")
			Expect(persisted.Spec.ConsumerRef).To(Equal(host.Spec.ConsumerRef), "does not write a claim again on repeat reconcile")

			persistedAgent := &aiv1beta1.Agent{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: correspondingAgent.Name}, persistedAgent)).To(Succeed(), "does not write a claim again on repeat reconcile")
			Expect(persistedAgent.Spec).To(Equal(correspondingAgent.Spec), "does not write a claim again on repeat reconcile")

			if retiresBookkeeping {
				// The unverifiable ref is foreign, so it stays untouched; the only
				// permitted write removes BMAC's private receipt of it.
				Expect(*records).To(HaveLen(1), "a foreign consumer with BMAC bookkeeping must produce exactly one bookkeeping-retirement patch")
				data := (*records)[0].data
				spec := patchDataField(data, "spec")
				Expect(spec).To(BeNil(), "the bookkeeping retirement must not modify spec or the consumerRef")
				md := patchDataField(data, "metadata")
				Expect(md).To(HaveKey("resourceVersion"), "the bookkeeping retirement must be a version-checked patch")
				return
			}
			Expect(*records).To(BeEmpty(), "a foreign consumer host must not produce any writes")
		},
			Entry("a Machine consumer", func(h *bmh_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "test-machine"}
			}, false, "Machine consumer"),
			Entry("an InfraEnv consumer recorded by no one (no receipt)", func(h *bmh_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{
					APIVersion: aiv1beta1.GroupVersion.String(),
					Kind:       "InfraEnv",
					Namespace:  testNamespace,
					Name:       "testInfraEnv",
					UID:        "5f1c3d6e-9a8b-4c5d-a6b7-8c9d0e1f2a3b",
				}
			}, false, "unrecorded InfraEnv consumer"),
			Entry("an InfraEnv consumer with a different UID", func(h *bmh_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{
					APIVersion: aiv1beta1.GroupVersion.String(),
					Kind:       "InfraEnv",
					Namespace:  testNamespace,
					Name:       "testInfraEnv",
					UID:        types.UID("11111111-2222-3333-4444-555555555555"),
				}
			}, false, "InfraEnv consumer with different UID"),
			Entry("an InfraEnv consumer in a different namespace reference", func(h *bmh_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{
					APIVersion: aiv1beta1.GroupVersion.String(),
					Kind:       "InfraEnv",
					Namespace:  "other-namespace",
					Name:       "testInfraEnv",
					UID:        "5f1c3d6e-9a8b-4c5d-a6b7-8c9d0e1f2a3b",
				}
				// A matching receipt isolates the namespace-mismatch rejection.
				h.SetAnnotations(map[string]string{BMH_CONSUMER_CLAIM_ANNOTATION: "other-namespace/testInfraEnv@5f1c3d6e-9a8b-4c5d-a6b7-8c9d0e1f2a3b"})
			}, true, "InfraEnv consumer in a different namespace"),
			Entry("an empty consumerRef object", func(h *bmh_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{}
			}, false, "empty consumerRef"),
			Entry("an InfraEnv consumer with a FieldPath set", func(h *bmh_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{
					APIVersion: aiv1beta1.GroupVersion.String(),
					Kind:       "InfraEnv",
					Namespace:  testNamespace,
					Name:       "testInfraEnv",
					UID:        "5f1c3d6e-9a8b-4c5d-a6b7-8c9d0e1f2a3b",
					FieldPath:  "spec",
				}
				// A matching receipt isolates the FieldPath rejection.
				h.SetAnnotations(map[string]string{BMH_CONSUMER_CLAIM_ANNOTATION: "testNamespace/testInfraEnv@5f1c3d6e-9a8b-4c5d-a6b7-8c9d0e1f2a3b"})
			}, true, "InfraEnv consumer with FieldPath"),
			Entry("an InfraEnv consumer with a ResourceVersion set", func(h *bmh_v1alpha1.BareMetalHost) {
				h.Spec.ConsumerRef = &corev1.ObjectReference{
					APIVersion:      aiv1beta1.GroupVersion.String(),
					Kind:            "InfraEnv",
					Namespace:       testNamespace,
					Name:            "testInfraEnv",
					UID:             "5f1c3d6e-9a8b-4c5d-a6b7-8c9d0e1f2a3b",
					ResourceVersion: "123",
				}
				// A matching receipt isolates the ResourceVersion rejection.
				h.SetAnnotations(map[string]string{BMH_CONSUMER_CLAIM_ANNOTATION: "testNamespace/testInfraEnv@5f1c3d6e-9a8b-4c5d-a6b7-8c9d0e1f2a3b"})
			}, true, "InfraEnv consumer with ResourceVersion"),
		)

		It("keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it", func() {
			host := newLabelledBMH("bmh-foreign-cleanup", infraEnv.Name)
			host.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "test-machine"}
			host.Finalizers = []string{BMH_FINALIZER_NAME, sentinelFinalizer}
			host.Annotations = map[string]string{
				BMH_CONSUMER_CLAIM_ANNOTATION: "testInfraEnv-routing-value-that-does-not-match",
			}
			Expect(c.Create(ctx, host)).To(Succeed(), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")

			result, err := bmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")
			Expect(result).To(Equal(ctrl.Result{}), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")
			Expect(persisted.Spec.ConsumerRef).To(Equal(host.Spec.ConsumerRef), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")
			Expect(persisted.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")
			Expect(persisted.GetFinalizers()).ToNot(ContainElement(BMH_FINALIZER_NAME), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")
			Expect(persisted.GetFinalizers()).To(ContainElement(sentinelFinalizer), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")

			Expect(*records).To(HaveLen(1), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")
			data := (*records)[0].data
			spec := patchDataField(data, "spec")
			Expect(spec).ToNot(HaveKey("consumerRef"), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")
			md := patchDataField(data, "metadata")
			Expect(md).To(HaveKey("resourceVersion"), "keeps a foreign consumer's ref but retires BMAC-private bookkeeping for it")
		})

		It("returns a retryable error when the claim write conflicts and does not continue", func() {
			schemes := GetKubeClientSchemes()
			conflictOnClaim := true
			conflicting := fakeclient.NewClientBuilder().WithScheme(schemes).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					data, err := patch.Data(obj)
					Expect(err).ToNot(HaveOccurred(), "returns a retryable error when the claim write conflicts and does not continue")
					if _, isBMH := obj.(*bmh_v1alpha1.BareMetalHost); isBMH && conflictOnClaim {
						if spec := patchDataField(data, "spec"); spec != nil {
							if _, hasRef := spec["consumerRef"]; hasRef {
								conflictOnClaim = false
								return k8serrors.NewConflict(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName(), fmt.Errorf("the object has been modified"))
							}
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			host := newLabelledBMH("bmh-claim-conflict", infraEnv.Name)
			envCopy := infraEnv.DeepCopy()
			envCopy.ResourceVersion = ""
			Expect(conflicting.Create(ctx, envCopy)).To(Succeed(), "returns a retryable error when the claim write conflicts and does not continue")
			Expect(conflicting.Create(ctx, host)).To(Succeed(), "returns a retryable error when the claim write conflicts and does not continue")

			conflictedBmhr := &BMACReconciler{
				Client:               conflicting,
				APIReader:            conflicting,
				Scheme:               scheme.Scheme,
				Log:                  common.GetTestLog(),
				ConvergedFlowEnabled: false,
				PauseProvisionedBMHs: true,
				Installer:            mockInstallerInternal,
			}

			_, err := conflictedBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(HaveOccurred(), "returns a retryable error when the claim write conflicts and does not continue")
			Expect(k8serrors.IsConflict(err)).To(BeTrue(), "returns a retryable error when the claim write conflicts and does not continue")

			persisted := &bmh_v1alpha1.BareMetalHost{}
			Expect(conflicting.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, persisted)).To(Succeed(), "returns a retryable error when the claim write conflicts and does not continue")
			Expect(persisted.Spec.ConsumerRef).To(BeNil(), "returns a retryable error when the claim write conflicts and does not continue")
			Expect(persisted.GetAnnotations()).ToNot(HaveKey(BMH_CONSUMER_CLAIM_ANNOTATION), "returns a retryable error when the claim write conflicts and does not continue")
		})

		It("stops cleanly without retrying when a foreign consumerRef is observed after a conflict", func() {
			schemes := GetKubeClientSchemes()
			var patches [][]byte
			conflicting := fakeclient.NewClientBuilder().WithScheme(schemes).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					data, err := patch.Data(obj)
					Expect(err).ToNot(HaveOccurred(), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")
					patches = append(patches, data)
					if spec := patchDataField(data, "spec"); spec != nil {
						if _, hasRef := spec["consumerRef"]; hasRef {
							return k8serrors.NewConflict(schema.GroupResource{Group: "metal3.io", Resource: "baremetalhosts"}, obj.GetName(), fmt.Errorf("the object has been modified"))
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			host := newLabelledBMH("bmh-claim-conflict-foreign", infraEnv.Name)
			envCopy := infraEnv.DeepCopy()
			envCopy.ResourceVersion = ""
			Expect(conflicting.Create(ctx, envCopy)).To(Succeed(), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")
			Expect(conflicting.Create(ctx, host)).To(Succeed(), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")

			conflictedBmhr := &BMACReconciler{
				Client:               conflicting,
				APIReader:            conflicting,
				Scheme:               scheme.Scheme,
				Log:                  common.GetTestLog(),
				ConvergedFlowEnabled: false,
				PauseProvisionedBMHs: true,
				Installer:            mockInstallerInternal,
			}

			_, err := conflictedBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).To(HaveOccurred(), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")

			// A foreign consumer appears before the retry lands
			foreign := &bmh_v1alpha1.BareMetalHost{}
			Expect(conflicting.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: host.Name}, foreign)).To(Succeed(), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")
			foreign.Spec.ConsumerRef = &corev1.ObjectReference{APIVersion: "machine.openshift.io/v1beta1", Kind: "Machine", Namespace: "openshift-machine-api", Name: "other-machine"}
			Expect(conflicting.Update(ctx, foreign)).To(Succeed(), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")

			patches = nil
			result, err := conflictedBmhr.Reconcile(ctx, newBMHRequest(host))
			Expect(err).ToNot(HaveOccurred(), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")
			Expect(result).To(Equal(ctrl.Result{}), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")
			Expect(patches).To(BeEmpty(), "stops cleanly without retrying when a foreign consumerRef is observed after a conflict")
		})

		It("stops cleanly when the BMH does not exist", func() {
			result, err := bmhr.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: "does-not-exist"}})
			Expect(err).ToNot(HaveOccurred(), "stops cleanly when the BMH does not exist")
			Expect(result).To(Equal(ctrl.Result{}), "stops cleanly when the BMH does not exist")
		})
	})
})
