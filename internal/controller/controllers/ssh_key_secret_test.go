package controllers

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/ginkgo/extensions/table"
	. "github.com/onsi/gomega"
	hiveext "github.com/openshift/assisted-service/api/hiveextension/v1beta1"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/gencrypto"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("getSSHKeyFromSecret", func() {
	const secretName = "ssh-key"
	var (
		userKey   string
		ctx       = context.Background()
		c         client.Client
		infraEnv  *aiv1beta1.InfraEnv
		secretKey = types.NamespacedName{Namespace: testNamespace, Name: secretName}
	)

	newOwner := func(name string) *aiv1beta1.InfraEnv {
		owner := newInfraEnvImage(name, testNamespace, aiv1beta1.InfraEnvSpec{})
		owner.UID = types.UID(name + "-uid")
		Expect(c.Create(ctx, owner)).To(Succeed())
		return owner
	}

	getTestSecret := func() *corev1.Secret {
		secret := &corev1.Secret{}
		Expect(c.Get(ctx, secretKey, secret)).To(Succeed())
		return secret
	}

	createUserSecret := func(data map[string][]byte) {
		Expect(c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: testNamespace},
			Data:       data,
		})).To(Succeed())
	}

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		infraEnv = newOwner("infraenv")
		var err error
		userKey, _, err = gencrypto.SSHKeyPair()
		Expect(err).NotTo(HaveOccurred())
	})

	It("generates a keypair into a new Secret owned by the object", func() {
		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.generated).To(BeTrue())

		secret := getTestSecret()
		Expect(secret.Type).To(Equal(corev1.SecretTypeSSHAuth))
		Expect(secret.Labels).To(HaveKeyWithValue(WatchResourceLabel, WatchResourceValue))
		Expect(secret.Labels).To(HaveKeyWithValue(BackupLabel, BackupLabelValue))
		Expect(secret.OwnerReferences).To(HaveLen(1))
		Expect(secret.OwnerReferences[0].UID).To(Equal(infraEnv.UID))
		Expect(result.publicKey).To(Equal(string(secret.Data[sshPublicKeySecretKey])))

		privateKey, err := ssh.ParsePrivateKey(secret.Data[corev1.SSHAuthPrivateKey])
		Expect(err).NotTo(HaveOccurred())
		Expect(string(ssh.MarshalAuthorizedKey(privateKey.PublicKey()))).To(HavePrefix(result.publicKey))
	})

	It("keeps reporting the generated Secret on later calls", func() {
		first, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		second, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(second.generated).To(BeTrue())
		Expect(second.publicKey).To(Equal(first.publicKey))
		Expect(getTestSecret().OwnerReferences).To(HaveLen(1))
	})

	It("adds every object that uses a generated Secret as an owner", func() {
		_, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())

		clusterInstall := &hiveext.AgentClusterInstall{
			ObjectMeta: metav1.ObjectMeta{Name: "aci", Namespace: testNamespace, UID: "aci-uid"},
		}
		Expect(c.Create(ctx, clusterInstall)).To(Succeed())
		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, clusterInstall, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.generated).To(BeTrue())

		owners := getTestSecret().OwnerReferences
		Expect(owners).To(HaveLen(2))
		Expect([]types.UID{owners[0].UID, owners[1].UID}).To(ConsistOf(infraEnv.UID, clusterInstall.UID))
	})

	It("reads a Secret created by the user with only ssh-publickey, labels it and does not own it", func() {
		createUserSecret(map[string][]byte{sshPublicKeySecretKey: []byte(userKey + "\n")})

		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.generated).To(BeFalse())
		Expect(result.publicKey).To(Equal(userKey))

		secret := getTestSecret()
		Expect(secret.Labels).To(HaveKeyWithValue(WatchResourceLabel, WatchResourceValue))
		Expect(secret.Labels).To(HaveKeyWithValue(BackupLabel, BackupLabelValue))
		Expect(secret.OwnerReferences).To(BeEmpty())
	})

	It("does not take a user Secret owned by another kind of object as generated", func() {
		Expect(c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: testNamespace,
				OwnerReferences: []metav1.OwnerReference{
					{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid"},
				},
			},
			Data: map[string][]byte{sshPublicKeySecretKey: []byte(userKey)},
		})).To(Succeed())

		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.generated).To(BeFalse())
		Expect(result.publicKey).To(Equal(userKey))
		owners := getTestSecret().OwnerReferences
		Expect(owners).To(HaveLen(1))
		Expect(owners[0].UID).To(Equal(types.UID("other-uid")))
	})

	It("reports a Secret without ssh-publickey as invalid", func() {
		createUserSecret(map[string][]byte{corev1.SSHAuthPrivateKey: []byte("private")})

		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.missing).To(BeFalse())
		Expect(result.message).To(ContainSubstring(sshPublicKeySecretKey))
		Expect(result.publicKey).To(BeEmpty())
	})

	DescribeTable("reports a Secret with an invalid key without quoting it",
		func(value string, withKey bool, secretPart string) {
			if withKey {
				// userKey is generated in BeforeEach, after the entries are built
				value += userKey
			}
			createUserSecret(map[string][]byte{sshPublicKeySecretKey: []byte(value)})

			result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.missing).To(BeFalse())
			Expect(result.publicKey).To(BeEmpty())
			Expect(result.message).NotTo(ContainSubstring(secretPart))
		},
		Entry("malformed key", "-----BEGIN OPENSSH PRIVATE KEY----- b3BlbnNzaC1rZXktdjE", false, "b3BlbnNzaC1rZXktdjE"),
		Entry("unsupported option", `environment="TOKEN=sensitive",unknown-option `, true, "TOKEN=sensitive"),
	)

	It("replaces the owner reference of a deleted object recreated with the same name", func() {
		_, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Delete(ctx, infraEnv)).To(Succeed())
		recreated := newInfraEnvImage(infraEnv.Name, testNamespace, aiv1beta1.InfraEnvSpec{})
		recreated.UID = "recreated-uid"
		Expect(c.Create(ctx, recreated)).To(Succeed())

		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, recreated, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.generated).To(BeTrue())
		owners := getTestSecret().OwnerReferences
		Expect(owners).To(HaveLen(1))
		Expect(owners[0].UID).To(Equal(recreated.UID))
	})

	It("does not generate a keypair when generate is false", func() {
		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, infraEnv, secretName, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.missing).To(BeTrue())
		Expect(result.publicKey).To(BeEmpty())
		Expect(k8serrors.IsNotFound(c.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
	})

	It("returns the error and creates no Secret when reading the Secret fails", func() {
		failingClient := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					return k8serrors.NewInternalError(errors.New("server error"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})
		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), failingClient, failingClient, infraEnv, secretName, true)
		Expect(err).To(HaveOccurred())
		Expect(k8serrors.IsInternalError(err)).To(BeTrue())
		Expect(result).To(BeNil())
		Expect(k8serrors.IsNotFound(c.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
	})

	It("uses the Secret another object created at the same time", func() {
		otherInfraEnv := newOwner("other-infraenv")
		_, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), c, c, otherInfraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		otherKey := string(getTestSecret().Data[sshPublicKeySecretKey])

		// The Secret is not found until this call tries to create it, as if the other object
		// created it right after the lookup
		created := false
		racingClient := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && !created {
					return k8serrors.NewNotFound(corev1.Resource("secrets"), key.Name)
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				created = true
				return cl.Create(ctx, obj, opts...)
			},
		})
		result, err := getSSHKeyFromSecret(ctx, common.GetTestLog(), racingClient, racingClient, infraEnv, secretName, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.publicKey).To(Equal(otherKey))
		Expect(getTestSecret().OwnerReferences).To(HaveLen(2))
	})
})
