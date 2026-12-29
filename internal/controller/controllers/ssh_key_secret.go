package controllers

import (
	"context"
	"fmt"
	"strings"

	hiveext "github.com/openshift/assisted-service/api/hiveextension/v1beta1"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/internal/cluster/validations"
	"github.com/openshift/assisted-service/internal/gencrypto"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// sshPublicKeySecretKey is the Secret entry that holds the SSH public key, next to
// corev1.SSHAuthPrivateKey in Secrets of type corev1.SecretTypeSSHAuth
const sshPublicKeySecretKey = "ssh-publickey"

// sshKeySecretResult is what was found in the Secret named by an SSH key Secret reference
type sshKeySecretResult struct {
	// publicKey is empty when the Secret does not exist or has no valid SSH public key
	publicKey string
	// missing is true when the Secret does not exist and no keypair was generated
	missing bool
	// generated is true when the controller generated the Secret
	generated bool
	message   string
}

// getSSHKeyFromSecret returns the SSH public key in the Secret secretName in the namespace of owner.
// If the Secret does not exist and generate is true, a keypair is generated into a new Secret owned
// by owner. Every object that uses a generated Secret becomes one of its owners, so the Secret is
// deleted with the last of them. Secrets created by users get no owner reference.
func getSSHKeyFromSecret(ctx context.Context, log logrus.FieldLogger, c client.Client, r client.Reader,
	owner client.Object, secretName string, generate bool) (*sshKeySecretResult, error) {
	key := types.NamespacedName{Namespace: owner.GetNamespace(), Name: secretName}
	secret, err := getSecret(ctx, c, r, key)
	if k8serrors.IsNotFound(err) {
		if !generate {
			return &sshKeySecretResult{
				missing: true,
				message: fmt.Sprintf("Secret %s does not exist", secretName),
			}, nil
		}
		secret, err = createSSHKeySecret(ctx, log, c, owner, key)
		if k8serrors.IsAlreadyExists(err) {
			// Another object created the Secret at the same time, so use it
			secret, err = getSecret(ctx, c, r, key)
		}
	}
	if err != nil {
		return nil, err
	}

	if err = ensureSecretIsLabelled(ctx, c, secret, key); err != nil {
		return nil, err
	}

	generated := isGeneratedSSHKeySecret(secret)
	if generated {
		if err = ensureSSHKeySecretOwner(ctx, c, owner, secret); err != nil {
			return nil, err
		}
	}

	publicKey := strings.TrimSpace(string(secret.Data[sshPublicKeySecretKey]))
	if publicKey == "" {
		return &sshKeySecretResult{
			message: fmt.Sprintf("Secret %s has no SSH public key in %s", secretName, sshPublicKeySecretKey),
		}, nil
	}
	if err = validations.ValidateSSHPublicKey(publicKey); err != nil {
		// The validation error quotes the value, which must not leave the Secret
		return &sshKeySecretResult{
			message: fmt.Sprintf("Secret %s has an invalid SSH public key in %s", secretName, sshPublicKeySecretKey),
		}, nil
	}
	if generated {
		return &sshKeySecretResult{
			publicKey: publicKey,
			generated: true,
			message:   fmt.Sprintf("The SSH keypair was generated and stored in Secret %s", secretName),
		}, nil
	}
	return &sshKeySecretResult{
		publicKey: publicKey,
		message:   fmt.Sprintf("The SSH public key was read from Secret %s", secretName),
	}, nil
}

func createSSHKeySecret(ctx context.Context, log logrus.FieldLogger, c client.Client, owner client.Object, key types.NamespacedName) (*corev1.Secret, error) {
	publicKey, privateKey, err := gencrypto.SSHKeyPair()
	if err != nil {
		return nil, errors.Wrap(err, "failed to generate SSH keypair")
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      key.Name,
			Namespace: key.Namespace,
			Labels: map[string]string{
				WatchResourceLabel: WatchResourceValue,
				BackupLabel:        BackupLabelValue,
			},
		},
		Type: corev1.SecretTypeSSHAuth,
		Data: map[string][]byte{
			corev1.SSHAuthPrivateKey: []byte(privateKey),
			sshPublicKeySecretKey:    []byte(publicKey),
		},
	}
	if err = controllerutil.SetOwnerReference(owner, secret, c.Scheme()); err != nil {
		return nil, errors.Wrapf(err, "failed to set owner reference on Secret %s", key)
	}
	if err = c.Create(ctx, secret); err != nil {
		return nil, err
	}
	log.Infof("Generated an SSH keypair and stored it in Secret %s", key)
	return secret, nil
}

// isGeneratedSSHKeySecret returns whether the controller generated the Secret, which then has an
// owner reference to the InfraEnvs and AgentClusterInstalls that use it
func isGeneratedSSHKeySecret(secret *corev1.Secret) bool {
	for _, ref := range secret.OwnerReferences {
		if (ref.APIVersion == aiv1beta1.GroupVersion.String() && ref.Kind == "InfraEnv") ||
			(ref.APIVersion == hiveext.GroupVersion.String() && ref.Kind == "AgentClusterInstall") {
			return true
		}
	}
	return false
}

// ensureSSHKeySecretOwner compares UIDs, so a reference to a deleted object with the same name as
// owner is replaced and the Secret is not garbage collected
func ensureSSHKeySecretOwner(ctx context.Context, c client.Client, owner client.Object, secret *corev1.Secret) error {
	for _, ref := range secret.OwnerReferences {
		if ref.UID == owner.GetUID() {
			return nil
		}
	}
	if err := controllerutil.SetOwnerReference(owner, secret, c.Scheme()); err != nil {
		return err
	}
	return errors.Wrapf(c.Update(ctx, secret), "failed to add an owner reference to Secret %s/%s", secret.Namespace, secret.Name)
}
