package kubeapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	b64 "encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/alecthomas/units"
	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	"github.com/hashicorp/go-multierror"
	metal3_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/ginkgo/extensions/table"
	. "github.com/onsi/gomega"
	hiveext "github.com/openshift/assisted-service/api/hiveextension/v1beta1"
	"github.com/openshift/assisted-service/api/v1beta1"
	"github.com/openshift/assisted-service/client"
	"github.com/openshift/assisted-service/client/installer"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/controller/controllers"
	"github.com/openshift/assisted-service/internal/events"
	"github.com/openshift/assisted-service/internal/gencrypto"
	"github.com/openshift/assisted-service/internal/host/hostutil"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/auth"
	"github.com/openshift/assisted-service/subsystem/utils_test"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	agentv1 "github.com/openshift/hive/apis/hive/v1/agent"
	vspherev1 "github.com/openshift/hive/apis/hive/v1/vsphere"
	"github.com/sirupsen/logrus"
	"github.com/thoas/go-funk"
	"gorm.io/gorm"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	fakeIgnitionConfigOverride           = `{"ignition": {"version": "3.1.0"}, "storage": {"files": [{"path": "/tmp/example", "contents": {"source": "data:text/plain;base64,aGVscGltdHJhcHBlZGluYXN3YWdnZXJzcGVj"}}]}}`
	badIgnitionConfigOverride            = `bad ignition config`
	clusterDeploymentNamePrefix          = "test-cluster"
	clusterAgentClusterInstallNamePrefix = "test-agent-cluster-install"
	doneStateInfo                        = "Done"
	clusterInstallStateInfo              = "Cluster is installed"
)

const additionalTrustCertificate = `-----BEGIN CERTIFICATE-----
MIIFPjCCAyagAwIBAgIUV3ZmDsSwF6/E2CPhFChz3w14OLMwDQYJKoZIhvcNAQEL
BQAwFjEUMBIGA1UEAwwLZXhhbXBsZS5jb20wHhcNMjIxMTI3MjM0MjMwWhcNMzIx
MTI0MjM0MjMwWjAWMRQwEgYDVQQDDAtleGFtcGxlLmNvbTCCAiIwDQYJKoZIhvcN
AQEBBQADggIPADCCAgoCggIBALxURtV3Wd8NEFIplXSZpIdx5I0jFU8thmb2vZON
oNxr31OsHYqkA07RpGSmyn+hv03OI9g4AzuMGs48XoPxZGtWUr0wany1LDDW8t/J
PytYeZyXAJM0zl6/AlzSzYRPk22LykdzVBQosUeRP42a2xWEdDRkJqxxBHQ0eLiC
9g32w57YomhbgCR2OnUxzVmMuQmk987WG7u3/ssSBPEuIebOoX+6G3uLaw/Ka6zQ
XGzRgFq3mskPVfw3exQ46WZfgu6PtG5zxKmty75fNPPwdyw+lwm3u8pH5jpJYvOZ
RHbk7+nxWxLxe5r3FzaNeWskb24J9x53nQzwfcF0MtuRvMycO1i/3e5Y4TanEmmu
GbUOKlJxyaFQaVa2udWAxZ8w1W5u4aKrBprXEAXXDghXbxrgRry2zPO1vqZ/aLH8
YKnHLifjdsNMxrA3nsKAViY0erwYmTF+c551gxkW7vZCtJStzDcMVM16U76jato7
fNb64VUtviVCWeHvh7aTpxENPCh6T8eGh3K4HUESTNpBggs3TXhF1yEcS+aKVJ3z
6CZcke1ph/vpMt/684xx8tICp2KMWbwk3nIBaMw84hrVZyKFgpW/gZOE+ktV91zw
LF1oFn+2F8PwGSphBwhBE0uoyFRNmUXiPsHUyEh7kF7EU5gb1sxTzM5sWCNm6nIS
QRlXAgMBAAGjgYMwgYAwHQYDVR0OBBYEFHuAjvmIDJX76uWtnfirReeBU+f2MB8G
A1UdIwQYMBaAFHuAjvmIDJX76uWtnfirReeBU+f2MA8GA1UdEwEB/wQFMAMBAf8w
LQYDVR0RBCYwJIILZXhhbXBsZS5jb22CD3d3dy5leGFtcGxlLm5ldIcECgAAATAN
BgkqhkiG9w0BAQsFAAOCAgEACn2BTzH89jDBHAy1rREJY8nYhH8GQxsPQn3MZAjA
OiAQRSqqaduYdM+Q6X3V/A8n2vtS1vjs2msQwg6uNN/yNNgdo+Nobj74FmF+kwaf
hodvMJ7z+MyeuxONYL/rbolc8N031nPWim8HTQsS/hxiiwqMHzgz6hQou1OFPwTJ
QdhsfXgqbNRiMkF/UxLfIDEP8J5VAEzVJlyrGUrUOuaMU6TZ+tx1VbNQm3Xum5GW
UgtmE36wWp/M1VeNSsm3GOQRlyWFGmE0sgA95IxLRMgL1mpd8IS3iU6TVZLx0+sA
Bly38R1z8Vcwr1vOurQ8g76Epdet2ZkQNQBwvgeVvnCsoy4CQf2AvDzKgEeTdXMM
WdO6UnG2+PgJ6YQHyfCB34mjPqrJul/0YwWo/p+PxSHRKdJZJTKzZPi1sPuxA2iO
YiJIS94ZRlkPxrD4pYdGiXPigC+0motT6cYxQ8SKTVOs7aEax/xQngrcQPLNXTgn
LtoT4hLCJpP7PTLgL91Dvu/dUMR4SEUNojUBul67D5fIjD0sZvJFZGd78apl/gdf
PxkCHm4A07Zwl/x+89Ia73mk+y8O2u+CGh7oDrO565ADxKj6/UhxhVKmV9DG1ono
AjGUGkvXVVvurf5CwGxpwT/G5UXpSK+314eMVxz5s3yDb2J2J2rvIk6ROPxBK0ws
Sj8=
-----END CERTIFICATE-----`

const additionalTrustCertificate2 = `-----BEGIN CERTIFICATE-----
MIIFPjCCAyagAwIBAgIUBCE1YX2zJ0R/3NURq2XQaciEuVQwDQYJKoZIhvcNAQEL
BQAwFjEUMBIGA1UEAwwLZXhhbXBsZS5jb20wHhcNMjIxMTI3MjM0MjAyWhcNMzIx
MTI0MjM0MjAyWjAWMRQwEgYDVQQDDAtleGFtcGxlLmNvbTCCAiIwDQYJKoZIhvcN
AQEBBQADggIPADCCAgoCggIBAKY589W+Xifs9SfxofBI1r1/NKsMUVPvg3ZtDIPQ
EeNKf5OgtSOVFcoEmkS7ZWNTIu4Kd1WBf/rG+F5lm/aTTa3j720Q+fS+gsveGQPz
7taUpU/TjHHzoCqjjhaYMr4gIJ3jkpTXUWG5/vka/oNykSxkGCuZw1gyXHNujA8L
DJYY8VNUHPl5MmXGaT++6yEN4WdB2f7R/MmEaH6KnGo/LjhMeiVmDsIxHZ/xW9OR
izPklnUi78NfZJSxiknoV6CnQShNijLEq6nQowYQ1lQuNWs6sTM28I0BYWk+gDUz
NOWkVqSHFRMzGmpqYJs7JQiv0g33VN/92dwdP/kZc9sAYRqDaI6hplOZrD/OEsbG
lmN90x/o42wotJeBDN1hHlJ1JeRjR1Vk8XUfOmaTuOPzooKIM0h9K6Ah6u3lRQtE
n68yxn0sGD8yw6EydS5FD9zzvA6rgXBSsvpMFjk/N/FmnIzD4YinLEiflfub1O0M
9thEOX9IaOh00U2eGsRa/MOJcCZ5TUOgxVlv15ATUPHo1MW8QkmYOVx4BoM/Bw0J
0HibIU8VUw2AV1tupRdQma7Qg5gyjdx2doth78IG5+LkX95fSyz60Kf9l1xBQHNA
kVyzkXlx8jmdm53CeFvHVOrVrLuA2Dk+t21TNL1uFGgQ0iLxItCf1O6F6B78QqhI
YLOdAgMBAAGjgYMwgYAwHQYDVR0OBBYEFE6DFh3+wGzA8dOYBTL9Z0CyxLJ/MB8G
A1UdIwQYMBaAFE6DFh3+wGzA8dOYBTL9Z0CyxLJ/MA8GA1UdEwEB/wQFMAMBAf8w
LQYDVR0RBCYwJIILZXhhbXBsZS5jb22CD3d3dy5leGFtcGxlLm5ldIcECgAAATAN
BgkqhkiG9w0BAQsFAAOCAgEAoj+elkYHrek6DoqOvEFZZtRp6bPvof61/VJ3kP7x
HZXp5yVxvGOHt61YRziGLpsFbuiDczk0V61ZdozHUOtZ0sWB4VeyO1pAjfd/JwDI
CK6olfkSO78WFQfdG4lNoSM9dQJyEIEZ1sbvuUL3RHDBd9oEKue+vsstlM9ahdoq
fpTTFq4ENGCAIDvaqKIlpjKsAMrsTO47CKPVh2HUpugfVGKeBRsW1KAXFoC2INS5
7BY3h60jFFW6bz0v+FnzW96Mt2VNW+i/REX6fBaR4m/QfG81rA2EEmhxCGrany+N
6DUkwiJxcqBMH9jA2yVnF7BgwG2C3geBqXTTlvVQJD8GOktkvgLjlHcYqO1pI7B3
wP9F9ZF+w39jXwGMGBg8+/aQz1RjP2bOb18n7d0bc4/pbbkVAmE4sq4qMneFZAVE
uj9S2Jna3ut08ZP05Ych5vCGX4VJ8gNNgrJju2PJVBl8NNyDfHKeHfWSOR9uOMjT
vqK6iRD9xqu/oLJyrlAuOL8ZxRpeqjxF/g8NYYV/fvv8apaX58ua9qYAFQVGf590
mmjOozzn9VBqKenVmfwzen5v78CBSgS4Hd72Qp42rLCNgqI8gyQa2qZzaNjLP/wI
pBpFC21fkybGYPkislPQ3EI69ZGRafWDBjlFFTS3YkDM98tqTZD+JG4STY+ivHhK
gmY=
-----END CERTIFICATE-----`

var (
	clusterImageSetName = "openshift-v" + common.TestVersion().Version()

	imageSetNameArm   = "openshift-v" + common.TestVersion().ForArch("arm64").Version() + "-arm"
	imageSetNameMulti = "openshift-v" + common.TestVersion().ForArch("arm64").MultiVersion()

	imageSetsData = map[string]string{
		clusterImageSetName: common.TestVersion().ReleaseImageURL(),
		imageSetNameArm:     common.TestVersion().ForArch("arm64").ReleaseImageURL(),
		imageSetNameMulti:   common.TestVersion().ForArch("arm64").MultiReleaseImageURL(),
	}
)

func deployLocalObjectSecretIfNeeded(ctx context.Context, client k8sclient.Client) *corev1.LocalObjectReference {
	err := client.Get(
		ctx,
		types.NamespacedName{Namespace: Options.Namespace, Name: utils_test.PullSecretName},
		&corev1.Secret{},
	)
	if apierrors.IsNotFound(err) {
		data := map[string]string{corev1.DockerConfigJsonKey: pullSecret}
		deploySecret(ctx, kubeClient, utils_test.PullSecretName, data)
	} else {
		Expect(err).To(BeNil())
	}
	return &corev1.LocalObjectReference{
		Name: utils_test.PullSecretName,
	}
}

func deployOrUpdateConfigMap(ctx context.Context, client k8sclient.Client, name string, data map[string]string) *corev1.ConfigMap {
	c := &corev1.ConfigMap{}
	err := client.Get(
		ctx,
		types.NamespacedName{Namespace: Options.Namespace, Name: name},
		c,
	)
	if apierrors.IsNotFound(err) {
		c = &corev1.ConfigMap{
			TypeMeta: metav1.TypeMeta{
				Kind:       "ConfigMap",
				APIVersion: "v1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: Options.Namespace,
				Name:      name,
			},
			Data: data,
		}
		Expect(client.Create(ctx, c)).To(BeNil())
	} else {
		c.Data = data
		Expect(client.Update(ctx, c)).To(BeNil())
	}
	return c
}

func updateAgentClusterInstallCRD(ctx context.Context, client k8sclient.Client, installkey types.NamespacedName, spec *hiveext.AgentClusterInstallSpec) {
	Eventually(func() error {
		agent := getAgentClusterInstallCRD(ctx, client, installkey)
		agent.Spec = *spec
		return kubeClient.Update(ctx, agent)
	}, "30s", "1s").Should(BeNil())
}

func deployNamespace(ctx context.Context, client k8sclient.Client, nsName string) {
	err := client.Create(ctx, &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Namespace",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: nsName,
		},
	})
	Expect(err).To(BeNil())
}

func deleteNamespace(ctx context.Context, client k8sclient.Client, nsName string) {
	err := client.Delete(ctx, &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Namespace",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: nsName,
		},
	})
	Expect(err).To(BeNil())
}

func deployServiceAccount(ctx context.Context, client k8sclient.Client, namespace, name string) {
	err := client.Create(ctx, &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ServiceAccount",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
	})
	Expect(err).To(BeNil())
}

func deleteServiceAccount(ctx context.Context, client k8sclient.Client, namespace, name string) {
	err := client.Delete(ctx, &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ServiceAccount",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
	})
	Expect(err).To(BeNil())
}

func deployClusterRole(ctx context.Context, client k8sclient.Client, name string) {
	err := client.Create(ctx, &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			Kind: "ClusterRole",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	})
	Expect(err).To(BeNil())
}

func deleteClusterRole(ctx context.Context, client k8sclient.Client, name string) {
	err := client.Delete(ctx, &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			Kind: "ClusterRole",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	})
	Expect(err).To(BeNil())
}

func deployClusterRoleBinding(ctx context.Context, client k8sclient.Client, name string, roleRef rbacv1.RoleRef, subjects []rbacv1.Subject) {
	err := client.Create(ctx, &rbacv1.ClusterRoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind: "ClusterRoleBinding",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		RoleRef:  roleRef,
		Subjects: subjects,
	})
	Expect(err).To(BeNil())
}

func deleteClusterRoleBinding(ctx context.Context, client k8sclient.Client, name string, roleRef rbacv1.RoleRef, subjects []rbacv1.Subject) {
	err := client.Delete(ctx, &rbacv1.ClusterRoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind: "ClusterRoleBinding",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		RoleRef:  roleRef,
		Subjects: subjects,
	})
	Expect(err).To(BeNil())
}

func deploySecret(ctx context.Context, client k8sclient.Client, secretName string, secretData map[string]string) {
	err := client.Create(ctx, &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      secretName,
		},
		StringData: secretData,
	})
	Expect(err).To(BeNil())
}

func deleteSecret(ctx context.Context, client k8sclient.Client, secretName string) {
	err := client.Delete(ctx, &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      secretName,
		},
	})
	Expect(err).To(BeNil())
}

func updateSecret(ctx context.Context, client k8sclient.Client, secretName string, secretData map[string]string) {
	err := client.Update(ctx, &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      secretName,
		},
		StringData: secretData,
	})
	Expect(err).To(BeNil())
}

func deployAgentClusterInstallCRD(ctx context.Context, client k8sclient.Client, spec *hiveext.AgentClusterInstallSpec,
	clusterAgentClusterInstallName string) {
	err := client.Create(ctx, &hiveext.AgentClusterInstall{
		TypeMeta: metav1.TypeMeta{
			Kind:       "AgentClusterInstall",
			APIVersion: "hiveextension/v1beta1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      clusterAgentClusterInstallName,
		},
		Spec: *spec,
	})
	Expect(err).To(BeNil())
}

func deployClusterDeploymentCRD(ctx context.Context, client k8sclient.Client, spec *hivev1.ClusterDeploymentSpec) {
	utils_test.GinkgoLogger(fmt.Sprintf("test '%s' creating cluster deployment '%s'", GinkgoT().Name(), spec.ClusterName))
	err := client.Create(ctx, &hivev1.ClusterDeployment{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterDeployment",
			APIVersion: getAPIVersion(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      spec.ClusterName,
		},
		Spec: *spec,
	})
	Expect(err).To(BeNil())
}

func deployBMHCRD(ctx context.Context, client k8sclient.Client, id string, spec *metal3_v1alpha1.BareMetalHostSpec) {
	bmh := metal3_v1alpha1.BareMetalHost{
		TypeMeta: metav1.TypeMeta{
			Kind:       "BareMetalHost",
			APIVersion: "metal3.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      createBMHCRDNameFromID(id),
		},
		Spec: *spec,
		Status: metal3_v1alpha1.BareMetalHostStatus{
			Provisioning: metal3_v1alpha1.ProvisionStatus{State: metal3_v1alpha1.StateReady},
		},
	}

	err := client.Create(ctx, &bmh)
	Expect(err).To(BeNil())

	bmhKey := types.NamespacedName{
		Namespace: bmh.ObjectMeta.Namespace,
		Name:      bmh.ObjectMeta.Name,
	}
	Eventually(func() error {
		bmh = *getBmhCRD(ctx, client, bmhKey)
		bmh.Status.Provisioning.State = metal3_v1alpha1.StateReady
		bmh.Status.HardwareProfile = "empty"
		return client.Status().Update(ctx, &bmh)
	}, "30s", "10s").Should(BeNil())
}

func deployPPICRD(ctx context.Context, client k8sclient.Client, name string, spec *metal3_v1alpha1.PreprovisioningImageSpec) {
	ppi := metal3_v1alpha1.PreprovisioningImage{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PreprovisioningImage",
			APIVersion: "metal3.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      name,
		},
		Spec:   *spec,
		Status: metal3_v1alpha1.PreprovisioningImageStatus{},
	}

	err := client.Create(ctx, &ppi)
	Expect(err).To(BeNil())
}

func addAnnotationToAgentClusterInstall(ctx context.Context, client k8sclient.Client, key types.NamespacedName, annotationKey string, annotationValue string) {
	Eventually(func() error {
		agentClusterInstallCRD := getAgentClusterInstallCRD(ctx, client, key)
		agentClusterInstallCRD.SetAnnotations(map[string]string{annotationKey: annotationValue})
		return kubeClient.Update(ctx, agentClusterInstallCRD)
	}, "30s", "10s").Should(BeNil())
}

func deployClusterImageSetCRD(ctx context.Context, client k8sclient.Client, imageSetRef *hivev1.ClusterImageSetReference) {
	err := client.Create(ctx, &hivev1.ClusterImageSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterImageSet",
			APIVersion: getAPIVersion(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      imageSetRef.Name,
		},
		Spec: hivev1.ClusterImageSetSpec{
			ReleaseImage: imageSetsData[imageSetRef.Name],
		},
	})
	Expect(err).To(BeNil())
}

func deployInfraEnvCRD(ctx context.Context, client k8sclient.Client, name string, spec *v1beta1.InfraEnvSpec) {
	err := client.Create(ctx, &v1beta1.InfraEnv{
		TypeMeta: metav1.TypeMeta{
			Kind:       "InfraEnv",
			APIVersion: getAPIVersion(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      name,
		},
		Spec: *spec,
	})

	Expect(err).To(BeNil())
}

func deployNMStateConfigCRD(ctx context.Context, client k8sclient.Client, name string, NMStateLabelName string, NMStateLabelValue string, spec *v1beta1.NMStateConfigSpec) {
	err := client.Create(ctx, &v1beta1.NMStateConfig{
		TypeMeta: metav1.TypeMeta{
			Kind:       "NMStateConfig",
			APIVersion: getAPIVersion(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      name,
			Labels:    map[string]string{NMStateLabelName: NMStateLabelValue},
		},
		Spec: *spec,
	})
	Expect(err).To(BeNil())
}

func deployAgentCRD(ctx context.Context, client k8sclient.Client,
	name string, spec *v1beta1.AgentSpec,
	infraNsName types.NamespacedName, agentState string) {
	err := client.Create(ctx, &v1beta1.Agent{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Agent",
			APIVersion: getAPIVersion(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      name,
			Labels: map[string]string{
				controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name,
			},
			Annotations: map[string]string{
				controllers.AgentStateAnnotation: agentState,
				controllers.AgentRoleAnnotation:  string(spec.Role),
			},
		},
		Spec: *spec,
	})
	Expect(err).To(BeNil())
}

func getAPIVersion() string {
	return fmt.Sprintf("%s/%s", v1beta1.GroupVersion.Group, v1beta1.GroupVersion.Version)
}

func getClusterFromDB(
	ctx context.Context, client k8sclient.Client, db *gorm.DB, key types.NamespacedName, timeout int) *common.Cluster {

	var err error
	cluster := &common.Cluster{}
	start := time.Now()
	for time.Duration(timeout)*time.Second > time.Since(start) {
		cluster, err = common.GetClusterFromDBWhere(db, common.UseEagerLoading, common.SkipDeletedRecords, "kube_key_name = ? and kube_key_namespace = ?", key.Name, key.Namespace)
		if err == nil {
			return cluster
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			Expect(err).To(BeNil())
		}
		getClusterDeploymentCRD(ctx, client, key)
		time.Sleep(time.Second)
	}
	Expect(err).To(BeNil())
	return cluster
}

func getInfraEnvFromDBByKubeKey(ctx context.Context, db *gorm.DB, key types.NamespacedName, timeout int) *common.InfraEnv {
	var err error
	infraEnv := &common.InfraEnv{}
	start := time.Now()
	for time.Duration(timeout)*time.Second > time.Since(start) {
		infraEnv, err = common.GetInfraEnvFromDBWhere(db, "name = ? and kube_key_namespace = ?", key.Name, key.Namespace)
		if err == nil {
			return infraEnv
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			Expect(err).To(BeNil())
		}
		time.Sleep(time.Second)
	}
	Expect(err).To(BeNil())
	return infraEnv
}

func GetHostByKubeKey(ctx context.Context, db *gorm.DB, key types.NamespacedName, timeout int) *common.Host {
	var err error
	host := &common.Host{}
	start := time.Now()
	for time.Duration(timeout)*time.Second > time.Since(start) {
		host, err = common.GetHostFromDBWhere(db, "id = ? and kube_key_namespace = ?", key.Name, key.Namespace)
		if err == nil {
			return host
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			Expect(err).To(BeNil())
		}
		time.Sleep(time.Second)
	}
	Expect(err).To(BeNil())
	return host
}

func getClusterDeploymentAgents(ctx context.Context, client k8sclient.Client, clusterDeployment types.NamespacedName) *v1beta1.AgentList {
	agents := &v1beta1.AgentList{}
	clusterAgents := &v1beta1.AgentList{}
	err := client.List(ctx, agents)
	Expect(err).To(BeNil())
	clusterAgents.TypeMeta = agents.TypeMeta
	clusterAgents.ListMeta = agents.ListMeta
	for _, agent := range agents.Items {
		if agent.Spec.ClusterDeploymentName != nil &&
			agent.Spec.ClusterDeploymentName.Name == clusterDeployment.Name &&
			agent.Spec.ClusterDeploymentName.Namespace == clusterDeployment.Namespace {
			clusterAgents.Items = append(clusterAgents.Items, agent)
		}
	}
	return clusterAgents
}

func getClusterDeploymentCRD(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *hivev1.ClusterDeployment {
	cluster := &hivev1.ClusterDeployment{}
	err := client.Get(ctx, key, cluster)
	Expect(err).To(BeNil())
	return cluster
}

func getAgentClusterInstallCRD(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *hiveext.AgentClusterInstall {
	cluster := &hiveext.AgentClusterInstall{}
	err := client.Get(ctx, key, cluster)
	Expect(err).To(BeNil())
	return cluster
}

func getInfraEnvCRD(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *v1beta1.InfraEnv {
	infraEnv := &v1beta1.InfraEnv{}
	err := client.Get(ctx, key, infraEnv)
	Expect(err).To(BeNil())
	return infraEnv
}

func getAgentCRD(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *v1beta1.Agent {
	agent := &v1beta1.Agent{}
	err := client.Get(ctx, key, agent)
	Expect(err).To(BeNil())
	return agent
}

func getClusterImageSetCRD(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *hivev1.ClusterImageSet {
	clusterImageSet := &hivev1.ClusterImageSet{}
	err := client.Get(ctx, key, clusterImageSet)
	Expect(err).To(BeNil())
	return clusterImageSet
}

func getBmhCRD(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *metal3_v1alpha1.BareMetalHost {
	bmh := &metal3_v1alpha1.BareMetalHost{}
	err := client.Get(ctx, key, bmh)
	Expect(err).To(BeNil())
	return bmh
}

func getPPICRD(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *metal3_v1alpha1.PreprovisioningImage {
	ppi := &metal3_v1alpha1.PreprovisioningImage{}
	err := client.Get(ctx, key, ppi)
	Expect(err).To(BeNil())
	return ppi
}

func getSecret(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *corev1.Secret {
	secret := &corev1.Secret{}
	err := client.Get(ctx, key, secret)
	Expect(err).To(BeNil())
	return secret
}

func getNMStateConfig(ctx context.Context, client k8sclient.Client, key types.NamespacedName) *v1beta1.NMStateConfig {
	nmstateConfig := &v1beta1.NMStateConfig{}
	err := client.Get(ctx, key, nmstateConfig)
	Expect(err).To(BeNil())
	return nmstateConfig
}

// configureLoclAgentClient reassigns the global agentBMClient variable to a client instance using local token auth
func configureLocalAgentClient(infraEnvID string) {
	if Options.AuthType != auth.TypeLocal {
		Fail(fmt.Sprintf("Agent client shouldn't be configured for local auth when auth type is %s", Options.AuthType))
	}

	key := types.NamespacedName{
		Namespace: Options.Namespace,
		Name:      "assisted-installer-local-auth-key",
	}
	secret := getSecret(context.Background(), kubeClient, key)
	privKeyPEM := secret.Data["ec-private-key.pem"]
	tok, err := gencrypto.LocalJWTForKey(infraEnvID, string(privKeyPEM), gencrypto.InfraEnvKey)
	Expect(err).To(BeNil())

	utils_test.TestContext.AgentBMClient = client.New(clientcfg(auth.AgentAuthHeaderWriter(tok)))
}

func checkAgentCondition(ctx context.Context, hostId string, conditionType conditionsv1.ConditionType, reason string) {
	hostkey := types.NamespacedName{
		Namespace: Options.Namespace,
		Name:      hostId,
	}
	Eventually(func() string {
		condition := conditionsv1.FindStatusCondition(getAgentCRD(ctx, kubeClient, hostkey).Status.Conditions, conditionType)
		if condition != nil {
			return condition.Reason
		}
		return ""
	}, "3m", "20s").Should(Equal(reason))
}

func registerIPv6MasterNode(ctx context.Context, infraEnvID strfmt.UUID, name, ip string) *models.Host {
	host := &utils_test.TestContext.RegisterHost(infraEnvID).Host
	utils_test.ValidHwInfoV6.Interfaces[0].IPV6Addresses = []string{ip}
	utils_test.TestContext.GenerateEssentialHostStepsWithInventory(ctx, host, name, utils_test.ValidHwInfoV6)
	utils_test.TestContext.GenerateEssentialPrepareForInstallationSteps(ctx, host)
	//update role as master
	hostkey := types.NamespacedName{
		Namespace: Options.Namespace,
		Name:      host.ID.String(),
	}
	Eventually(func() error {
		agent := getAgentCRD(ctx, kubeClient, hostkey)
		agent.Spec.Role = models.HostRoleMaster
		return kubeClient.Update(ctx, agent)
	}, "120s", "30s").Should(BeNil())
	return host
}

func checkPlatformStatus(ctx context.Context, key types.NamespacedName, specPlatform, platform hiveext.PlatformType, umn *bool) {
	aci := getAgentClusterInstallCRD(ctx, kubeClient, key)
	ExpectWithOffset(1, aci.Spec.PlatformType).To(Equal(specPlatform))
	ExpectWithOffset(1, aci.Status.PlatformType).To(Equal(platform))
	ExpectWithOffset(1, aci.Status.UserManagedNetworking).To(Equal(umn))
}

func checkAgentClusterInstallCondition(ctx context.Context, key types.NamespacedName, conditionType hivev1.ClusterInstallConditionType, reason string) {
	Eventually(func() string {
		condition := controllers.FindStatusCondition(getAgentClusterInstallCRD(ctx, kubeClient, key).Status.Conditions, conditionType)
		if condition != nil {
			return condition.Reason
		}
		return ""
	}, "2m", "2s").Should(Equal(reason))
}

func checkAgentClusterInstallConditionConsistency(ctx context.Context, key types.NamespacedName, conditionType hivev1.ClusterInstallConditionType, reason string) {
	Consistently(func() string {
		condition := controllers.FindStatusCondition(getAgentClusterInstallCRD(ctx, kubeClient, key).Status.Conditions, conditionType)
		if condition != nil {
			return condition.Reason
		}
		return ""
	}, "15s", "5s").Should(Equal(reason))
}

func checkInfraEnvCondition(ctx context.Context, key types.NamespacedName, conditionType conditionsv1.ConditionType, message string) {
	Eventually(func() string {
		condition := conditionsv1.FindStatusCondition(getInfraEnvCRD(ctx, kubeClient, key).Status.Conditions, conditionType)
		if condition != nil {
			return condition.Message
		}
		return ""
	}, "2m", "1s").Should(ContainSubstring(message))
}

func getDefaultClusterDeploymentSpec(secretRef *corev1.LocalObjectReference) *hivev1.ClusterDeploymentSpec {
	return &hivev1.ClusterDeploymentSpec{
		ClusterName: clusterDeploymentNamePrefix + randomNameSuffix(),
		BaseDomain:  "hive.example.com",
		Platform: hivev1.Platform{
			AgentBareMetal: &agentv1.BareMetalPlatform{},
		},
		PullSecretRef: secretRef,
		ClusterInstallRef: &hivev1.ClusterInstallLocalReference{
			Group:   hiveext.Group,
			Version: hiveext.Version,
			Kind:    "AgentClusterInstall",
			Name:    clusterAgentClusterInstallNamePrefix + randomNameSuffix(),
		},
	}
}

func getDefaultAgentClusterInstallSpec(clusterDeploymentName string) *hiveext.AgentClusterInstallSpec {
	return &hiveext.AgentClusterInstallSpec{
		Networking: hiveext.Networking{
			MachineNetwork: []hiveext.MachineNetworkEntry{},
			ClusterNetwork: []hiveext.ClusterNetworkEntry{{
				CIDR:       "10.128.0.0/14",
				HostPrefix: 23,
			}},
			ServiceNetwork: []string{"172.30.0.0/16"},
			NetworkType:    models.ClusterNetworkTypeOVNKubernetes,
		},
		SSHPublicKey: utils_test.SshPublicKey,
		ImageSetRef:  &hivev1.ClusterImageSetReference{Name: clusterImageSetName},
		ProvisionRequirements: hiveext.ProvisionRequirements{
			ControlPlaneAgents: 3,
			WorkerAgents:       0,
		},
		APIVIP:               "1.2.3.8",
		IngressVIP:           "1.2.3.9",
		ClusterDeploymentRef: corev1.LocalObjectReference{Name: clusterDeploymentName},
	}
}

func getDefaultNonePlatformAgentClusterInstallSpec(clusterDeploymentName string) *hiveext.AgentClusterInstallSpec {
	return &hiveext.AgentClusterInstallSpec{
		Networking: hiveext.Networking{
			MachineNetwork: []hiveext.MachineNetworkEntry{},
			ClusterNetwork: []hiveext.ClusterNetworkEntry{{
				CIDR:       "10.128.0.0/14",
				HostPrefix: 23,
			}},
			ServiceNetwork:        []string{"172.30.0.0/16"},
			NetworkType:           models.ClusterNetworkTypeOVNKubernetes,
			UserManagedNetworking: swag.Bool(true),
		},
		SSHPublicKey: utils_test.SshPublicKey,
		ImageSetRef:  &hivev1.ClusterImageSetReference{Name: clusterImageSetName},
		ProvisionRequirements: hiveext.ProvisionRequirements{
			ControlPlaneAgents: 3,
			WorkerAgents:       0,
		},
		ClusterDeploymentRef: corev1.LocalObjectReference{Name: clusterDeploymentName},
	}
}

func getDefaultExternalPlatformAgentClusterInstallSpec(clusterDeploymentName string) *hiveext.AgentClusterInstallSpec {
	return &hiveext.AgentClusterInstallSpec{
		Networking: hiveext.Networking{
			MachineNetwork: []hiveext.MachineNetworkEntry{},
			ClusterNetwork: []hiveext.ClusterNetworkEntry{{
				CIDR:       "10.128.0.0/14",
				HostPrefix: 23,
			}},
			ServiceNetwork:        []string{"172.30.0.0/16"},
			NetworkType:           models.ClusterNetworkTypeOVNKubernetes,
			UserManagedNetworking: swag.Bool(true),
		},
		PlatformType: hiveext.ExternalPlatformType,
		ExternalPlatformSpec: &hiveext.ExternalPlatformSpec{
			PlatformName:           "oci",
			CloudControllerManager: "External",
		},
		SSHPublicKey: utils_test.SshPublicKey,
		ImageSetRef:  &hivev1.ClusterImageSetReference{Name: clusterImageSetName},
		ProvisionRequirements: hiveext.ProvisionRequirements{
			ControlPlaneAgents: 3,
			WorkerAgents:       0,
		},
		ClusterDeploymentRef: corev1.LocalObjectReference{Name: clusterDeploymentName},
	}
}

func getDefaultSNOAgentClusterInstallSpec(clusterDeploymentName string) *hiveext.AgentClusterInstallSpec {
	return &hiveext.AgentClusterInstallSpec{
		Networking: hiveext.Networking{
			MachineNetwork: []hiveext.MachineNetworkEntry{{CIDR: "1.2.3.0/24"}},
			ClusterNetwork: []hiveext.ClusterNetworkEntry{{
				CIDR:       "10.128.0.0/14",
				HostPrefix: 23,
			}},
			ServiceNetwork: []string{"172.30.0.0/16"},
			NetworkType:    models.ClusterNetworkTypeOVNKubernetes,
		},
		SSHPublicKey: utils_test.SshPublicKey,
		ImageSetRef:  &hivev1.ClusterImageSetReference{Name: clusterImageSetName},
		ProvisionRequirements: hiveext.ProvisionRequirements{
			ControlPlaneAgents: 1,
			WorkerAgents:       0,
		},
		ClusterDeploymentRef: corev1.LocalObjectReference{Name: clusterDeploymentName},
	}
}

func getDefaultAgentClusterIPv6InstallSpec(clusterDeploymentName string) *hiveext.AgentClusterInstallSpec {
	return &hiveext.AgentClusterInstallSpec{
		Networking: hiveext.Networking{
			MachineNetwork: []hiveext.MachineNetworkEntry{{
				CIDR: "1001:db8::/120",
			}},
			ClusterNetwork: []hiveext.ClusterNetworkEntry{{
				CIDR:       "2002:db8::/53",
				HostPrefix: 64,
			}},
			ServiceNetwork: []string{"2003:db8::/112"},
			NetworkType:    models.ClusterNetworkTypeOVNKubernetes,
		},
		SSHPublicKey: utils_test.SshPublicKey,
		ImageSetRef:  &hivev1.ClusterImageSetReference{Name: clusterImageSetName},
		ProvisionRequirements: hiveext.ProvisionRequirements{
			ControlPlaneAgents: 3,
			WorkerAgents:       0,
		},
		APIVIP:               "1001:db8::64",
		IngressVIP:           "1001:db8::65",
		ClusterDeploymentRef: corev1.LocalObjectReference{Name: clusterDeploymentName},
	}
}

func getDefaultInfraEnvSpec(secretRef *corev1.LocalObjectReference,
	clusterDeployment *hivev1.ClusterDeploymentSpec) *v1beta1.InfraEnvSpec {
	return &v1beta1.InfraEnvSpec{
		ClusterRef: &v1beta1.ClusterReference{
			Name:      clusterDeployment.ClusterName,
			Namespace: Options.Namespace,
		},
		PullSecretRef:    secretRef,
		SSHAuthorizedKey: utils_test.SshPublicKey,
	}
}

func getDefaultNMStateConfigSpec(nicPrimary, nicSecondary, macPrimary, macSecondary, networkYaml string) *v1beta1.NMStateConfigSpec {
	return &v1beta1.NMStateConfigSpec{
		Interfaces: []*v1beta1.Interface{
			{MacAddress: macPrimary, Name: nicPrimary},
			{MacAddress: macSecondary, Name: nicSecondary},
		},
		NetConfig: v1beta1.NetConfig{Raw: []byte(networkYaml)},
	}
}

func getDefaultAgentSpec(clusterDeployment *hivev1.ClusterDeploymentSpec,
	role models.HostRole) *v1beta1.AgentSpec {
	return &v1beta1.AgentSpec{
		ClusterDeploymentName: &v1beta1.ClusterReference{
			Name:      clusterDeployment.ClusterName,
			Namespace: Options.Namespace,
		},
		Approved: true,
		Role:     role,
	}
}

func getAgentMac(ctx context.Context, client k8sclient.Client, key types.NamespacedName) string {
	mac := ""
	Eventually(func() bool {
		agent := getAgentCRD(ctx, client, key)
		for _, agentInterface := range agent.Status.Inventory.Interfaces {
			if agentInterface.MacAddress != "" {
				mac = agentInterface.MacAddress
				return true
			}
		}
		return false
	}, "60s", "10s").Should(BeTrue())

	return mac
}

func randomNameSuffix() string {
	return fmt.Sprintf("-%s", strings.Split(uuid.New().String(), "-")[0])
}

func printCRs(ctx context.Context, client k8sclient.Client) {
	if GinkgoT().Failed() {
		var (
			multiErr                 *multierror.Error
			aciList                  hiveext.AgentClusterInstallList
			agentList                v1beta1.AgentList
			infraEnvList             v1beta1.InfraEnvList
			bareMetalHostList        metal3_v1alpha1.BareMetalHostList
			nmStateConfigList        v1beta1.NMStateConfigList
			classificationList       v1beta1.AgentClassificationList
			clusterImageSetList      hivev1.ClusterImageSetList
			clusterDeploymentList    hivev1.ClusterDeploymentList
			PreprovisioningImageList metal3_v1alpha1.PreprovisioningImageList
		)

		multiErr = multierror.Append(multiErr, client.List(ctx, &agentList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("Agent", agentList))

		multiErr = multierror.Append(multiErr, client.List(ctx, &aciList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("AgentClusterInstall", aciList))

		multiErr = multierror.Append(multiErr, client.List(ctx, &clusterDeploymentList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("ClusterDeployment", clusterDeploymentList))

		multiErr = multierror.Append(multiErr, client.List(ctx, &clusterImageSetList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("ClusterImageSet", clusterImageSetList))

		multiErr = multierror.Append(multiErr, client.List(ctx, &infraEnvList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("InfraEnv", infraEnvList))

		multiErr = multierror.Append(multiErr, client.List(ctx, &nmStateConfigList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("NMStateConfig", nmStateConfigList))

		multiErr = multierror.Append(multiErr, client.List(ctx, &classificationList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("AgentClassification", classificationList))

		multiErr = multierror.Append(multiErr, client.List(ctx, &bareMetalHostList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("BareMetalHost", bareMetalHostList))

		multiErr = multierror.Append(multiErr, client.List(ctx, &PreprovisioningImageList, k8sclient.InNamespace(Options.Namespace)))
		multiErr = multierror.Append(multiErr, utils_test.GinkgoResourceLogger("PreprovisioningImage", PreprovisioningImageList))

		Expect(multiErr.ErrorOrNil()).To(BeNil())
	}
}

func cleanUpCRs(ctx context.Context, client k8sclient.Client) {
	Eventually(func() error {
		return client.DeleteAllOf(ctx, &hivev1.ClusterDeployment{}, k8sclient.InNamespace(Options.Namespace)) // Should also delete all agents
	}, "1m", "2s").Should(BeNil())
	Eventually(func() error {
		return client.DeleteAllOf(ctx, &hivev1.ClusterImageSet{}, k8sclient.InNamespace(Options.Namespace))
	}, "1m", "2s").Should(BeNil())
	Eventually(func() error {
		return client.DeleteAllOf(ctx, &v1beta1.InfraEnv{}, k8sclient.InNamespace(Options.Namespace))
	}, "1m", "2s").Should(BeNil())
	Eventually(func() error {
		return client.DeleteAllOf(ctx, &v1beta1.NMStateConfig{}, k8sclient.InNamespace(Options.Namespace))
	}, "1m", "2s").Should(BeNil())
	Eventually(func() error {
		return client.DeleteAllOf(ctx, &v1beta1.AgentClassification{}, k8sclient.InNamespace(Options.Namespace))
	}, "1m", "2s").Should(BeNil())
	Eventually(func() error {
		return client.DeleteAllOf(ctx, &v1beta1.Agent{}, k8sclient.InNamespace(Options.Namespace))
	}, "1m", "2s").Should(BeNil())
	Eventually(func() error {
		return client.DeleteAllOf(ctx, &metal3_v1alpha1.PreprovisioningImage{}, k8sclient.InNamespace(Options.Namespace))
	}, "1m", "2s").Should(BeNil())
	Eventually(func() error {
		return client.DeleteAllOf(ctx, &metal3_v1alpha1.BareMetalHost{}, k8sclient.InNamespace(Options.Namespace))
	}, "1m", "2s").Should(BeNil())
	Eventually(func() error {
		var err error
		bareMetalHostList := &metal3_v1alpha1.BareMetalHostList{}
		err = client.List(ctx, bareMetalHostList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		// Remove finalizers to avoid stuck BMHs
		funk.ForEach(bareMetalHostList.Items, func(bmh metal3_v1alpha1.BareMetalHost) {
			patch := k8sclient.MergeFrom(bmh.DeepCopy())
			bmh.ObjectMeta.Finalizers = nil
			err = client.Patch(ctx, &bmh, patch)
		})
		return err
	}, "1m", "2s").Should(BeNil())

	// Check if tests pull secret exists and needs to be deleted
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: Options.Namespace,
			Name:      utils_test.PullSecretName,
		},
		Type: corev1.SecretTypeDockerConfigJson,
	}

	psKey := types.NamespacedName{
		Namespace: Options.Namespace,
		Name:      utils_test.PullSecretName,
	}

	err := kubeClient.Get(ctx, psKey, &corev1.Secret{})
	if !apierrors.IsNotFound(err) {
		Eventually(func() error {
			return client.Delete(ctx, secret)
		}, "1m", "2s").Should(BeNil())
	}
}

func extractKernelArgs(internalInfraEnv *common.InfraEnv) (ret []v1beta1.KernelArgument) {
	ret = make([]v1beta1.KernelArgument, 0)
	if internalInfraEnv.KernelArguments == nil {
		return
	}
	var args models.KernelArguments
	Expect(json.Unmarshal([]byte(swag.StringValue(internalInfraEnv.KernelArguments)), &args)).ToNot(HaveOccurred())
	for _, arg := range args {
		ret = append(ret, v1beta1.KernelArgument{
			Operation: arg.Operation,
			Value:     arg.Value,
		})
	}
	return
}

func verifyCleanUP(ctx context.Context, client k8sclient.Client) {
	By("Verify ClusterDeployment Cleanup")
	Eventually(func() int {
		clusterDeploymentList := &hivev1.ClusterDeploymentList{}
		err := client.List(ctx, clusterDeploymentList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		return len(clusterDeploymentList.Items)
	}, "1m", "20s").Should(Equal(0))

	By("Verify AgentClusterInstall Cleanup")
	Eventually(func() int {
		aciList := &hiveext.AgentClusterInstallList{}
		err := client.List(ctx, aciList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		return len(aciList.Items)
	}, "1m", "20s").Should(Equal(0))

	By("Verify ClusterImageSet Cleanup")
	Eventually(func() int {
		clusterImageSetList := &hivev1.ClusterImageSetList{}
		err := client.List(ctx, clusterImageSetList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		return len(clusterImageSetList.Items)
	}, "2m", "2s").Should(Equal(0))

	By("Verify InfraEnv Cleanup")
	Eventually(func() int {
		infraEnvList := &v1beta1.InfraEnvList{}
		err := client.List(ctx, infraEnvList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		return len(infraEnvList.Items)
	}, "2m", "2s").Should(Equal(0))

	By("Verify NMStateConfig Cleanup")
	Eventually(func() int {
		nmStateConfigList := &v1beta1.NMStateConfigList{}
		err := client.List(ctx, nmStateConfigList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		return len(nmStateConfigList.Items)
	}, "2m", "10s").Should(Equal(0))

	By("Verify Agent Cleanup")
	Eventually(func() int {
		agentList := &v1beta1.AgentList{}
		err := client.List(ctx, agentList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		return len(agentList.Items)
	}, "2m", "2s").Should(Equal(0))

	By("Verify AgentClassification Cleanup")
	Eventually(func() int {
		classificationList := &v1beta1.AgentClassificationList{}
		err := client.List(ctx, classificationList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		return len(classificationList.Items)
	}, "2m", "2s").Should(Equal(0))

	By("Verify BareMetalHost Cleanup")
	Eventually(func() int {
		bareMetalHostList := &metal3_v1alpha1.BareMetalHostList{}
		err := client.List(ctx, bareMetalHostList, k8sclient.InNamespace(Options.Namespace))
		Expect(err).To(BeNil())
		return len(bareMetalHostList.Items)
	}, "2m", "2s").Should(Equal(0))
}

func generateTestCertificate() (string, error) {
	// Generate a test certificate
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(2019),
		Subject: pkix.Name{
			Organization:  []string{"Company, INC."},
			Country:       []string{"US"},
			Province:      []string{""},
			Locality:      []string{"San Francisco"},
			StreetAddress: []string{"Golden Gate Bridge"},
			PostalCode:    []string{"94016"},
		},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		SubjectKeyId: []byte{1, 2, 3, 4, 6},
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	certPrivKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		return "", err
	}
	certBytes, err := x509.CreateCertificate(rand.Reader, cert, cert, &certPrivKey.PublicKey, certPrivKey)
	if err != nil {
		return "", err
	}
	certPEM := new(bytes.Buffer)
	if err := pem.Encode(certPEM, &pem.Block{
		Type:  "CERTIFICATE",
		Bytes: certBytes,
	}); err != nil {
		return "", err
	}

	// Encode certificate
	return certPEM.String(), nil
}

func createBMHCRDNameFromID(id string) string {
	return fmt.Sprintf("bare-metal-host-%s", id)
}

const waitForReconcileTimeout = 30

var _ = Describe("cluster installation", func() {
	if !Options.EnableKubeAPI {
		return
	}

	var (
		ctx                     context.Context
		clusterDeploymentSpec   *hivev1.ClusterDeploymentSpec
		infraEnvSpec            *v1beta1.InfraEnvSpec
		infraNsName             types.NamespacedName
		aciSpec                 *hiveext.AgentClusterInstallSpec
		aciSpecNonePlatform     *hiveext.AgentClusterInstallSpec
		aciSpecExternalPlatform *hiveext.AgentClusterInstallSpec
		aciSNOSpec              *hiveext.AgentClusterInstallSpec
		aciV6Spec               *hiveext.AgentClusterInstallSpec
		secretRef               *corev1.LocalObjectReference
		db                      *gorm.DB
	)

	BeforeEach(func() {
		ctx = context.Background()
		secretRef = deployLocalObjectSecretIfNeeded(ctx, kubeClient)
		clusterDeploymentSpec = getDefaultClusterDeploymentSpec(secretRef)
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpecNonePlatform = getDefaultNonePlatformAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpecExternalPlatform = getDefaultExternalPlatformAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSNOSpec = getDefaultSNOAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciV6Spec = getDefaultAgentClusterIPv6InstallSpec(clusterDeploymentSpec.ClusterName)
		deployClusterImageSetCRD(ctx, kubeClient, aciSpec.ImageSetRef)

		infraNsName = types.NamespacedName{
			Name:      "infraenv" + randomNameSuffix(),
			Namespace: Options.Namespace,
		}
		infraEnvSpec = getDefaultInfraEnvSpec(secretRef, clusterDeploymentSpec)
		db = utils_test.TestContext.GetDB()
	})

	Context("Cluster mirror registry", func() {
		const (
			providedMirrorRegistryCMName = "user-provided-config-map"
			mirrorRegistryCertificate    = "    -----BEGIN CERTIFICATE-----\n    certificate contents\n    -----END CERTIFICATE------"
			sourceRegistry               = "quay.io"
			mirrorRegistry               = "example-user-registry.com"
			registryConfKey              = "registries.conf"
			registryCertKey              = "ca-bundle.crt"
		)

		newUserProvidedRegistryCM := func(registry, certificate string) *corev1.ConfigMap {
			data := map[string]string{}
			if registry != "" {
				data[registryConfKey] = registry
			}
			if certificate != "" {
				data[registryCertKey] = certificate
			}

			return &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      providedMirrorRegistryCMName,
					Namespace: Options.Namespace,
				},
				Data: data,
			}
		}

		createUserMirrorRegistryConfigmap := func(client k8sclient.Client, registryToml string, certificate string) {
			registryCM := newUserProvidedRegistryCM(registryToml, certificate)
			Expect(client.Create(ctx, registryCM)).ShouldNot(HaveOccurred())
		}

		getSecureRegistryToml := func() string {
			return fmt.Sprintf(`
[[registry]]
location = "%s"
[[registry.mirror]]
location = "%s"
`,
				sourceRegistry,
				mirrorRegistry,
			)
		}

		When("the user did not provide a valid image registry ConfigMap", func() {
			It("Failed to create the image registry configurations", func() {
				aciSpec.MirrorRegistryRef = &hiveext.MirrorRegistryConfigMapReference{
					Name:      providedMirrorRegistryCMName,
					Namespace: Options.Namespace,
				}

				deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
				deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
				var aci *hiveext.AgentClusterInstall
				Eventually(func() bool {
					aci = getAgentClusterInstallCRD(ctx, kubeClient, types.NamespacedName{
						Namespace: Options.Namespace,
						Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
					})

					return aci != nil
				}, "1m", "20s").MustPassRepeatedly(3).Should(BeTrue())

				Expect(aci.Spec.MirrorRegistryRef.Name).To(Equal(providedMirrorRegistryCMName))
				Expect(controllers.FindStatusCondition(aci.Status.Conditions, hiveext.ClusterSpecSyncedCondition).Reason).To(Equal(hiveext.ClusterInputErrorReason))
				Expect(controllers.FindStatusCondition(aci.Status.Conditions, hiveext.ClusterSpecSyncedCondition).Message).To(Equal("The Spec could not be synced due to an input error: Failed to get referenced ConfigMap: ConfigMap \"user-provided-config-map\" not found"))
			})
		})

		Context("success", func() {
			AfterEach(func() {
				cm := corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      providedMirrorRegistryCMName,
						Namespace: Options.Namespace,
					},
				}
				Expect(kubeClient.Delete(ctx, &cm)).ShouldNot(HaveOccurred())
			})

			When("the user-provided image registry ConfigMap contains correct data", func() {
				It("Successfully creates the image registry configurations", func() {
					aciSpec.MirrorRegistryRef = &hiveext.MirrorRegistryConfigMapReference{
						Name:      providedMirrorRegistryCMName,
						Namespace: Options.Namespace,
					}

					createUserMirrorRegistryConfigmap(kubeClient, getSecureRegistryToml(), mirrorRegistryCertificate)

					clusterKey := types.NamespacedName{
						Namespace: Options.Namespace,
						Name:      clusterDeploymentSpec.ClusterName,
					}

					deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
					deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
					var aci *hiveext.AgentClusterInstall
					var dbCluster *common.Cluster
					Eventually(func() bool {
						dbCluster = getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)

						aci = getAgentClusterInstallCRD(ctx, kubeClient, types.NamespacedName{
							Namespace: Options.Namespace,
							Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
						})
						return aci != nil && dbCluster != nil && dbCluster.MirrorRegistryConfiguration != ""
					}, "1m", "20s").Should(BeTrue())

					Expect(aci.Spec.MirrorRegistryRef.Name).To(Equal(providedMirrorRegistryCMName))
					mirrorRegistryConf, err := dbCluster.GetMirrorRegistryConfiguration()
					Expect(err).ShouldNot(HaveOccurred())

					Expect(mirrorRegistryConf).To(Not(BeNil()))

					Expect(len(mirrorRegistryConf.ImageDigestMirrors)).To(Equal(1))
					Expect(mirrorRegistryConf.ImageDigestMirrors[0].Source).To(Equal(sourceRegistry))
					Expect(len(mirrorRegistryConf.ImageDigestMirrors[0].Mirrors)).To(Equal(1))
					Expect(string(mirrorRegistryConf.ImageDigestMirrors[0].Mirrors[0])).To(Equal(mirrorRegistry))

					Expect(len(mirrorRegistryConf.Insecure)).To(Equal(0))
					Expect(len(mirrorRegistryConf.ImageTagMirrors)).To(Equal(0))

				})
			})
		})
	})

	It("Should use full-iso for s390x cpu architecture", func() {
		By("Request S390x infraenv")
		infraEnvSpec.ClusterRef = nil
		infraEnvSpec.CpuArchitecture = models.ClusterCPUArchitectureS390x
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		By("Verify full-iso requested on creation of infra-env")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		var infraEnv *common.InfraEnv
		Eventually(func() bool {
			infraEnv = getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
			return string(*infraEnv.InfraEnv.Type) == "full-iso"
		}, "1m", "20s").Should(BeTrue())

		By("Set infra-env to minimal iso to test that controller enforces full-iso for s390x")
		err := db.Model(&common.InfraEnv{}).Where("id = ?", infraEnv.ID.String()).Updates(map[string]interface{}{"type": models.ImageTypeMinimalIso}).Error
		Expect(err).ToNot(HaveOccurred())
		// Trigger controller reconciliation by updating the CRD (controller only reconciles on CRD changes)
		// The controller should correct the type back to full-iso for s390x architecture
		// since the CRD doesn't specify ImageType (empty), GetInfraEnvIsoImageType will return full-iso for s390x
		infraEnvCR := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
		if infraEnvCR.ObjectMeta.Labels == nil {
			infraEnvCR.ObjectMeta.Labels = make(map[string]string)
		}
		infraEnvCR.ObjectMeta.Labels["test"] = "trigger-reconciliation"
		err = kubeClient.Update(ctx, infraEnvCR)
		Expect(err).ToNot(HaveOccurred())
		// Verify the controller corrected the type back to full-iso for s390x
		Eventually(func() bool {
			infraEnv = getInfraEnvFromDBByKubeKey(ctx, db, types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      infraNsName.Name,
			}, waitForReconcileTimeout)
			return string(*infraEnv.InfraEnv.Type) == "full-iso"
		}, "1m", "20s").Should(BeTrue())
	})

	It("Test update infraenv CR image type", func() {
		By("Request infraenv")
		infraEnvSpec.ClusterRef = nil
		infraEnvSpec.CpuArchitecture = models.ClusterCPUArchitectureX8664
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		By("Verify default image type requested on creation of infra-env")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		var infraEnv *common.InfraEnv
		Eventually(func() bool {
			infraEnv = getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
			return *infraEnv.InfraEnv.Type == models.ImageTypeMinimalIso
		}, "1m", "20s").Should(BeTrue())

		By("Set infra-env to full-iso to test update")
		infraEnvCR := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
		infraEnvCR.Spec.ImageType = models.ImageTypeFullIso
		err := kubeClient.Update(ctx, infraEnvCR)
		Expect(err).ToNot(HaveOccurred())

		Eventually(func() bool {
			infraEnv = getInfraEnvFromDBByKubeKey(ctx, db, types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      infraNsName.Name,
			}, waitForReconcileTimeout)
			return *infraEnv.InfraEnv.Type == models.ImageTypeFullIso
		}, "1m", "20s").Should(BeTrue())
	})

	It("Pull Secret validation error", func() {
		By("setting pull secret with wrong data")
		updateSecret(ctx, kubeClient, utils_test.PullSecretName, map[string]string{
			corev1.DockerConfigJsonKey: utils_test.WrongPullSecret})

		By("Create cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("verify conditions")
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey,
			hiveext.ClusterSpecSyncedCondition,
			hiveext.ClusterBackendErrorReason)

		condition := controllers.FindStatusCondition(getAgentClusterInstallCRD(ctx, kubeClient, installkey).Status.Conditions,
			hiveext.ClusterSpecSyncedCondition)
		Expect(condition.Message).To(ContainSubstring("invalid pull secret data"))
	})

	It("Verify NetworkType configuration with IPv6", func() {
		By("Create cluster with network type OVN")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciV6Spec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		By("register hosts")
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv6Addresses(3, utils_test.DefaultCIDRv6)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := registerIPv6MasterNode(ctx, *infraEnv.ID, hostname, ips[i])
			hosts = append(hosts, host)
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		utils_test.TestContext.GenerateVerifyVipsPostStepReply(ctx, hosts[0], []string{aciV6Spec.APIVIP}, []string{aciV6Spec.IngressVIP}, models.VipVerificationSucceeded)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		By("verify validations pass with OVN and IPv6")
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsPassingReason)
	})

	It("Verify SDN with IPv6 fails cluster validation on pre-4.15 versions", func() {
		sdnBuilder := common.TestVersion().LessThan("4.15")
		sdnVersion, ok := sdnBuilder.TryVersion()
		if !ok {
			Skip("no version < 4.15 available")
		}

		sdnImageSetName := "openshift-v" + sdnVersion + "-sdn"
		imageSetsData[sdnImageSetName] = sdnBuilder.ReleaseImageURL()
		defer delete(imageSetsData, sdnImageSetName)
		sdnImageSetRef := &hivev1.ClusterImageSetReference{Name: sdnImageSetName}
		deployClusterImageSetCRD(ctx, kubeClient, sdnImageSetRef)

		v6Spec := getDefaultAgentClusterIPv6InstallSpec(clusterDeploymentSpec.ClusterName)
		v6Spec.ImageSetRef = sdnImageSetRef

		By("Create IPv6 cluster with OVN")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, v6Spec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv6Addresses(3, utils_test.DefaultCIDRv6)
		for i := range 3 {
			hostname := fmt.Sprintf("h%d", i)
			host := registerIPv6MasterNode(ctx, *infraEnv.ID, hostname, ips[i])
			hosts = append(hosts, host)
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		utils_test.TestContext.GenerateVerifyVipsPostStepReply(ctx, hosts[0], []string{v6Spec.APIVIP}, []string{v6Spec.IngressVIP}, models.VipVerificationSucceeded)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsPassingReason)

		By("Switch to SDN")
		Eventually(func() error {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			aci.Spec.Networking.NetworkType = models.ClusterNetworkTypeOpenShiftSDN
			return kubeClient.Update(ctx, aci)
		}, "1m", "20s").Should(BeNil())

		By("verify cluster validation rejects SDN with IPv6")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsFailingReason)
		aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
		Expect(aci.Status.ValidationsInfo).ToNot(BeNil())
		condition := controllers.FindStatusCondition(aci.Status.Conditions, hiveext.ClusterValidatedCondition)
		if condition != nil {
			Expect(condition.Message).Should(ContainSubstring("use OVNKubernetes instead"))
		}
	})

	It("Verify NetworkType configuration with SNO", func() {
		snoSpec := getDefaultSNOAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		snoSpec.Networking.NetworkType = models.ClusterNetworkTypeOpenShiftSDN
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, snoSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("Spec Sync should fail with SDN Configuration")
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterInputErrorReason)

		By("Spec sync should succeed when applying OVN")
		Eventually(func() error {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			aci.Spec.Networking.NetworkType = models.ClusterNetworkTypeOVNKubernetes
			return kubeClient.Update(ctx, aci)
		}, "1m", "20s").Should(BeNil())
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)

		By("re-applying SDN should fail with spec sync")
		Eventually(func() error {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			aci.Spec.Networking.NetworkType = models.ClusterNetworkTypeOpenShiftSDN
			return kubeClient.Update(ctx, aci)
		}, "1m", "20s").Should(BeNil())
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterInputErrorReason)
	})

	It("deploy CD with ACI and agents - wait for ready, delete CD and verify ACI and agents deletion", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv4Addresses(3, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, hostname, ips[i])
			hosts = append(hosts, host)
		}
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		By("verify default platform type status")
		checkPlatformStatus(ctx, installkey, "", hiveext.BareMetalPlatformType, swag.Bool(false))

		By("Verify ClusterDeployment ReadyForInstallation")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		By("Delete ClusterDeployment")
		err := kubeClient.Delete(ctx, getClusterDeploymentCRD(ctx, kubeClient, clusterKey))
		Expect(err).To(BeNil())
		By("Verify AgentClusterInstall was deleted")
		Eventually(func() bool {
			aci := &hiveext.AgentClusterInstall{}
			err := kubeClient.Get(ctx, installkey, aci)
			return apierrors.IsNotFound(err)
		}, "30s", "10s").Should(Equal(true))
		By("Verify ClusterDeployment Agents were deleted")
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(0))
	})

	It("deploy nutanix platform", func() {
		aciSpec.PlatformType = hiveext.NutanixPlatformType
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv4Addresses(3, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNodeWithInventory(ctx, *infraEnv.ID, hostname, ips[i], utils_test.TestContext.GetDefaultNutanixInventory(ips[i]))
			hosts = append(hosts, host)
		}
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		By("verify nutanix platform type status and spec")
		checkPlatformStatus(ctx, installkey, hiveext.NutanixPlatformType, hiveext.NutanixPlatformType, swag.Bool(false))

		By("Verify ClusterDeployment ReadyForInstallation")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		By("Delete ClusterDeployment")
		err := kubeClient.Delete(ctx, getClusterDeploymentCRD(ctx, kubeClient, clusterKey))
		Expect(err).To(BeNil())
		By("Verify AgentClusterInstall was deleted")
		Eventually(func() bool {
			aci := &hiveext.AgentClusterInstall{}
			err := kubeClient.Get(ctx, installkey, aci)
			return apierrors.IsNotFound(err)
		}, "30s", "10s").Should(Equal(true))
		By("Verify ClusterDeployment Agents were deleted")
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(0))
	})

	It("deploy external platform", func() {
		By("Upload CCM manifests for OCI")
		name := "cloud-controller-manager"
		namespace := fmt.Sprintf("oci-%s", name)
		deployNamespace(ctx, kubeClient, namespace)
		defer func() {
			deleteNamespace(ctx, kubeClient, namespace)
		}()

		deployServiceAccount(ctx, kubeClient, namespace, name)
		defer func() {
			deleteServiceAccount(ctx, kubeClient, namespace, name)
		}()

		deployClusterRole(ctx, kubeClient, fmt.Sprintf("system:%s", name))
		defer func() {
			deleteClusterRole(ctx, kubeClient, fmt.Sprintf("system:%s", name))
		}()

		roleRef := rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     fmt.Sprintf("system:%s", name),
		}
		subjects := []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      name,
				Namespace: namespace,
			},
		}
		deployClusterRoleBinding(ctx, kubeClient, fmt.Sprintf("oci-%s", name), roleRef, subjects)
		defer func() {
			deleteClusterRoleBinding(ctx, kubeClient, fmt.Sprintf("oci-%s", name), roleRef, subjects)
		}()

		secretData := map[string]string{
			"cloud-provider.yaml": `
				vcn: <your vcn OCID>
				`,
		}
		deploySecret(ctx, kubeClient, name, secretData)
		defer func() {
			deleteSecret(ctx, kubeClient, name)
		}()

		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpecExternalPlatform, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv4Addresses(3, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNodeWithInventory(ctx, *infraEnv.ID, hostname, ips[i], utils_test.TestContext.GetDefaultExternalInventory(ips[i]))
			hosts = append(hosts, host)
		}
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
			utils_test.TestContext.GenerateCommonDomainReply(ctx, h, clusterDeploymentSpec.ClusterName, clusterDeploymentSpec.BaseDomain)
		}

		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		By("verify external platform type status and spec")
		checkPlatformStatus(ctx, installkey, hiveext.ExternalPlatformType, hiveext.ExternalPlatformType, swag.Bool(true))

		By("Verify ClusterDeployment ReadyForInstallation")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		By("Delete ClusterDeployment")
		err := kubeClient.Delete(ctx, getClusterDeploymentCRD(ctx, kubeClient, clusterKey))
		Expect(err).To(BeNil())
		By("Verify AgentClusterInstall was deleted")
		Eventually(func() bool {
			aci := &hiveext.AgentClusterInstall{}
			err := kubeClient.Get(ctx, installkey, aci)
			return apierrors.IsNotFound(err)
		}, "30s", "10s").Should(Equal(true))
		By("Verify ClusterDeployment Agents were deleted")
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(0))
	})

	It("deploy vsphere platform", func() {
		clusterDeploymentSpec.Platform = hivev1.Platform{VSphere: &vspherev1.Platform{}}
		aciSpec.PlatformType = hiveext.VSpherePlatformType
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv4Addresses(3, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNodeWithInventory(ctx, *infraEnv.ID, hostname, ips[i], utils_test.TestContext.GetDefaultVmwareInventory(ips[i]))
			hosts = append(hosts, host)
		}
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		By("verify vsphere platform type status and spec")
		checkPlatformStatus(ctx, installkey, hiveext.VSpherePlatformType, hiveext.VSpherePlatformType, swag.Bool(false))

		By("Verify ClusterDeployment ReadyForInstallation")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		By("Delete ClusterDeployment")
		err := kubeClient.Delete(ctx, getClusterDeploymentCRD(ctx, kubeClient, clusterKey))
		Expect(err).To(BeNil())
		By("Verify AgentClusterInstall was deleted")
		Eventually(func() bool {
			aci := &hiveext.AgentClusterInstall{}
			err := kubeClient.Get(ctx, installkey, aci)
			return apierrors.IsNotFound(err)
		}, "30s", "10s").Should(Equal(true))
		By("Verify ClusterDeployment Agents were deleted")
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(0))
	})

	It("deploy None platform CD with ACI and agents - wait for ready, delete CD and verify ACI and agents deletion", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpecNonePlatform, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv4Addresses(3, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, hostname, ips[i])
			hosts = append(hosts, host)
		}
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
			utils_test.TestContext.GenerateCommonDomainReply(ctx, h, clusterDeploymentSpec.ClusterName, clusterDeploymentSpec.BaseDomain)
		}

		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		By("Verify ClusterDeployment ReadyForInstallation")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		By("Delete ClusterDeployment")
		err := kubeClient.Delete(ctx, getClusterDeploymentCRD(ctx, kubeClient, clusterKey))
		Expect(err).To(BeNil())
		By("Verify AgentClusterInstall was deleted")
		Eventually(func() bool {
			aci := &hiveext.AgentClusterInstall{}
			err := kubeClient.Get(ctx, installkey, aci)
			return apierrors.IsNotFound(err)
		}, "30s", "10s").Should(Equal(true))
		By("Verify ClusterDeployment Agents were deleted")
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(0))
	})

	It("deploy CD with ACI and agents with ignitionEndpoint", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		caCertificateSecretName := "ca-certificate"
		caCertificate, err := generateTestCertificate()
		Expect(err).To(BeNil())
		deploySecret(ctx, kubeClient, caCertificateSecretName, map[string]string{corev1.TLSCertKey: caCertificate})
		defer func() {
			deleteSecret(ctx, kubeClient, caCertificateSecretName)
		}()
		aciSNOSpec.IgnitionEndpoint = &hiveext.IgnitionEndpoint{
			Url: "https://example.com",
			CaCertificateReference: &hiveext.CaCertificateReference{
				Namespace: Options.Namespace,
				Name:      caCertificateSecretName,
			},
		}
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		b64Ca := b64.StdEncoding.EncodeToString([]byte(caCertificate))
		Eventually(func() bool {
			dbCluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
			return dbCluster != nil && *dbCluster.IgnitionEndpoint.CaCertificate == b64Ca
		}, "1m", "10s").Should(BeTrue())
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		ignitionTokenSecretName := "ignition-token"
		ignitionEndpointToken := "abcdef"
		deploySecret(ctx, kubeClient, ignitionTokenSecretName, map[string]string{"ignition-token": ignitionEndpointToken})
		defer func() {
			deleteSecret(ctx, kubeClient, ignitionTokenSecretName)
		}()
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)

		hostkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			agent.Spec.IgnitionEndpointTokenReference = &v1beta1.IgnitionEndpointTokenReference{
				Namespace: Options.Namespace,
				Name:      ignitionTokenSecretName,
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "1s").Should(BeNil())

		By("Verify Ignition Token in DB")
		Eventually(func() bool {
			dbHost := GetHostByKubeKey(ctx, db, hostkey, waitForReconcileTimeout)
			return dbHost != nil && dbHost.IgnitionEndpointToken == ignitionEndpointToken
		}, "30s", "1s").Should(BeTrue())
		By("Update to ignition endpoint token to trigger reconciliation", func() {
			updateSecret(ctx, kubeClient, ignitionTokenSecretName, map[string]string{"ignition-token": "updated-token-data"})
		})
		By("Verify ignition token updated in DB after reconciliation")
		Eventually(func() bool {
			dbHost := GetHostByKubeKey(ctx, db, hostkey, waitForReconcileTimeout)
			return dbHost != nil && dbHost.IgnitionEndpointToken == "updated-token-data"
		}, "30s", "1s").Should(BeTrue())
	})

	It("deploy CD with ACI and agents with node labels", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)

		hostkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}

		goodLabels := map[string]string{
			"first-label":      "first-value",
			"second-label":     "second-value",
			"label-with/slash": "blah",
		}
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			agent.Spec.NodeLabels = goodLabels
			return kubeClient.Update(ctx, agent)
		}, "30s", "1s").ShouldNot(HaveOccurred())
		By("Verify node labels in DB")
		Eventually(func(g Gomega) {
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			g.Expect(agent.Spec.NodeLabels).To(Equal(goodLabels))
			g.Expect(funk.Find(agent.Status.Conditions, func(c conditionsv1.Condition) bool {
				return c.Type == v1beta1.SpecSyncedCondition && c.Status == corev1.ConditionTrue
			})).ToNot(BeNil())
			dbHost := GetHostByKubeKey(ctx, db, hostkey, waitForReconcileTimeout)
			var m map[string]string
			g.Expect(json.Unmarshal([]byte(dbHost.NodeLabels), &m)).ToNot(HaveOccurred())
			g.Expect(m).To(Equal(agent.Spec.NodeLabels))
		}, "30s", "1s").Should(Succeed())
		By("Try adding bad label")
		badLabels := map[string]string{
			"first-label":            "first-value",
			"second-label":           "second-value",
			"label-with/slash":       "blah",
			"label/with/two-slashes": "",
		}
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			agent.Spec.NodeLabels = badLabels
			return kubeClient.Update(ctx, agent)
		}, "30s", "1s").ShouldNot(HaveOccurred())
		Eventually(func(g Gomega) {
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			g.Expect(agent.Spec.NodeLabels).To(Equal(badLabels))
			g.Expect(funk.Find(agent.Status.Conditions, func(c conditionsv1.Condition) bool {
				return c.Type == v1beta1.SpecSyncedCondition && c.Status == corev1.ConditionFalse
			})).ToNot(BeNil())
			dbHost := GetHostByKubeKey(ctx, db, hostkey, waitForReconcileTimeout)
			g.Expect(dbHost.NodeLabels).ToNot(BeEmpty())
			var m map[string]string
			g.Expect(json.Unmarshal([]byte(dbHost.NodeLabels), &m)).ToNot(HaveOccurred())
			g.Expect(m).To(Equal(goodLabels))
		}, "30s", "1s").Should(Succeed())
	})

	It("verify InfraEnv ISODownloadURL and image CreatedTime are not changing - update Annotations", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		By("Deploy InfraEnv")
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}

		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status.ISODownloadURL
		}, "15s", "5s").Should(Not(BeEmpty()))

		infraEnv := getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName)
		firstISO := infraEnv.Status.ISODownloadURL
		firstCreatedAt := infraEnv.Status.CreatedTime
		firstInitrd := infraEnv.Status.BootArtifacts.InitrdURL

		By("Update InfraEnv Annotations")
		Eventually(func() error {
			infraEnv.SetAnnotations(map[string]string{"foo": "bar"})
			return kubeClient.Update(ctx, infraEnv)
		}, "30s", "10s").Should(BeNil())

		By("Verify InfraEnv URLs do not change")
		Consistently(func() bool {
			status := getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status
			return status.ISODownloadURL == firstISO && status.BootArtifacts.InitrdURL == firstInitrd
		}, "30s", "2s").Should(BeTrue())

		By("Verify InfraEnv Status CreatedTime has not changed")
		Expect(getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status.CreatedTime).To(Equal(firstCreatedAt))
	})

	It("verify InfraEnv download URLs and image CreatedTime are changing  - update IgnitionConfigOverride", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		By("Deploy InfraEnv")
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}

		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status.ISODownloadURL
		}, "15s", "5s").Should(Not(BeEmpty()))

		infraEnv := getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName)
		firstISO := infraEnv.Status.ISODownloadURL
		firstCreatedAt := infraEnv.Status.CreatedTime
		firstInitrd := infraEnv.Status.BootArtifacts.InitrdURL

		By("Update InfraEnv IgnitionConfigOverride")
		Eventually(func() error {
			infraEnvSpec.IgnitionConfigOverride = fakeIgnitionConfigOverride
			infraEnv.Spec = *infraEnvSpec
			return kubeClient.Update(ctx, infraEnv)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() string {
			return getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKubeName, waitForReconcileTimeout).IgnitionConfigOverride
		}, "30s", "2s").Should(Equal(fakeIgnitionConfigOverride))

		By("Verify InfraEnv URLs have changed")
		Eventually(func() bool {
			status := getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status
			return status.ISODownloadURL != firstISO && status.BootArtifacts.InitrdURL != firstInitrd
		}, "30s", "2s").Should(BeTrue())

		By("Verify InfraEnv Status CreatedTime has changed")
		Expect(getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status.CreatedTime).ShouldNot(Equal(firstCreatedAt))
	})

	It("Create InfraEnv without ClusterDeployment and register Agent", func() {
		By("Deploy InfraEnv")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}

		By("Verify ISO URL is populated")
		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status.ISODownloadURL
		}, "15s", "1s").Should(Not(BeEmpty()))

		By("Verify infraEnv has no reference to CD")
		infraEnvCr := getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName)
		Expect(infraEnvCr.Spec.ClusterRef).To(BeNil())

		By("Register Agent to InfraEnv")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := &utils_test.TestContext.RegisterHost(*infraEnv.ID).Host
		hwInfo := utils_test.ValidHwInfo
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Verify agent and host are not bound")
		h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
		Expect(err).To(BeNil())
		Expect(h.ClusterID).To(BeNil())
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Spec.ClusterDeploymentName == nil
		}, "30s", "1s").Should(BeTrue())

		checkAgentCondition(ctx, host.ID.String(), v1beta1.BoundCondition, v1beta1.UnboundReason)
	})

	It("Agent labels", func() {
		By("Deploy InfraEnv")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}

		By("Verify ISO URL is populated")
		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status.ISODownloadURL
		}, "15s", "1s").Should(Not(BeEmpty()))

		By("Register Agent to InfraEnv")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := &utils_test.TestContext.RegisterHost(*infraEnv.ID).Host
		hwInfo := utils_test.ValidHwInfo
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Verify agent inventory labels")
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		var agentLabels map[string]string
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, key)
			agentLabels = agent.GetLabels()
			_, ok := agentLabels["inventory.agent-install.openshift.io/storage-hasnonrotationaldisk"]
			return ok
		}, "30s", "1s").Should(BeTrue())
		Expect(agentLabels["inventory.agent-install.openshift.io/storage-hasnonrotationaldisk"]).To(Equal("true"))
		Expect(agentLabels["inventory.agent-install.openshift.io/cpu-architecture"]).To(Equal("x86_64"))
		Expect(agentLabels["inventory.agent-install.openshift.io/cpu-virtenabled"]).To(Equal("false"))
		Expect(agentLabels["inventory.agent-install.openshift.io/host-manufacturer"]).To(Equal(utils_test.ValidHwInfo.SystemVendor.Manufacturer))
		Expect(agentLabels["inventory.agent-install.openshift.io/host-productname"]).To(Equal(utils_test.ValidHwInfo.SystemVendor.ProductName))
		Expect(agentLabels["inventory.agent-install.openshift.io/host-isvirtual"]).To(Equal(strconv.FormatBool(utils_test.ValidHwInfo.SystemVendor.Virtual)))

		By("Verify agent classification labels")
		classificationXXL := v1beta1.AgentClassification{
			ObjectMeta: metav1.ObjectMeta{Name: "xxl", Namespace: Options.Namespace},
			Spec: v1beta1.AgentClassificationSpec{
				LabelKey:   "size",
				LabelValue: "xxl",
				Query:      fmt.Sprintf(".cpu.count == 16 and .memory.physicalBytes >= %d and .memory.physicalBytes < %d", int64(31*units.GiB), int64(33*units.GiB)),
			},
		}
		err := kubeClient.Create(ctx, &classificationXXL)
		Expect(err).To(BeNil())

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, key)
			agentLabels = agent.GetLabels()
			_, ok := agentLabels["agentclassification.agent-install.openshift.io/size"]
			return ok
		}, "30s", "1s").Should(BeTrue())
		Expect(agentLabels["agentclassification.agent-install.openshift.io/size"]).To(Equal("xxl"))
	})

	It("[kube-cpu-arch]create infra-env with arm64 cpu arch", func() {
		infraEnvSpec.ClusterRef = nil
		infraEnvSpec.CpuArchitecture = "arm64"
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvKey).Status.ISODownloadURL
		}, "15s", "1s").Should(Not(BeEmpty()))

		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		Expect(infraEnv.CPUArchitecture).To(Equal("arm64"))
	})

	It("[kube-cpu-arch]mismatch cpu architecture between infra-env and bound cluster", func() {
		By("deploy cluster with x86_64")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("deploy infraenv with a reference to x86_64 cluster and arm64")
		infraEnvSpec.CpuArchitecture = "arm64"
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition,
			"Specified CPU architecture (arm64) doesn't match the cluster (x86_64)")
	})

	It("[multiarch] Create multiarch cluster and bind infraenvs", func() {
		By("deploy cluster with multiarch")
		multiImageSetRef := &hivev1.ClusterImageSetReference{
			Name: imageSetNameMulti,
		}
		aciSpec.ImageSetRef = multiImageSetRef
		deployClusterImageSetCRD(ctx, kubeClient, aciSpec.ImageSetRef)
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
		Expect(cluster.CPUArchitecture).Should(Equal("multi"))
		Expect(cluster.OcpReleaseImage).Should(Equal(common.TestVersion().ForArch("arm64").MultiReleaseImageURL()))

		By("deploy infraenv with arm64 architecure")
		infraEnvSpec.CpuArchitecture = "arm64"
		infraEnvArm := types.NamespacedName{
			Name:      "infraenv" + randomNameSuffix(),
			Namespace: Options.Namespace,
		}
		deployInfraEnvCRD(ctx, kubeClient, infraEnvArm.Name, infraEnvSpec)

		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvArm).Status.ISODownloadURL
		}, "15s", "1s").Should(Not(BeEmpty()))

		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvArm, waitForReconcileTimeout)
		Expect(infraEnv.CPUArchitecture).To(Equal("arm64"))

		By("deploy infraenv with x86 architecture")
		infraEnvSpec.CpuArchitecture = "x86_64"
		infraEnvX86 := types.NamespacedName{
			Name:      "infraenv" + randomNameSuffix(),
			Namespace: Options.Namespace,
		}
		deployInfraEnvCRD(ctx, kubeClient, infraEnvX86.Name, infraEnvSpec)

		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvX86).Status.ISODownloadURL
		}, "15s", "1s").Should(Not(BeEmpty()))

		infraEnv2 := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvX86, waitForReconcileTimeout)
		Expect(infraEnv2.CPUArchitecture).To(Equal("x86_64"))

		By("fail to deploy infraenv with fake architecture")
		infraEnvSpec.CpuArchitecture = "fake"
		infraEnvFake := types.NamespacedName{
			Name:      "infraenv" + randomNameSuffix(),
			Namespace: Options.Namespace,
		}
		deployInfraEnvCRD(ctx, kubeClient, infraEnvFake.Name, infraEnvSpec)

		checkInfraEnvCondition(ctx, infraEnvFake, v1beta1.ImageCreatedCondition,
			"does not have a matching OpenShift release image")
	})

	It("deploy CD with ACI and agents - wait for ready, delete ACI only and verify agents deletion", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv4Addresses(3, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, hostname, ips[i])
			hosts = append(hosts, host)
		}
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				annotations := agent.GetAnnotations()
				annotations[controllers.AgentSkipSpokeCleanupAnnotation] = "true"
				agent.SetAnnotations(annotations)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		By("Verify ClusterDeployment ReadyForInstallation")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		By("Delete AgentClusterInstall")
		err := kubeClient.Delete(ctx, getAgentClusterInstallCRD(ctx, kubeClient, installkey))
		Expect(err).To(BeNil())
		By("Verify ClusterDeployment Agents were deleted")
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(0))
	})

	It("deploy clusterDeployment with agent and update agent", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.Hostname = "newhostname"
			agent.Spec.Approved = true
			agent.Spec.InstallationDiskID = utils_test.Sdb.ID
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() string {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			return h.RequestedHostname
		}, "2m", "10s").Should(Equal("newhostname"))
		Eventually(func() string {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			return h.InstallationDiskID
		}, "2m", "10s").Should(Equal(utils_test.Sdb.ID))
		Eventually(func() string {
			return getAgentCRD(ctx, kubeClient, key).Status.InstallationDiskID
		}, "2m", "10s").Should(Equal(utils_test.Sdb.ID))
		Eventually(func() string {
			return getAgentCRD(ctx, kubeClient, key).Spec.InstallationDiskID
		}, "2m", "10s").Should(Equal(utils_test.Sdb.ID))
		Eventually(func() bool {
			return conditionsv1.IsStatusConditionTrue(getAgentCRD(ctx, kubeClient, key).Status.Conditions, v1beta1.SpecSyncedCondition)
		}, "2m", "10s").Should(Equal(true))
		Eventually(func() string {
			return getAgentCRD(ctx, kubeClient, key).Status.Inventory.SystemVendor.Manufacturer
		}, "2m", "10s").Should(Equal(utils_test.ValidHwInfo.SystemVendor.Manufacturer))
	})

	It("deploy clusterDeployment with agent,bmh and ignition config override", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		bmhKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      createBMHCRDNameFromID(host.ID.String()),
		}

		bmhSpec := metal3_v1alpha1.BareMetalHostSpec{BootMACAddress: getAgentMac(ctx, kubeClient, key), HardwareProfile: "empty"}
		deployBMHCRD(ctx, kubeClient, host.ID.String(), &bmhSpec)

		Eventually(func() error {
			bmh := getBmhCRD(ctx, kubeClient, bmhKey)
			bmh.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			bmh.SetAnnotations(map[string]string{controllers.BMH_AGENT_IGNITION_CONFIG_OVERRIDES: fakeIgnitionConfigOverride})
			return kubeClient.Update(ctx, bmh)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			agent := getAgentCRD(ctx, kubeClient, key)

			if agent.Spec.IgnitionConfigOverrides == "" {
				return false
			}

			if h.IgnitionConfigOverrides == "" {
				return false
			}
			return reflect.DeepEqual(h.IgnitionConfigOverrides, agent.Spec.IgnitionConfigOverrides)
		}, "2m", "10s").Should(Equal(true))

		By("Clean ignition config override ")
		h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
		Expect(err).To(BeNil())
		Expect(h.IgnitionConfigOverrides).NotTo(BeEmpty())

		Eventually(func() error {
			bmh := getBmhCRD(ctx, kubeClient, bmhKey)
			bmh.SetAnnotations(map[string]string{controllers.BMH_AGENT_IGNITION_CONFIG_OVERRIDES: ""})
			return kubeClient.Update(ctx, bmh)
		}, "30s", "10s").Should(BeNil())

		By("Verify agent ignition config override were cleaned")
		Eventually(func() string {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Spec.IgnitionConfigOverrides
		}, "30s", "10s").Should(BeEmpty())

		By("Verify host ignition config override were cleaned")
		Eventually(func() int {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())

			return len(h.IgnitionConfigOverrides)
		}, "2m", "10s").Should(Equal(0))
	})

	It("deploy clusterDeployment with agent,bmh and node labels", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		bmhKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      createBMHCRDNameFromID(host.ID.String()),
		}

		bmhSpec := metal3_v1alpha1.BareMetalHostSpec{BootMACAddress: getAgentMac(ctx, kubeClient, key), HardwareProfile: "empty"}
		deployBMHCRD(ctx, kubeClient, host.ID.String(), &bmhSpec)

		Eventually(func() error {
			bmh := getBmhCRD(ctx, kubeClient, bmhKey)
			bmh.SetAnnotations(map[string]string{controllers.NODE_LABEL_PREFIX + "my-label": "blah"})
			bmh.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			return kubeClient.Update(ctx, bmh)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			if h.NodeLabels == "" {
				return false
			}
			var m map[string]string
			Expect(json.Unmarshal([]byte(h.NodeLabels), &m)).ToNot(HaveOccurred())
			Expect(m).To(HaveLen(1))
			Expect(m["my-label"]).To(Equal("blah"))
			return true
		}, "2m", "10s").Should(Equal(true))

		By("Clean node labels")
		Eventually(func() error {
			bmh := getBmhCRD(ctx, kubeClient, bmhKey)
			bmh.SetAnnotations(make(map[string]string))
			return kubeClient.Update(ctx, bmh)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			if h.NodeLabels == "" {
				return true
			}
			var m map[string]string
			Expect(json.Unmarshal([]byte(h.NodeLabels), &m)).ToNot(HaveOccurred())
			return len(m) == 0
		}, "2m", "10s").Should(Equal(true))
	})

	It("deploy clusterDeployment with agent and invalid ignition config", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv4Addresses(3, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, hostname, ips[i])
			hosts = append(hosts, host)
		}
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		By("Invalid ignition config - invalid json")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}

			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			Expect(h.IgnitionConfigOverrides).To(BeEmpty())

			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.IgnitionConfigOverrides = badIgnitionConfigOverride
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())

			Eventually(func() bool {
				condition := conditionsv1.FindStatusCondition(getAgentCRD(ctx, kubeClient, hostkey).Status.Conditions, v1beta1.SpecSyncedCondition)
				if condition != nil {
					return strings.Contains(condition.Message, "error parsing ignition: config is not valid")
				}
				return false
			}, "15s", "2s").Should(Equal(true))

			h, err = common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			Expect(h.IgnitionConfigOverrides).To(BeEmpty())
		}

		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}

		By("Verify cluster condition UnsyncedAgent")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterUnsyncedAgentsReason)
	})

	It("deploy clusterDeployment with agent and update installer args", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}

		installerArgs := `["--append-karg", "ip=192.0.2.2::192.0.2.254:255.255.255.0:core0.example.com:enp1s0:none", "--save-partindex", "1", "-n"]`
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.InstallerArgs = installerArgs
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			agent := getAgentCRD(ctx, kubeClient, key)

			var j, j2 interface{}
			err = json.Unmarshal([]byte(agent.Spec.InstallerArgs), &j)
			Expect(err).To(BeNil())

			if h.InstallerArgs == "" {
				return false
			}

			err = json.Unmarshal([]byte(h.InstallerArgs), &j2)
			Expect(err).To(BeNil())
			return reflect.DeepEqual(j2, j)
		}, "2m", "10s").Should(Equal(true))

		By("Clean installer args")
		h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
		Expect(err).To(BeNil())
		Expect(h.InstallerArgs).NotTo(BeEmpty())

		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.InstallerArgs = ""
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() int {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			var j []string
			err = json.Unmarshal([]byte(h.InstallerArgs), &j)
			Expect(err).To(BeNil())

			return len(j)
		}, "2m", "10s").Should(Equal(0))
	})

	It("deploy clusterDeployment with agent and invalid installer args", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}

		h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
		Expect(err).To(BeNil())
		Expect(h.InstallerArgs).To(BeEmpty())

		By("Invalid installer args - invalid json")
		installerArgs := `"--append-karg", "ip=192.0.2.2::192.0.2.254:255.255.255.0:core0.example.com:enp1s0:none", "--save-partindex", "1", "-n"]`
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.InstallerArgs = installerArgs
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			condition := conditionsv1.FindStatusCondition(getAgentCRD(ctx, kubeClient, key).Status.Conditions, v1beta1.SpecSyncedCondition)
			if condition != nil {
				return strings.Contains(condition.Message, "Fail to unmarshal installer args")
			}
			return false
		}, "15s", "2s").Should(Equal(true))
		h, err = common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
		Expect(err).To(BeNil())
		Expect(h.InstallerArgs).To(BeEmpty())

		By("Invalid installer args - invalid params")
		installerArgs = `["--wrong-param", "ip=192.0.2.2::192.0.2.254:255.255.255.0:core0.example.com:enp1s0:none", "--save-partindex", "1", "-n"]`
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.InstallerArgs = installerArgs
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			condition := conditionsv1.FindStatusCondition(getAgentCRD(ctx, kubeClient, key).Status.Conditions, v1beta1.SpecSyncedCondition)
			if condition != nil {
				return strings.Contains(condition.Message, "found unexpected flag --wrong-param")
			}
			return false
		}, "15s", "2s").Should(Equal(true))
		h, err = common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
		Expect(err).To(BeNil())
		Expect(h.InstallerArgs).To(BeEmpty())
	})

	It("deploy clusterDeployment with agent,bmh and installer args", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		bmhKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      createBMHCRDNameFromID(host.ID.String()),
		}

		image := &metal3_v1alpha1.Image{URL: "http://buzz.lightyear.io/discovery-image.iso"}
		bmhSpec := metal3_v1alpha1.BareMetalHostSpec{BootMACAddress: getAgentMac(ctx, kubeClient, key), Image: image, HardwareProfile: "empty"}
		deployBMHCRD(ctx, kubeClient, host.ID.String(), &bmhSpec)

		installerArgs := `["--append-karg", "ip=192.0.2.2::192.0.2.254:255.255.255.0:core0.example.com:enp1s0:none", "--save-partindex", "1", "-n"]`

		Eventually(func() error {
			bmh := getBmhCRD(ctx, kubeClient, bmhKey)
			bmh.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			bmh.SetAnnotations(map[string]string{controllers.BMH_AGENT_INSTALLER_ARGS: installerArgs})
			return kubeClient.Update(ctx, bmh)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())
			agent := getAgentCRD(ctx, kubeClient, key)
			if agent.Spec.InstallerArgs == "" {
				return false
			}

			var j, j2 interface{}
			err = json.Unmarshal([]byte(agent.Spec.InstallerArgs), &j)
			Expect(err).To(BeNil())

			if h.InstallerArgs == "" {
				return false
			}

			err = json.Unmarshal([]byte(h.InstallerArgs), &j2)
			Expect(err).To(BeNil())
			return reflect.DeepEqual(j2, j)
		}, "2m", "10s").Should(Equal(true))

		By("Clean installer args")
		h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
		Expect(err).To(BeNil())
		Expect(h.InstallerArgs).NotTo(BeEmpty())

		Eventually(func() error {
			bmh := getBmhCRD(ctx, kubeClient, bmhKey)
			bmh.SetAnnotations(map[string]string{controllers.BMH_AGENT_INSTALLER_ARGS: ""})
			return kubeClient.Update(ctx, bmh)
		}, "30s", "10s").Should(BeNil())

		By("Verify agent installer args were cleaned")
		Eventually(func() string {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Spec.InstallerArgs
		}, "30s", "10s").Should(BeEmpty())

		By("Verify host installer args were cleaned")
		Eventually(func() int {
			h, err := common.GetHostFromDB(db, infraEnv.ID.String(), host.ID.String())
			Expect(err).To(BeNil())

			var j []string
			err = json.Unmarshal([]byte(h.InstallerArgs), &j)
			Expect(err).To(BeNil())

			return len(j)
		}, "2m", "10s").Should(Equal(0))
	})

	It("Should populate AdditionalTrustBundle on creation and update of infraenv", func() {
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, &v1beta1.InfraEnvSpec{
			PullSecretRef:         secretRef,
			SSHAuthorizedKey:      utils_test.SshPublicKey,
			AdditionalTrustBundle: additionalTrustCertificate,
		})
		Eventually(func() string {
			return getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout).AdditionalTrustBundle
		}, "1m", "10s").Should(Equal(additionalTrustCertificate))

		By("Update infraenv accepts AdditionalTrustBundle")
		infraEnvCrd := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
		infraEnvCrd.Spec.AdditionalTrustBundle = additionalTrustCertificate2
		err := kubeClient.Update(ctx, infraEnvCrd)
		Expect(err).To(BeNil())
		Eventually(func() string {
			return getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout).AdditionalTrustBundle
		}, "1m", "10s").Should(Equal(additionalTrustCertificate2))
	})

	It("deploy clusterDeployment and infraEnv and verify cluster updates", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
		Expect(cluster.NoProxy).Should(Equal(""))
		Expect(cluster.HTTPProxy).Should(Equal(""))
		Expect(cluster.HTTPSProxy).Should(Equal(""))
		Expect(cluster.AdditionalNtpSource).Should(Equal(""))
		Expect(cluster.Hyperthreading).Should(Equal("all"))
		Expect(cluster.CPUArchitecture).Should(Equal("x86_64"))

		infraEnvSpec.Proxy = &v1beta1.Proxy{
			NoProxy:    "192.168.1.1",
			HTTPProxy:  "http://192.168.1.2",
			HTTPSProxy: "http://192.168.1.3",
		}
		infraEnvSpec.AdditionalNTPSources = []string{"192.168.1.4"}
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		// InfraEnv Reconcile takes longer, since it needs to generate the image.
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, v1beta1.ImageStateCreated)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		Expect(infraEnv.Generated).Should(Equal(true))
		By("Validate proxy settings.", func() {
			Expect(swag.StringValue(infraEnv.Proxy.NoProxy)).Should(Equal("192.168.1.1"))
			Expect(swag.StringValue(infraEnv.Proxy.HTTPProxy)).Should(Equal("http://192.168.1.2"))
			Expect(swag.StringValue(infraEnv.Proxy.HTTPSProxy)).Should(Equal("http://192.168.1.3"))
		})
		By("Validate additional NTP settings.")
		Expect(infraEnv.AdditionalNtpSources).Should(ContainSubstring("192.168.1.4"))
		By("InfraEnv image type defaults to minimal-iso.")
		Expect(common.ImageTypeValue(infraEnv.Type)).Should(Equal(models.ImageTypeMinimalIso))
	})

	It("[kube-cpu-arch]deploy ClusterDeployment with arm64 architecture", func() {
		//Note: arm is supported with user managed networking only
		armImageSetRef := &hivev1.ClusterImageSetReference{Name: imageSetNameArm}
		aciSNOSpec.ImageSetRef = armImageSetRef
		deployClusterImageSetCRD(ctx, kubeClient, armImageSetRef)
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
		Expect(cluster.CPUArchitecture).Should(Equal("arm64"))
	})

	It("deploy clusterDeployment and infraEnv with ignition override", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)

		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
		configureLocalAgentClient(cluster.ID.String())

		infraEnvSpec.IgnitionConfigOverride = fakeIgnitionConfigOverride

		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		// InfraEnv Reconcile takes longer, since it needs to generate the image.
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, v1beta1.ImageStateCreated)
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKubeName, waitForReconcileTimeout)
		Expect(infraEnv.IgnitionConfigOverride).Should(Equal(fakeIgnitionConfigOverride))
		Expect(infraEnv.Generated).Should(Equal(true))
	})

	It("deploy clusterDeployment full install with infraenv in different namespace", func() {
		By("Create cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		data := map[string]string{corev1.DockerConfigJsonKey: pullSecret}
		s := &corev1.Secret{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Secret",
				APIVersion: "v1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      utils_test.PullSecretName,
			},
			StringData: data,
			Type:       corev1.SecretTypeDockerConfigJson,
		}
		Expect(kubeClient.Create(ctx, s)).To(BeNil())

		// Deploy InfraEnv in default namespace
		infraEnvKey := types.NamespacedName{
			Namespace: "default",
			Name:      infraNsName.Name,
		}
		err := kubeClient.Create(ctx, &v1beta1.InfraEnv{
			TypeMeta: metav1.TypeMeta{
				Kind:       "InfraEnv",
				APIVersion: getAPIVersion(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      infraNsName.Name,
			},
			Spec: *infraEnvSpec,
		})
		Expect(err).To(BeNil())
		defer func() {
			Expect(kubeClient.DeleteAllOf(ctx, &v1beta1.InfraEnv{}, k8sclient.InNamespace("default"))).To(BeNil())
			Expect(kubeClient.Delete(ctx, s)).To(BeNil())
		}()

		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)

		By("Check InfraEnv Event URL exists")
		Eventually(func() string {
			infraEnv := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
			return infraEnv.Status.InfraEnvDebugInfo.EventsURL
		}, "30s", "10s").Should(MatchRegexp(fmt.Sprintf("/v2/events.*infra_env_id=%s", infraEnv.ID.String())))

		infraEnvCr := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
		_, err = testEventUrl(infraEnvCr.Status.InfraEnvDebugInfo.EventsURL)
		Expect(err).To(BeNil())

		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)

		key := types.NamespacedName{
			Namespace: "default",
			Name:      host.ID.String(),
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}

		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")

		By("Approve Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		By("Check that Agent Event URL is valid")
		Eventually(func() string {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Status.DebugInfo.EventsURL
		}, "30s", "10s").Should(MatchRegexp(fmt.Sprintf("/v2/events.*host_id=%s", host.ID.String())))

		agent := getAgentCRD(ctx, kubeClient, key)
		_, err = testEventUrl(agent.Status.DebugInfo.EventsURL)
		Expect(err).To(BeNil())

		By("Wait for installing")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstallationInProgressReason)

		Eventually(func() bool {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
			for _, h := range c.Hosts {
				if !funk.ContainsString([]string{models.HostStatusInstalling}, swag.StringValue(h.Status)) {
					return false
				}
			}
			return true
		}, "1m", "2s").Should(BeTrue())

		utils_test.TestContext.UpdateProgress(*host.ID, *infraEnv.ID, models.HostStageDone)

		By("Complete Installation")
		utils_test.TestContext.CompleteInstallation(*cluster.ID)
		isSuccess := true
		_, err = utils_test.TestContext.AgentBMClient.Installer.V2CompleteInstallation(ctx, &installer.V2CompleteInstallationParams{
			ClusterID: *cluster.ID,
			CompletionParams: &models.CompletionParams{
				IsSuccess: &isSuccess,
			},
		})
		Expect(err).NotTo(HaveOccurred())

		By("Verify Cluster Metadata")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstalledReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterFailedCondition, hiveext.ClusterNotFailedReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterStoppedCondition, hiveext.ClusterStoppedCompletedReason)
	})

	It("deploy infraEnv before clusterDeployment", func() {
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)

		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, v1beta1.ImageStateCreated)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		Expect(infraEnv.Generated).Should(Equal(true))
	})

	Context("SSH key Secret", func() {
		secretKey := func(name string) types.NamespacedName {
			return types.NamespacedName{Namespace: Options.Namespace, Name: name}
		}

		getSecretPublicKey := func(name string) string {
			secret := &corev1.Secret{}
			if err := kubeClient.Get(ctx, secretKey(name), secret); err != nil {
				return ""
			}
			return string(secret.Data["ssh-publickey"])
		}

		// waitForSecretPublicKey waits for the Secret to exist and returns its public key
		waitForSecretPublicKey := func(name string) string {
			Eventually(func() string { return getSecretPublicKey(name) }, "1m", "1s").ShouldNot(BeEmpty())
			return getSecretPublicKey(name)
		}

		// Generated Secrets are deleted with their owners, but not right away, so each test uses new
		// Secret names
		var discoverySecret, clusterSecret, sharedSecret, userSecret string
		BeforeEach(func() {
			suffix := randomNameSuffix()
			discoverySecret = "discovery-ssh-key-" + suffix
			clusterSecret = "cluster-ssh-key-" + suffix
			sharedSecret = "shared-ssh-key-" + suffix
			userSecret = "user-ssh-key-" + suffix
		})

		AfterEach(func() {
			// The Secret created by the user has no owner
			Expect(k8sclient.IgnoreNotFound(kubeClient.Delete(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: Options.Namespace, Name: userSecret},
			}))).To(Succeed())
		})

		waitForInfraEnvKey := func(key types.NamespacedName, publicKey string) {
			Eventually(func() string {
				return getInfraEnvFromDBByKubeKey(ctx, db, key, waitForReconcileTimeout).SSHAuthorizedKey
			}, "1m", "1s").Should(Equal(publicKey))
		}

		waitForClusterKey := func(publicKey string) {
			clusterKubeName := types.NamespacedName{Namespace: Options.Namespace, Name: clusterDeploymentSpec.ClusterName}
			Eventually(func() string {
				return getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout).SSHPublicKey
			}, "1m", "1s").Should(Equal(publicKey))
		}

		deployClusterWithSecretRef := func(name string) types.NamespacedName {
			aciSpec.SSHPublicKey = ""
			aciSpec.SSHPublicKeySecretRef = &corev1.LocalObjectReference{Name: name}
			deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
			deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
			return types.NamespacedName{Namespace: Options.Namespace, Name: clusterDeploymentSpec.ClusterInstallRef.Name}
		}

		deployInfraEnvWithSecretRef := func(name string) {
			infraEnvSpec.SSHAuthorizedKey = ""
			infraEnvSpec.SSHAuthorizedKeySecretRef = &corev1.LocalObjectReference{Name: name}
			deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		}

		It("generates a key for an InfraEnv without a cluster and a new one when the Secret is deleted", func() {
			infraEnvSpec.ClusterRef = nil
			deployInfraEnvWithSecretRef(discoverySecret)
			checkInfraEnvCondition(ctx, infraNsName, v1beta1.SSHKeySecretAvailableCondition, "was generated and stored in Secret "+discoverySecret)

			publicKey := waitForSecretPublicKey(discoverySecret)
			waitForInfraEnvKey(infraNsName, publicKey)
			Expect(getSecret(ctx, kubeClient, secretKey(discoverySecret)).Type).To(Equal(corev1.SecretTypeSSHAuth))

			deleteSecret(ctx, kubeClient, discoverySecret)
			Eventually(func() string { return getSecretPublicKey(discoverySecret) }, "1m", "1s").
				ShouldNot(Or(BeEmpty(), Equal(publicKey)))
			waitForInfraEnvKey(infraNsName, getSecretPublicKey(discoverySecret))
		})

		It("gives the InfraEnv and its cluster separate keys when they name different Secrets", func() {
			installkey := deployClusterWithSecretRef(clusterSecret)
			deployInfraEnvWithSecretRef(discoverySecret)
			checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSSHKeySecretAvailableCondition, hiveext.ClusterSSHKeySecretGeneratedReason)
			checkInfraEnvCondition(ctx, infraNsName, v1beta1.SSHKeySecretAvailableCondition, "was generated and stored in Secret "+discoverySecret)

			clusterKey := waitForSecretPublicKey(clusterSecret)
			discoveryKey := waitForSecretPublicKey(discoverySecret)
			Expect(clusterKey).ToNot(Equal(discoveryKey))
			waitForClusterKey(clusterKey)
			waitForInfraEnvKey(infraNsName, discoveryKey)
		})

		It("gives the InfraEnv and its cluster one key, owned by both, when they name the same Secret", func() {
			installkey := deployClusterWithSecretRef(sharedSecret)
			checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSSHKeySecretAvailableCondition, hiveext.ClusterSSHKeySecretGeneratedReason)
			deployInfraEnvWithSecretRef(sharedSecret)
			checkInfraEnvCondition(ctx, infraNsName, v1beta1.SSHKeySecretAvailableCondition, "was generated and stored in Secret "+sharedSecret)

			publicKey := waitForSecretPublicKey(sharedSecret)
			waitForClusterKey(publicKey)
			waitForInfraEnvKey(infraNsName, publicKey)
			Eventually(func() int {
				return len(getSecret(ctx, kubeClient, secretKey(sharedSecret)).OwnerReferences)
			}, "1m", "1s").Should(Equal(2))
		})

		It("follows a Secret created by the user", func() {
			deploySecret(ctx, kubeClient, userSecret, map[string]string{"ssh-publickey": utils_test.SshPublicKey})
			installkey := deployClusterWithSecretRef(userSecret)
			checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSSHKeySecretAvailableCondition, hiveext.ClusterSSHKeySecretFoundReason)
			waitForClusterKey(utils_test.SshPublicKey)
			Expect(getSecret(ctx, kubeClient, secretKey(userSecret)).OwnerReferences).To(BeEmpty())

			newKey, _, err := gencrypto.SSHKeyPair()
			Expect(err).ToNot(HaveOccurred())
			Eventually(func() error {
				secret := getSecret(ctx, kubeClient, secretKey(userSecret))
				secret.Data["ssh-publickey"] = []byte(newKey)
				return kubeClient.Update(ctx, secret)
			}, "30s", "1s").Should(Succeed())
			waitForClusterKey(newKey)
		})
	})

	It("deploy infraEnv in default namespace before clusterDeployment", func() {
		// Deploy Pull Secret in default namespace
		data := map[string]string{corev1.DockerConfigJsonKey: pullSecret}
		s := &corev1.Secret{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Secret",
				APIVersion: "v1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      utils_test.PullSecretName,
			},
			StringData: data,
			Type:       corev1.SecretTypeDockerConfigJson,
		}
		Expect(kubeClient.Create(ctx, s)).To(BeNil())

		// Deploy InfraEnv in default namespace
		err := kubeClient.Create(ctx, &v1beta1.InfraEnv{
			TypeMeta: metav1.TypeMeta{
				Kind:       "InfraEnv",
				APIVersion: getAPIVersion(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      infraNsName.Name,
			},
			Spec: *infraEnvSpec,
		})
		Expect(err).To(BeNil())
		defer func() {
			Expect(kubeClient.DeleteAllOf(ctx, &v1beta1.InfraEnv{}, k8sclient.InNamespace("default"))).To(BeNil())
			Expect(kubeClient.Delete(ctx, s)).To(BeNil())
		}()

		infraEnvKubeName := types.NamespacedName{
			Namespace: "default",
			Name:      infraNsName.Name,
		}
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, v1beta1.ImageStateCreated)

		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKubeName, waitForReconcileTimeout)
		Expect(infraEnv.Generated).Should(Equal(true))
	})

	It("deploy clusterDeployment and infraEnv and with an invalid ignition override", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)

		infraEnvSpec.IgnitionConfigOverride = badIgnitionConfigOverride
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, v1beta1.ImageStateFailedToCreate+": error parsing ignition: config is not valid")
	})

	It("deploy clusterDeployment with schedulable masters", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		verifySchedulableMastersSetup := func(mode bool) {
			Eventually(func() bool {
				c := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
				return swag.BoolValue(c.SchedulableMasters)
			}, "1m", "10s").Should(Equal(mode))
		}
		By("new deployment with schedulable masters enabled")
		aciSpec.MastersSchedulable = true
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifySchedulableMastersSetup(true)

		By("update deployment with schedulable masters disabled")
		aciSpec.MastersSchedulable = false
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifySchedulableMastersSetup(false)
	})

	It("deploy clusterDeployment with hyperthreading configuration", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		verifyHyperthreadingSetup := func(mode string) {
			Eventually(func() string {
				c := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
				return c.Hyperthreading
			}, "1m", "10s").Should(Equal(mode))
		}

		By("new deployment with hyperthreading disabled")
		aciSpec.ControlPlane = &hiveext.AgentMachinePool{
			Name:           hiveext.MasterAgentMachinePool,
			Hyperthreading: hiveext.HyperthreadingDisabled,
		}
		aciSpec.Compute = []hiveext.AgentMachinePool{
			{Name: hiveext.WorkerAgentMachinePool, Hyperthreading: hiveext.HyperthreadingDisabled},
		}
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyHyperthreadingSetup(models.ClusterHyperthreadingNone)

		By("update deployment with hyperthreading enabled on master only")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.ControlPlane = &hiveext.AgentMachinePool{
			Name:           hiveext.MasterAgentMachinePool,
			Hyperthreading: hiveext.HyperthreadingEnabled,
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyHyperthreadingSetup(models.ClusterHyperthreadingMasters)

		By("update deployment with hyperthreading enabled on arbiters only")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.Arbiter = &hiveext.AgentMachinePool{
			Name:           hiveext.ArbiterAgentMachinePool,
			Hyperthreading: hiveext.HyperthreadingEnabled,
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyHyperthreadingSetup(models.ClusterHyperthreadingArbiters)

		By("update deployment with hyperthreading enabled on workers only")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.Compute = []hiveext.AgentMachinePool{
			{Name: hiveext.WorkerAgentMachinePool, Hyperthreading: hiveext.HyperthreadingEnabled},
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyHyperthreadingSetup(models.ClusterHyperthreadingWorkers)

		By("update deployment with hyperthreading enabled on masters and arbiters only")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.ControlPlane = &hiveext.AgentMachinePool{
			Name:           hiveext.MasterAgentMachinePool,
			Hyperthreading: hiveext.HyperthreadingEnabled,
		}
		aciSpec.Arbiter = &hiveext.AgentMachinePool{
			Name:           hiveext.ArbiterAgentMachinePool,
			Hyperthreading: hiveext.HyperthreadingEnabled,
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyHyperthreadingSetup(models.ClusterHyperthreadingMastersArbiters)

		By("update deployment with hyperthreading enabled on masters, arbiters and workers")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.ControlPlane = &hiveext.AgentMachinePool{
			Name:           hiveext.MasterAgentMachinePool,
			Hyperthreading: hiveext.HyperthreadingEnabled,
		}
		aciSpec.Arbiter = &hiveext.AgentMachinePool{
			Name:           hiveext.ArbiterAgentMachinePool,
			Hyperthreading: hiveext.HyperthreadingEnabled,
		}
		aciSpec.Compute = []hiveext.AgentMachinePool{
			{Name: hiveext.WorkerAgentMachinePool, Hyperthreading: hiveext.HyperthreadingEnabled},
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyHyperthreadingSetup(models.ClusterHyperthreadingMastersArbitersWorkers)
	})

	It("deploy clusterDeployment with disk encryption configuration", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		verifyDiskEncryptionConfig := func(enableOn *string, mode *string, tangServers string) {
			Eventually(func() bool {
				c := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
				return swag.StringValue(c.DiskEncryption.EnableOn) == swag.StringValue(enableOn) &&
					swag.StringValue(c.DiskEncryption.Mode) == swag.StringValue(mode) &&
					c.DiskEncryption.TangServers == tangServers
			}, "1m", "10s").Should(BeTrue())
		}
		By("new deployment with disk encryption disabled")
		aciSpec.DiskEncryption = &hiveext.DiskEncryption{
			EnableOn: swag.String(models.DiskEncryptionEnableOnNone),
		}
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyDiskEncryptionConfig(swag.String(models.DiskEncryptionEnableOnNone), swag.String(models.DiskEncryptionModeTpmv2), "")

		By("update deployment with disk encryption enabled with tpmv2 on master only")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.DiskEncryption = &hiveext.DiskEncryption{
			EnableOn: swag.String(models.DiskEncryptionEnableOnMasters),
			Mode:     swag.String(models.DiskEncryptionModeTpmv2),
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyDiskEncryptionConfig(swag.String(models.DiskEncryptionEnableOnMasters), swag.String(models.DiskEncryptionModeTpmv2), "")

		By("update deployment with disk encryption enabled with tpmv2 on arbiters only")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.DiskEncryption = &hiveext.DiskEncryption{
			EnableOn: swag.String(models.DiskEncryptionEnableOnArbiters),
			Mode:     swag.String(models.DiskEncryptionModeTpmv2),
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyDiskEncryptionConfig(swag.String(models.DiskEncryptionEnableOnArbiters), swag.String(models.DiskEncryptionModeTpmv2), "")

		By("update deployment with disk encryption enabled with tang on workers only")
		tangServersConfig := `[{"URL":"http://tang.example.com:7500","Thumbprint":"PLjNyRdGw03zlRoGjQYMahSZGu9"}]`
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.DiskEncryption = &hiveext.DiskEncryption{
			EnableOn:    swag.String(models.DiskEncryptionEnableOnWorkers),
			Mode:        swag.String(models.DiskEncryptionModeTang),
			TangServers: tangServersConfig,
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyDiskEncryptionConfig(swag.String(models.DiskEncryptionEnableOnWorkers), swag.String(models.DiskEncryptionModeTang), tangServersConfig)

		By("update deployment with disk encryption enabled with tang on masters and arbiters only")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.DiskEncryption = &hiveext.DiskEncryption{
			EnableOn:    swag.String(models.DiskEncryptionEnableOnMastersArbiters),
			Mode:        swag.String(models.DiskEncryptionModeTang),
			TangServers: tangServersConfig,
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyDiskEncryptionConfig(swag.String(models.DiskEncryptionEnableOnMastersArbiters), swag.String(models.DiskEncryptionModeTang), tangServersConfig)

		By("update deployment with disk encryption enabled with tang on masters, arbiters and workers")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.DiskEncryption = &hiveext.DiskEncryption{
			EnableOn:    swag.String(models.DiskEncryptionEnableOnMastersArbitersWorkers),
			Mode:        swag.String(models.DiskEncryptionModeTang),
			TangServers: tangServersConfig,
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyDiskEncryptionConfig(swag.String(models.DiskEncryptionEnableOnMastersArbitersWorkers), swag.String(models.DiskEncryptionModeTang), tangServersConfig)

		By("update deployment with disk encryption enabled with tang on all")
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.DiskEncryption = &hiveext.DiskEncryption{
			EnableOn:    swag.String(models.DiskEncryptionEnableOnAll),
			Mode:        swag.String(models.DiskEncryptionModeTang),
			TangServers: tangServersConfig,
		}
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		verifyDiskEncryptionConfig(swag.String(models.DiskEncryptionEnableOnAll), swag.String(models.DiskEncryptionModeTang), tangServersConfig)
	})

	It("deploy clusterDeployment with Proxy", func() {
		httpProxy := "http://proxy.org"
		httpsProxy := "http://secureproxy.org"
		noProxy := "acme.com"
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}

		By("new deployment with proxy")
		aciSpec.Proxy = &hiveext.Proxy{HTTPProxy: httpProxy, HTTPSProxy: httpsProxy, NoProxy: noProxy}
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)

		Eventually(func() bool {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
			return c.HTTPProxy == httpProxy &&
				c.HTTPSProxy == httpsProxy &&
				c.NoProxy == noProxy
		}, "1m", "10s").Should(BeTrue())

		By("update deployment with new proxy values")
		httpProxy = "http://proxy2.org"
		httpsProxy = "http://secureproxy2.org"
		noProxy = "acme2.com"
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.Proxy = &hiveext.Proxy{HTTPProxy: httpProxy, HTTPSProxy: httpsProxy, NoProxy: noProxy}

		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, aciSpec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)
		Eventually(func() bool {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
			return c.HTTPProxy == httpProxy &&
				c.HTTPSProxy == httpsProxy &&
				c.NoProxy == noProxy
		}, "1m", "10s").Should(BeTrue())
	})

	It("deploy clusterDeployment with NoProxy wildcard - OpenshiftVersion does support NoProxy wildcard", func() {
		noProxy := "*"
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}

		By("new deployment with NoProxy")
		aciSpec.Proxy = &hiveext.Proxy{HTTPProxy: "", HTTPSProxy: "", NoProxy: "*"}
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)

		Eventually(func() bool {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
			return c.NoProxy == noProxy
		}, "1m", "10s").Should(BeTrue())

		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
		Expect(cluster.CPUArchitecture).Should(Equal(common.X86CPUArchitecture))
		Expect(cluster.OcpReleaseImage).Should(Equal(common.TestVersion().ReleaseImageURL()))
	})

	It("deploy infraEnv with NoProxy wildcard", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		infraEnvSpec.Proxy = &v1beta1.Proxy{
			NoProxy: "*",
		}
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		// InfraEnv Reconcile takes longer, since it needs to generate the image.
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, v1beta1.ImageStateCreated)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		Expect(infraEnv.Generated).Should(Equal(true))
		By("Validate NoProxy settings.", func() {
			Expect(swag.StringValue(infraEnv.Proxy.NoProxy)).Should(Equal("*"))
		})
	})

	It("deploy clusterDeployment with install config override", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
		Expect(cluster.InstallConfigOverrides).Should(Equal(""))

		installConfigOverrides := `{"controlPlane": {"hyperthreading": "Enabled"}}`
		addAnnotationToAgentClusterInstall(ctx, kubeClient, installkey, controllers.InstallConfigOverrides, installConfigOverrides)

		Eventually(func() string {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
			if c != nil {
				return c.InstallConfigOverrides
			}
			return ""
		}, "1m", "2s").Should(Equal(installConfigOverrides))
	})

	It("deploy clusterDeployment with malformed install config override", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
		Expect(cluster.InstallConfigOverrides).Should(Equal(""))

		installConfigOverrides := `{"controlPlane": "malformed json": "Enabled"}}`
		addAnnotationToAgentClusterInstall(ctx, kubeClient, installkey, controllers.InstallConfigOverrides, installConfigOverrides)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterInputErrorReason)
		cluster = getClusterFromDB(ctx, kubeClient, db, clusterKubeName, waitForReconcileTimeout)
		Expect(cluster.InstallConfigOverrides).Should(Equal(""))
	})

	It("deploy clusterDeployment and infraEnv and with NMState config", func() {
		var (
			NMStateLabelName  = "someName"
			NMStateLabelValue = "someValue"
			nicPrimary        = "eth0"
			nicSecondary      = "eth1"
			macPrimary        = "09:23:0f:d8:92:AA"
			macSecondary      = "09:23:0f:d8:92:AB"
			ip4Primary        = "192.168.126.30"
			ip4Secondary      = "192.168.140.30"
			dnsGW             = "192.168.126.1"
		)
		hostStaticNetworkConfig := common.FormatStaticConfigHostYAML(
			nicPrimary, nicSecondary, ip4Primary, ip4Secondary, dnsGW,
			models.MacInterfaceMap{
				{MacAddress: macPrimary, LogicalNicName: nicPrimary},
				{MacAddress: macSecondary, LogicalNicName: nicSecondary},
			})
		nmstateConfigSpec := getDefaultNMStateConfigSpec(nicPrimary, nicSecondary, macPrimary, macSecondary, hostStaticNetworkConfig.NetworkYaml)
		deployNMStateConfigCRD(ctx, kubeClient, "nmstate1", NMStateLabelName, NMStateLabelValue, nmstateConfigSpec)
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		infraEnvSpec.NMStateConfigLabelSelector = metav1.LabelSelector{MatchLabels: map[string]string{NMStateLabelName: NMStateLabelValue}}
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		// InfraEnv Reconcile takes longer, since it needs to generate the image.
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, v1beta1.ImageStateCreated)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		var staticNetworkConfig []*models.HostStaticNetworkConfig
		Expect(json.Unmarshal([]byte(infraEnv.StaticNetworkConfig), &staticNetworkConfig)).ToNot(HaveOccurred())
		Expect(staticNetworkConfig).To(HaveLen(1))
		Expect(staticNetworkConfig[0].NetworkYaml).To(Equal(hostStaticNetworkConfig.NetworkYaml))
		Expect(infraEnv.Generated).Should(Equal(true))
	})

	It("Bind Agent to not existing ClusterDeployment", func() {
		By("Deploy InfraEnv without cluster reference")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}

		By("Verify ISO URL is populated")
		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status.ISODownloadURL
		}, "15s", "5s").Should(Not(BeEmpty()))

		By("Verify infraEnv has no reference to CD")
		infraEnvCr := getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName)
		Expect(infraEnvCr.Spec.ClusterRef).To(BeNil())

		By("Register Agent to InfraEnv")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := &utils_test.TestContext.RegisterHost(*infraEnv.ID).Host
		hwInfo := utils_test.ValidHwInfo
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Verify agent is not bind")
		hostKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName == nil
		}, "30s", "10s").Should(BeTrue())

		By("Wait for Agent to be Known Unbound")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Status.DebugInfo.State == models.HostStatusKnownUnbound
		}, "1m", "10s").Should(BeTrue())

		By("Bind Agent to invalid CD")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{
				Namespace: Options.Namespace,
				Name:      "ghostcd",
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName != nil
		}, "30s", "1s").Should(BeTrue())

		checkAgentCondition(ctx, host.ID.String(), v1beta1.SpecSyncedCondition, v1beta1.BackendErrorReason)
	})
	It("deploy clusterDeployment and infraEnv and with an invalid NMState config YAML", func() {
		var (
			NMStateLabelName  = "someName"
			NMStateLabelValue = "someValue"
			nicPrimary        = "eth0"
			nicSecondary      = "eth1"
			macPrimary        = "09:23:0f:d8:92:AA"
			macSecondary      = "09:23:0f:d8:92:AB"
		)
		nmstateConfigSpec := getDefaultNMStateConfigSpec(nicPrimary, nicSecondary, macPrimary, macSecondary, "foo: bar")
		deployNMStateConfigCRD(ctx, kubeClient, "nmstate2", NMStateLabelName, NMStateLabelValue, nmstateConfigSpec)
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		infraEnvSpec.NMStateConfigLabelSelector = metav1.LabelSelector{MatchLabels: map[string]string{NMStateLabelName: NMStateLabelValue}}
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		// InfraEnv Reconcile takes longer, since it needs to generate the image.
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, "Invalid YAML")
	})
	It("ensure StaticNetworkConfig is empty after NMStateConfig deletion", func() {
		var (
			NMStateLabelName  = "someName"
			NMStateLabelValue = "someValue"
			nicPrimary        = "eth0"
			nicSecondary      = "eth1"
			macPrimary        = "09:23:0f:d8:92:AA"
			macSecondary      = "09:23:0f:d8:92:AB"
			ip4Primary        = "192.168.126.30"
			ip4Secondary      = "192.168.140.30"
			dnsGW             = "192.168.126.1"
		)
		hostStaticNetworkConfig := common.FormatStaticConfigHostYAML(
			nicPrimary, nicSecondary, ip4Primary, ip4Secondary, dnsGW,
			models.MacInterfaceMap{
				{MacAddress: macPrimary, LogicalNicName: nicPrimary},
				{MacAddress: macSecondary, LogicalNicName: nicSecondary},
			})
		nmstateConfigSpec := getDefaultNMStateConfigSpec(nicPrimary, nicSecondary, macPrimary, macSecondary, hostStaticNetworkConfig.NetworkYaml)

		// Deploy MMStateConfig/CD/ACI/InfraEnv
		deployNMStateConfigCRD(ctx, kubeClient, "nmstate1", NMStateLabelName, NMStateLabelValue, nmstateConfigSpec)
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		infraEnvSpec.NMStateConfigLabelSelector = metav1.LabelSelector{MatchLabels: map[string]string{NMStateLabelName: NMStateLabelValue}}
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}

		// InfraEnv Reconcile takes longer, since it needs to generate the image.
		checkInfraEnvCondition(ctx, infraEnvKubeName, v1beta1.ImageCreatedCondition, v1beta1.ImageStateCreated)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		var staticNetworkConfig []*models.HostStaticNetworkConfig
		Expect(json.Unmarshal([]byte(infraEnv.StaticNetworkConfig), &staticNetworkConfig)).ToNot(HaveOccurred())
		Expect(staticNetworkConfig).To(HaveLen(1))
		Expect(staticNetworkConfig[0].NetworkYaml).To(Equal(hostStaticNetworkConfig.NetworkYaml))
		Expect(infraEnv.Generated).Should(Equal(true))

		// Delete NMState config
		nmstateConfigKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      "nmstate1",
		}
		Expect(kubeClient.Delete(ctx, getNMStateConfig(ctx, kubeClient, nmstateConfigKey))).ShouldNot(HaveOccurred())

		// Ensure StaticNetworkConfig is empty
		Eventually(func() string {
			infraEnv = getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
			return infraEnv.StaticNetworkConfig
		}, "1m", "20s").Should(Equal(""))
	})

	It("Unbind", func() {
		By("Create InfraEnv - pool")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		By("Register host to pool")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := &utils_test.TestContext.RegisterHost(*infraEnv.ID).Host
		hwInfo := utils_test.ValidHwInfo
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Create cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)

		hostKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		By("Bind Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{
				Namespace: Options.Namespace,
				Name:      clusterDeploymentSpec.ClusterName,
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName != nil
		}, "30s", "1s").Should(BeTrue())

		Eventually(func() bool {
			agent := GetHostByKubeKey(ctx, db, hostKey, waitForReconcileTimeout)
			return agent.ClusterID != nil
		}, "30s", "1s").Should(BeTrue())

		utils_test.TestContext.RegisterHostByUUID(host.InfraEnvID, *host.ID)
		utils_test.TestContext.GenerateEssentialHostSteps(ctx, host, "hostname1", utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")

		By("Unbind Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.ClusterDeploymentName = nil
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName == nil
		}, "30s", "1s").Should(BeTrue())

		Eventually(func() bool {
			agent := GetHostByKubeKey(ctx, db, hostKey, waitForReconcileTimeout)
			return agent.ClusterID == nil
		}, "30s", "1s").Should(BeTrue())

		By("Check Agent State - unbinding")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Status.DebugInfo.State == models.HostStatusUnbinding
		}, "1m", "10s").Should(BeTrue())
	})

	It("Agent back to InfraEnv on CD delete", func() {
		By("Create InfraEnv - pool")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		By("Register host to pool")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := &utils_test.TestContext.RegisterHost(*infraEnv.ID).Host
		hwInfo := utils_test.ValidHwInfo
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Create cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)

		hostKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		By("Bind Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{
				Namespace: Options.Namespace,
				Name:      clusterDeploymentSpec.ClusterName,
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName != nil
		}, "30s", "1s").Should(BeTrue())

		Eventually(func() bool {
			agent := GetHostByKubeKey(ctx, db, hostKey, waitForReconcileTimeout)
			return agent.ClusterID != nil
		}, "30s", "1s").Should(BeTrue())

		utils_test.TestContext.RegisterHostByUUID(host.InfraEnvID, *host.ID)
		utils_test.TestContext.GenerateEssentialHostSteps(ctx, host, "hostname1", utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")

		By("Delete ClusterDeployment")
		Expect(kubeClient.Delete(ctx, getClusterDeploymentCRD(ctx, kubeClient, clusterKey))).ShouldNot(HaveOccurred())

		By("Check that host is not bound to cluster")
		Eventually(func() bool {
			agent := GetHostByKubeKey(ctx, db, hostKey, waitForReconcileTimeout)
			return agent.ClusterID == nil
		}, "30s", "1s").Should(BeTrue())

		By("Check that Agent is unbind")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName == nil
		}, "30s", "1s").Should(BeTrue())
	})

	It("Move agent to different CD Unbind/bind", func() {
		By("Create InfraEnv - pool")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		By("Register host to pool")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := &utils_test.TestContext.RegisterHost(*infraEnv.ID).Host
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)

		hwInfo := utils_test.ValidHwInfo
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Create source CD")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)

		hostKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		By("Bind Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{
				Namespace: Options.Namespace,
				Name:      clusterDeploymentSpec.ClusterName,
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName != nil
		}, "30s", "1s").Should(BeTrue())

		Eventually(func() bool {
			agent := GetHostByKubeKey(ctx, db, hostKey, waitForReconcileTimeout)
			return agent.ClusterID != nil
		}, "30s", "1s").Should(BeTrue())

		utils_test.TestContext.RegisterHostByUUID(host.InfraEnvID, *host.ID)
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")
		utils_test.TestContext.GenerateEssentialHostSteps(ctx, host, "hostname1", utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")

		By("Create target CD")
		targetCDSpec := getDefaultClusterDeploymentSpec(secretRef)
		deployClusterDeploymentCRD(ctx, kubeClient, targetCDSpec)
		targetAciSNOSpec := getDefaultSNOAgentClusterInstallSpec(targetCDSpec.ClusterName)
		deployAgentClusterInstallCRD(ctx, kubeClient, targetAciSNOSpec, targetCDSpec.ClusterInstallRef.Name)

		targetClusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      targetCDSpec.ClusterName,
		}
		getClusterFromDB(ctx, kubeClient, db, targetClusterKey, waitForReconcileTimeout)

		By("Change Agent CD ref")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{
				Namespace: Options.Namespace,
				Name:      targetCDSpec.ClusterName,
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		By("Wait for Agent State - unbinding")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Status.DebugInfo.State == models.HostStatusUnbinding
		}, "1m", "10s").Should(BeTrue())

		By("Register to pool again")
		utils_test.TestContext.RegisterHostByUUID(host.InfraEnvID, *host.ID)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Wait for Agent State - binding")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Status.DebugInfo.State == models.HostStatusBinding
		}, "1m", "10s").Should(BeTrue())

		utils_test.TestContext.RegisterHostByUUID(host.InfraEnvID, *host.ID)
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")
		utils_test.TestContext.GenerateEssentialHostSteps(ctx, host, "hostname1", utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateDomainResolution(ctx, host, targetCDSpec.ClusterName, "hive.example.com")

		By("Wait for Agent State - Known")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Status.DebugInfo.State == models.HostStatusKnown
		}, "1m", "10s").Should(BeTrue())
	})

	Context("kernel arguments", func() {
		expectedSpecKargs := func(k []v1beta1.KernelArgument) []v1beta1.KernelArgument {
			if k == nil {
				return make([]v1beta1.KernelArgument, 0)
			}
			return k
		}

		It("Create infraenv with kernel arguments", func() {
			infraEnvSpec.ClusterRef = nil
			kargs := []v1beta1.KernelArgument{
				{
					Operation: "append",
					Value:     "p1",
				},
				{
					Operation: "append",
					Value:     `p2="this is an argument"`,
				},
			}
			infraEnvSpec.KernelArguments = kargs
			infraEnvKey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      infraNsName.Name,
			}
			deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
			infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
			Expect(extractKernelArgs(infraEnv)).To(Equal(kargs))
		})

		setAndCheck := func(kargs []v1beta1.KernelArgument) {
			infraEnvKey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      infraNsName.Name,
			}

			Eventually(func() error {
				infraEnv := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
				infraEnv.Spec.KernelArguments = kargs
				return kubeClient.Update(ctx, infraEnv)
			}, "10s", "1s").ShouldNot(HaveOccurred())
			Eventually(func(g Gomega) {
				infraEnv := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
				g.Expect(expectedSpecKargs(infraEnv.Spec.KernelArguments)).To(Equal(kargs))
				dbInfraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, 1)
				g.Expect(extractKernelArgs(dbInfraEnv)).To(Equal(kargs))
			}, "30s", "1s").Should(Succeed())
		}

		It("Update kernel arguments", func() {
			By("Register infra env")
			infraEnvSpec.ClusterRef = nil
			deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

			infraEnvKey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      infraNsName.Name,
			}
			dbInfraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
			Expect(dbInfraEnv.KernelArguments).To(BeNil())
			infraEnv := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
			Expect(infraEnv).ToNot(BeNil())

			By("Set with kernel arguments")
			kargs1 := []v1beta1.KernelArgument{
				{
					Operation: "append",
					Value:     "p1",
				},
				{
					Operation: "append",
					Value:     `p2="this is an argument"`,
				},
			}
			setAndCheck(kargs1)

			By("Set with different kernel arguments")
			kargs2 := []v1beta1.KernelArgument{
				{
					Operation: "append",
					Value:     "p3",
				},
				{
					Operation: "append",
					Value:     `p4="this is another argument"`,
				},
			}
			setAndCheck(kargs2)

			By("Clear kernel arguments")
			setAndCheck(make([]v1beta1.KernelArgument, 0))
		})
		DescribeTable("unsupported cases",
			func(operation, value string) {
				infraEnvSpec.ClusterRef = nil
				infraEnvKey := types.NamespacedName{
					Namespace: Options.Namespace,
					Name:      infraNsName.Name,
				}
				deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
				infraEnv := getInfraEnvCRD(ctx, kubeClient, infraEnvKey)
				infraEnv.Spec.KernelArguments = []v1beta1.KernelArgument{
					{
						Operation: operation,
						Value:     value,
					},
				}
				Expect(kubeClient.Update(ctx, infraEnv)).To(HaveOccurred())
			},
			Entry("illegal operation", "illegal", "p1"),
			Entry("illegal value", "append", "value with unquoted spaces"),
		)
	})

	It("Delete infraenv with bound agents", func() {
		By("Create InfraEnv - pool")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		By("Register host to pool")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := &utils_test.TestContext.RegisterHost(*infraEnv.ID).Host
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		hwInfo := utils_test.ValidHwInfo
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Create cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)

		hostKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		By("Bind Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{
				Namespace: Options.Namespace,
				Name:      clusterDeploymentSpec.ClusterName,
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName != nil
		}, "30s", "1s").Should(BeTrue())

		Eventually(func() bool {
			agent := GetHostByKubeKey(ctx, db, hostKey, waitForReconcileTimeout)
			return agent.ClusterID != nil
		}, "30s", "1s").Should(BeTrue())

		utils_test.TestContext.RegisterHostByUUID(host.InfraEnvID, *host.ID)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)
		utils_test.TestContext.GenerateEssentialHostSteps(ctx, host, "hostname1", utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")

		By("Wait for Agent to be Known Bound")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Status.DebugInfo.State == models.HostStatusKnown
		}, "1m", "10s").Should(BeTrue())

		By("Delete InfraEnv")
		Expect(kubeClient.Delete(ctx, getInfraEnvCRD(ctx, kubeClient, infraEnvKey))).ShouldNot(HaveOccurred())

		By("Delete ClusterDeployment")
		Expect(kubeClient.Delete(ctx, getClusterDeploymentCRD(ctx, kubeClient, clusterKey))).ShouldNot(HaveOccurred())

		By("Verify InfraEnv deleted")
		Eventually(func() bool {
			infraEnv := &v1beta1.InfraEnv{}
			err := kubeClient.Get(ctx, infraEnvKey, infraEnv)
			return apierrors.IsNotFound(err)
		}, "1m", "10s").Should(BeTrue())

		By("Verify Agent deleted")
		Eventually(func() bool {
			agent := &v1beta1.Agent{}
			err := kubeClient.Get(ctx, hostKey, agent)
			return apierrors.IsNotFound(err)
		}, "1m", "10s").Should(BeTrue())
	})

	It("Bind Agent from Infraenv and install SNO", func() {
		By("Deploy InfraEnv without cluster reference")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKubeName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}

		By("Verify ISO URL is populated")
		Eventually(func() string {
			return getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName).Status.ISODownloadURL
		}, "30s", "5s").Should(Not(BeEmpty()))

		By("Verify infraEnv has no reference to CD")
		infraEnvCr := getInfraEnvCRD(ctx, kubeClient, infraEnvKubeName)
		Expect(infraEnvCr.Spec.ClusterRef).To(BeNil())

		By("Register Agent to InfraEnv")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := &utils_test.TestContext.RegisterHost(*infraEnv.ID).Host
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		hwInfo := utils_test.ValidHwInfo
		hwInfo.Interfaces[0].IPV4Addresses = []string{utils_test.DefaultCIDRv4}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)
		utils_test.TestContext.GenerateHWPostStepReply(ctx, host, hwInfo, "hostname1")

		By("Verify agent is not bind")
		hostKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName == nil
		}, "30s", "10s").Should(BeTrue())

		By("Wait for Agent to be Known Unbound")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Status.DebugInfo.State == models.HostStatusKnownUnbound
		}, "1m", "10s").Should(BeTrue())

		By("Create SNO cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("Check ACI condition ValidationsFailing")
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsFailingReason)

		By("Bind Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{
				Namespace: Options.Namespace,
				Name:      clusterDeploymentSpec.ClusterName,
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName != nil
		}, "30s", "1s").Should(BeTrue())

		Eventually(func() bool {
			agent := GetHostByKubeKey(ctx, db, hostKey, waitForReconcileTimeout)
			return agent.ClusterID != nil
		}, "30s", "1s").Should(BeTrue())

		utils_test.TestContext.RegisterHostByUUID(host.InfraEnvID, *host.ID)
		utils_test.TestContext.GenerateEssentialHostSteps(ctx, host, "hostname1", utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")
		utils_test.TestContext.GenerateEssentialPrepareForInstallationSteps(ctx, host)

		By("Check ACI condition UnapprovedAgentsReason")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterUnapprovedAgentsReason)

		By("Approve Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		By("Wait for installing")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstallationInProgressReason)

		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		Eventually(func() bool {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
			for _, h := range c.Hosts {
				if !funk.ContainsString([]string{models.HostStatusInstalling}, swag.StringValue(h.Status)) {
					return false
				}
			}
			return true
		}, "1m", "2s").Should(BeTrue())

		checkAgentCondition(ctx, host.ID.String(), v1beta1.InstalledCondition, v1beta1.InstallationInProgressReason)

		utils_test.TestContext.UpdateProgress(*host.ID, *infraEnv.ID, models.HostStageDone)

		By("Complete Installation")
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		utils_test.TestContext.CompleteInstallation(*cluster.ID)
		isSuccess := true
		_, err := utils_test.TestContext.AgentBMClient.Installer.V2CompleteInstallation(ctx, &installer.V2CompleteInstallationParams{
			ClusterID: *cluster.ID,
			CompletionParams: &models.CompletionParams{
				IsSuccess: &isSuccess,
			},
		})
		Expect(err).NotTo(HaveOccurred())

		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstalledReason)
		checkAgentCondition(ctx, host.ID.String(), v1beta1.InstalledCondition, v1beta1.InstalledReason)

		By("Verify cluster installed")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstalledReason)

		By("Delete Cluster Deployment")
		clusterDeploymentCRD := getClusterDeploymentCRD(ctx, kubeClient, clusterKey)
		Expect(kubeClient.Delete(ctx, clusterDeploymentCRD)).ShouldNot(HaveOccurred())

		By("Check Agent is back to infraenv - unbinding-pending-user-action")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, hostKey)
			return agent.Spec.ClusterDeploymentName == nil
		}, "30s", "1s").Should(BeTrue())

		Eventually(func() bool {
			agent := GetHostByKubeKey(ctx, db, hostKey, waitForReconcileTimeout)
			return agent.ClusterID == nil
		}, "30s", "1s").Should(BeTrue())

		checkAgentCondition(ctx, host.ID.String(), v1beta1.BoundCondition, v1beta1.UnbindingPendingUserActionReason)

	})

	It("SNO deploy clusterDeployment full install and validate MetaData", func() {
		By("Create cluster")
		labels := map[string]string{"foo": "bar", "Alice": "Bob"}
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		infraEnvSpec.AgentLabels = labels
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		// Add space suffix to SSHPublicKey to validate proper install
		sshPublicKeySuffixSpace := fmt.Sprintf("%s ", aciSNOSpec.SSHPublicKey)
		aciSNOSpec.SSHPublicKey = sshPublicKeySuffixSpace
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")
		By("Check that ACI Event URL is valid")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.EventsURL
		}, "30s", "10s").Should(MatchRegexp(fmt.Sprintf("/v2/events.*cluster_id=%s", cluster.ID.String())))

		acicr := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
		_, err := testEventUrl(acicr.Status.DebugInfo.EventsURL)
		Expect(err).To(BeNil())

		By("Check ACI Logs URL is empty")
		// Should not show the URL since no logs were collected
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.LogsURL
		}, "30s", "10s").Should(Equal(""))

		By("Ensure APIVIP exists in status")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.APIVIP
		}, "30s", "1s").Should(Equal(aciSNOSpec.APIVIP))

		By("Ensure IngressVIP exists in status")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.IngressVIP
		}, "30s", "1s").Should(Equal(aciSNOSpec.IngressVIP))

		By("verify platform type status")
		checkPlatformStatus(ctx, installkey, "", hiveext.NonePlatformType, swag.Bool(true))

		By("Verify Agent labels")
		labels[v1beta1.InfraEnvNameLabel] = infraNsName.Name
		agentHasAllLabels := func() bool {
			agent := getAgentCRD(ctx, kubeClient, key)
			allFound := true
			for labelKey, labelValue := range labels {
				val, ok := agent.ObjectMeta.Labels[labelKey]
				if !ok || val != labelValue {
					allFound = false
					break
				}
			}
			return allFound
		}
		Eventually(agentHasAllLabels, "30s", "1s").Should(Equal(true))

		Eventually(func() error {
			a := getAgentCRD(ctx, kubeClient, key)
			delete(a.Labels, v1beta1.InfraEnvNameLabel)
			return kubeClient.Update(ctx, a)
		}, "30s", "2s").Should(Succeed())
		Eventually(agentHasAllLabels, "30s", "1s").Should(Equal(true))

		By("Approve Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		By("Check that Agent Event URL is valid")
		Eventually(func() string {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Status.DebugInfo.EventsURL
		}, "30s", "10s").Should(MatchRegexp(fmt.Sprintf("/v2/events.*host_id=%s", host.ID.String())))

		agent := getAgentCRD(ctx, kubeClient, key)
		_, err = testEventUrl(agent.Status.DebugInfo.EventsURL)
		Expect(err).To(BeNil())

		By("Wait for installing")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstallationInProgressReason)

		Eventually(func() bool {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
			for _, h := range c.Hosts {
				if !funk.ContainsString([]string{models.HostStatusInstalling}, swag.StringValue(h.Status)) {
					return false
				}
			}
			return true
		}, "1m", "2s").Should(BeTrue())

		By("verify cluster progress on installation start")
		Eventually(func() int64 {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.Progress.TotalPercentage
		}, "30s", "10s").Should(Equal(int64(10)))

		By("verify cluster and host progress after hosts are installed")
		installProgress := models.HostStageDone
		installInfo := "Great Success"
		stages := []models.HostStage{
			models.HostStageStartingInstallation, models.HostStageInstalling,
			models.HostStageWaitingForBootkube, models.HostStageWritingImageToDisk,
			models.HostStageCopyingRegistryDataToDisk, models.HostStageRebooting,
			models.HostStageJoined, models.HostStageDone,
		}
		utils_test.TestContext.UpdateHostProgressWithInfo(*host.ID, *infraEnv.ID, installProgress, installInfo)

		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Status.Progress.ProgressInfo == installInfo &&
				agent.Status.Progress.CurrentStage == installProgress &&
				agent.Status.Progress.InstallationPercentage == int64(100) &&
				reflect.DeepEqual(agent.Status.Progress.ProgressStages, stages)
		}, "30s", "10s").Should(BeTrue())

		Eventually(func() int64 {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.Progress.TotalPercentage
		}, "30s", "10s").Should(Equal(int64(80)))

		By("Check ACI Logs URL exists")
		kubeconfigFile, err := os.Open("../test_kubeconfig")
		Expect(err).NotTo(HaveOccurred())
		_, err = utils_test.TestContext.AgentBMClient.Installer.V2UploadLogs(ctx, &installer.V2UploadLogsParams{ClusterID: *cluster.ID,
			InfraEnvID: infraEnv.ID, HostID: host.ID, LogsType: string(models.LogsTypeHost), Upfile: kubeconfigFile})
		Expect(err).NotTo(HaveOccurred())
		kubeconfigFile.Close()

		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.LogsURL
		}, "30s", "10s").ShouldNot(Equal(""))

		By("Check Agent Role and Bootstrap")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Status.Bootstrap && agent.Status.Role == models.HostRoleMaster
		}, "30s", "10s").Should(BeTrue())

		By("Check kubeconfig before install is finished")
		configSecretRef := getAgentClusterInstallCRD(ctx, kubeClient, installkey).Spec.ClusterMetadata.AdminKubeconfigSecretRef
		configkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      configSecretRef.Name,
		}
		configSecret := getSecret(ctx, kubeClient, configkey)
		Expect(configSecret.Data["kubeconfig"]).NotTo(BeNil())

		By("Upload cluster logs")
		kubeconfigFile, err1 := os.Open("../test_kubeconfig")
		Expect(err1).NotTo(HaveOccurred())
		_, err1 = utils_test.TestContext.AgentBMClient.Installer.V2UploadLogs(ctx, &installer.V2UploadLogsParams{ClusterID: *cluster.ID,
			InfraEnvID: infraEnv.ID, Upfile: kubeconfigFile, LogsType: string(models.LogsTypeController)})
		Expect(err1).NotTo(HaveOccurred())
		kubeconfigFile.Close()

		By("Complete Installation")
		utils_test.TestContext.CompleteInstallation(*cluster.ID)
		isSuccess := true
		_, err = utils_test.TestContext.AgentBMClient.Installer.V2CompleteInstallation(ctx, &installer.V2CompleteInstallationParams{
			ClusterID: *cluster.ID,
			CompletionParams: &models.CompletionParams{
				IsSuccess: &isSuccess,
			},
		})
		Expect(err).NotTo(HaveOccurred())

		By("Verify Cluster Metadata")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstalledReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterFailedCondition, hiveext.ClusterNotFailedReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterStoppedCondition, hiveext.ClusterStoppedCompletedReason)

		passwordSecretRef := getAgentClusterInstallCRD(ctx, kubeClient, installkey).Spec.ClusterMetadata.AdminPasswordSecretRef
		Expect(passwordSecretRef).NotTo(BeNil())
		passwordkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      passwordSecretRef.Name,
		}
		passwordSecret := getSecret(ctx, kubeClient, passwordkey)
		Expect(passwordSecret.Data["password"]).NotTo(BeNil())
		Expect(passwordSecret.Data["username"]).NotTo(BeNil())
		configSecretRef = getAgentClusterInstallCRD(ctx, kubeClient, installkey).Spec.ClusterMetadata.AdminKubeconfigSecretRef
		Expect(passwordSecretRef).NotTo(BeNil())
		configSecret = getSecret(ctx, kubeClient, configkey)
		Expect(configSecret.Data["kubeconfig"]).NotTo(BeNil())

		By("Check that Event URL is still valid")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.EventsURL
		}, "30s", "10s").Should(MatchRegexp(fmt.Sprintf("/v2/events.*cluster_id=%s", cluster.ID.String())))

		acicr = getAgentClusterInstallCRD(ctx, kubeClient, installkey)
		_, err = testEventUrl(acicr.Status.DebugInfo.EventsURL)
		Expect(err).To(BeNil())

		By("Check ACI Logs URL still exists")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.LogsURL
		}, "30s", "10s").ShouldNot(Equal(""))

		By("Check ACI DebugInfo state and stateinfo")
		Eventually(func() bool {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.State == models.ClusterStatusAddingHosts &&
				aci.Status.DebugInfo.StateInfo == clusterInstallStateInfo
		}, "1m", "10s").Should(BeTrue())

		By("Check Agent DebugInfo state and stateinfo")
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Status.DebugInfo.State == models.HostStatusInstalled &&
				agent.Status.DebugInfo.StateInfo == doneStateInfo
		}, "1m", "10s").Should(BeTrue())
	})

	It("Move Agent to another infraenv", func() {
		By("Create first cluster and infraenv")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		ips := hostutil.GenerateIPv4Addresses(2, utils_test.DefaultCIDRv4)
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", ips[0])
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}

		By("Check that Agent Event URL is valid")
		Eventually(func() string {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Status.DebugInfo.EventsURL
		}, "30s", "10s").Should(MatchRegexp(fmt.Sprintf("/v2/events.*host_id=%s", host.ID.String())))

		agent := getAgentCRD(ctx, kubeClient, key)
		_, err := testEventUrl(agent.Status.DebugInfo.EventsURL)
		Expect(err).To(BeNil())

		By("Create New Infraenv")
		secretRef := deployLocalObjectSecretIfNeeded(ctx, kubeClient)
		clusterDeploymentSpec2 := getDefaultClusterDeploymentSpec(secretRef)
		aciSNOSpec2 := getDefaultSNOAgentClusterInstallSpec(clusterDeploymentSpec2.ClusterName)
		infraEnvSpec2 := getDefaultInfraEnvSpec(secretRef, clusterDeploymentSpec2)
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec2)
		deployInfraEnvCRD(ctx, kubeClient, "infraenv2", infraEnvSpec2)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec2, clusterDeploymentSpec2.ClusterInstallRef.Name)

		firstAgentEventsURL := getAgentCRD(ctx, kubeClient, key).Status.DebugInfo.EventsURL

		By("Register Agent to new Infraenv")
		infraEnv2Key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      "infraenv2",
		}
		infraEnv2 := getInfraEnvFromDBByKubeKey(ctx, db, infraEnv2Key, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv2.ID.String())
		h := &utils_test.TestContext.RegisterHostByUUID(*infraEnv2.ID, *host.ID).Host
		utils_test.TestContext.GenerateEssentialHostSteps(ctx, h, "hostname2", ips[1])
		utils_test.TestContext.GenerateEssentialPrepareForInstallationSteps(ctx, h)

		By("Check Agent is updated with new ClusterDeployment")
		Eventually(func() string {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Spec.ClusterDeploymentName.Name
		}, "30s", "10s").Should(Equal(clusterDeploymentSpec2.ClusterName))

		By("Check Agent event URL has not changed")
		Eventually(func() string {
			agent := getAgentCRD(ctx, kubeClient, key)
			return agent.Status.DebugInfo.EventsURL
		}, "30s", "10s").Should(Equal(firstAgentEventsURL))

		By("Check host is removed from first backend cluster")
		Eventually(func() int {
			cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
			return len(cluster.Hosts)
		}, "30s", "10s").Should(Equal(0))

		By("Delete Original Clusterdeployment")
		clusterDeploymentCRD := getClusterDeploymentCRD(ctx, kubeClient, clusterKey)
		Expect(kubeClient.Delete(ctx, clusterDeploymentCRD)).ShouldNot(HaveOccurred())

		By("Check Agent still exists")
		getAgentCRD(ctx, kubeClient, key)
	})

	It("SNO deploy clusterDeployment delete while install", func() {
		By("Create cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")
		By("Approve Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		By("Wait for installing")

		Eventually(func() string {
			condition := controllers.FindStatusCondition(getAgentClusterInstallCRD(ctx, kubeClient, installkey).Status.Conditions, hiveext.ClusterCompletedCondition)
			if condition != nil {
				return condition.Message
			}
			return ""
		}, "2m", "2s").Should(HaveSuffix("Installation in progress"))

		By("Delete clusterDeployment")
		clusterDeploymentCRD := getClusterDeploymentCRD(ctx, kubeClient, clusterKey)
		Expect(kubeClient.Delete(ctx, clusterDeploymentCRD)).ShouldNot(HaveOccurred())

		By("Verify cluster record is deleted")
		Eventually(func() bool {
			_, err := common.GetClusterFromDBWhere(db, common.UseEagerLoading, common.SkipDeletedRecords, "kube_key_name = ? and kube_key_namespace = ?", clusterKey.Name, clusterKey.Namespace)
			return errors.Is(err, gorm.ErrRecordNotFound)
		}, "1m", "10s").Should(BeTrue())

	})

	It("None SNO deploy clusterDeployment full install and validate MetaData", func() {
		By("Create cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsPassingReason)
		}
		ips := hostutil.GenerateIPv4Addresses(3, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, hostname, ips[i])
			hosts = append(hosts, host)
		}
		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, host := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}

		By("Wait for installing")
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstallationInProgressReason)
		Eventually(func() bool {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
			for _, h := range c.Hosts {
				if !funk.ContainsString([]string{models.HostStatusInstalling}, swag.StringValue(h.Status)) {
					return false
				}
			}
			return true
		}, "1m", "2s").Should(BeTrue())

		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.InstalledCondition, v1beta1.InstallationInProgressReason)
		}

		for _, host := range hosts {
			utils_test.TestContext.UpdateProgress(*host.ID, *infraEnv.ID, models.HostStageDone)
		}

		By("Complete Installation")
		utils_test.TestContext.CompleteInstallation(*cluster.ID)
		isSuccess := true
		_, err := utils_test.TestContext.AgentBMClient.Installer.V2CompleteInstallation(ctx, &installer.V2CompleteInstallationParams{
			ClusterID: *cluster.ID,
			CompletionParams: &models.CompletionParams{
				IsSuccess: &isSuccess,
			},
		})
		Expect(err).NotTo(HaveOccurred())

		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstalledReason)

		By("Verify cluster transformed from day 1 to day 2")
		oldClusterID := cluster.ID
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstalledReason)
		cluster = getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		Expect(cluster.ID.String()).Should(Equal(oldClusterID.String()))
		Expect(*cluster.Kind).Should(Equal(models.ClusterKindAddHostsCluster))
		Expect(*cluster.Status).Should(Equal(models.ClusterStatusAddingHosts))

		By("Verify ClusterDeployment Agents were not deleted")
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(3))

		By("Verify Cluster Metadata")
		passwordSecretRef := getAgentClusterInstallCRD(ctx, kubeClient, installkey).Spec.ClusterMetadata.AdminPasswordSecretRef
		Expect(passwordSecretRef).NotTo(BeNil())
		passwordkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      passwordSecretRef.Name,
		}
		passwordSecret := getSecret(ctx, kubeClient, passwordkey)
		Expect(passwordSecret.Data["password"]).NotTo(BeNil())
		Expect(passwordSecret.Data["username"]).NotTo(BeNil())
		configSecretRef := getAgentClusterInstallCRD(ctx, kubeClient, installkey).Spec.ClusterMetadata.AdminKubeconfigSecretRef
		Expect(passwordSecretRef).NotTo(BeNil())
		configkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      configSecretRef.Name,
		}
		configSecret := getSecret(ctx, kubeClient, configkey)
		Expect(configSecret.Data["kubeconfig"]).NotTo(BeNil())
	})
	It("None SNO deploy clusterDeployment full install", func() {
		By("Create cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		hosts := make([]*models.Host, 0)
		ips := hostutil.GenerateIPv4Addresses(5, utils_test.DefaultCIDRv4)
		for i := 0; i < 3; i++ {
			hostname := fmt.Sprintf("h%d", i)
			host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, hostname, ips[i])
			hosts = append(hosts, host)
		}
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)
		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}
		By("Check ACI Logs URL is empty")
		// Should not show the URL since no logs yet to be collected
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.LogsURL
		}, "30s", "10s").Should(Equal(""))
		By("Approve Agents")
		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			Eventually(func() error {
				agent := getAgentCRD(ctx, kubeClient, hostkey)
				agent.Spec.Approved = true
				return kubeClient.Update(ctx, agent)
			}, "30s", "10s").Should(BeNil())
		}

		By("Wait for installing")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstallationInProgressReason)
		Eventually(func() bool {
			c := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
			for _, h := range c.Hosts {
				if !funk.ContainsString([]string{models.HostStatusInstalling}, swag.StringValue(h.Status)) {
					return false
				}
			}
			return true
		}, "1m", "2s").Should(BeTrue())

		By("Upload hosts logs during installation")
		for _, host := range hosts {
			utils_test.TestContext.UpdateProgress(*host.ID, *infraEnv.ID, models.HostStageDone)

			kubeconfigFile, err := os.Open("../test_kubeconfig")
			Expect(err).NotTo(HaveOccurred())
			_, err = utils_test.TestContext.AgentBMClient.Installer.V2UploadLogs(ctx, &installer.V2UploadLogsParams{ClusterID: *cluster.ID,
				InfraEnvID: infraEnv.ID, HostID: host.ID, LogsType: string(models.LogsTypeHost), Upfile: kubeconfigFile})
			Expect(err).NotTo(HaveOccurred())
			kubeconfigFile.Close()
		}

		By("Check ACI Logs URL exists")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.LogsURL
		}, "30s", "10s").ShouldNot(Equal(""))

		By("Upload cluster logs")
		kubeconfigFile, err1 := os.Open("../test_kubeconfig")
		Expect(err1).NotTo(HaveOccurred())
		_, err1 = utils_test.TestContext.AgentBMClient.Installer.V2UploadLogs(ctx, &installer.V2UploadLogsParams{ClusterID: *cluster.ID,
			InfraEnvID: infraEnv.ID, Upfile: kubeconfigFile, LogsType: string(models.LogsTypeController)})
		Expect(err1).NotTo(HaveOccurred())
		kubeconfigFile.Close()

		By("Check ACI Logs URL still exists")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.LogsURL
		}, "30s", "10s").ShouldNot(Equal(""))

		By("Ensure APIVIP exists in status")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.APIVIP
		}, "30s", "1s").Should(Equal(aciSpec.APIVIP))

		By("Ensure APIVIPs exist in status")
		Eventually(func() int {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return len(aci.Status.APIVIPs)
		}, "30s", "1s").ShouldNot(Equal(0))

		By("Ensure correct APIVIPs exist in status")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.APIVIPs[0]
		}, "30s", "1s").Should(Equal(aciSpec.APIVIP))

		By("Ensure IngressVIP exists in status")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.IngressVIP
		}, "30s", "1s").Should(Equal(aciSpec.IngressVIP))

		By("Ensure IngressVIPs exists in status")
		Eventually(func() int {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return len(aci.Status.IngressVIPs)
		}, "30s", "1s").ShouldNot(Equal(0))

		By("Ensure correct IngressVIPs exist in status")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.IngressVIPs[0]
		}, "30s", "1s").Should(Equal(aciSpec.IngressVIP))

		By("Complete Installation")
		utils_test.TestContext.CompleteInstallation(*cluster.ID)
		isSuccess := true
		_, err := utils_test.TestContext.AgentBMClient.Installer.V2CompleteInstallation(ctx, &installer.V2CompleteInstallationParams{
			ClusterID: *cluster.ID,
			CompletionParams: &models.CompletionParams{
				IsSuccess: &isSuccess,
			},
		})
		Expect(err).NotTo(HaveOccurred())
		By("Verify cluster transformed from day 1 to day 2")
		oldClusterID := cluster.ID
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterInstalledReason)
		cluster = getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		Expect(cluster.ID.String()).Should(Equal(oldClusterID.String()))
		Expect(*cluster.Kind).Should(Equal(models.ClusterKindAddHostsCluster))
		Expect(*cluster.Status).Should(Equal(models.ClusterStatusAddingHosts))

		By("Check that ACI Event URL is valid")
		Eventually(func() string {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.Status.DebugInfo.EventsURL
		}, "30s", "10s").Should(MatchRegexp(fmt.Sprintf("/v2/events.*cluster_id=%s", cluster.ID.String())))

		aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
		_, err = testEventUrl(aci.Status.DebugInfo.EventsURL)
		Expect(err).To(BeNil())

		By("Verify ClusterDeployment Agents were not deleted")

		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(3))

		By("Add Day 2 host")
		configureLocalAgentClient(infraEnv.ID.String())
		day2Host1 := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "firsthostnameday2", ips[3])
		utils_test.TestContext.GenerateApiVipPostStepReply(ctx, day2Host1, &cluster.Cluster, true)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[3], day2Host1)
		utils_test.TestContext.GenerateDomainResolution(ctx, day2Host1, clusterDeploymentSpec.ClusterName, "hive.example.com")

		By("Add a second Day 2 host")
		day2Host2 := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "secondhostnameday2", ips[4])
		utils_test.TestContext.GenerateApiVipPostStepReply(ctx, day2Host2, &cluster.Cluster, true)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[4], day2Host2)
		utils_test.TestContext.GenerateDomainResolution(ctx, day2Host2, clusterDeploymentSpec.ClusterName, "hive.example.com")

		By("Approve Day 2 agents")
		k1 := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      day2Host1.ID.String(),
		}
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, k1)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		k2 := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      day2Host2.ID.String(),
		}
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, k2)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		By("Verify Day 2 agents conditions")
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.InstalledCondition, v1beta1.InstallationInProgressReason)
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.RequirementsMetCondition, v1beta1.AgentAlreadyInstallingReason)
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.SpecSyncedCondition, v1beta1.SyncedOkReason)
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.ConnectedCondition, v1beta1.AgentConnectedReason)
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsPassingReason)
		checkAgentCondition(ctx, day2Host2.ID.String(), v1beta1.InstalledCondition, v1beta1.InstallationInProgressReason)
		checkAgentCondition(ctx, day2Host2.ID.String(), v1beta1.RequirementsMetCondition, v1beta1.AgentAlreadyInstallingReason)
		checkAgentCondition(ctx, day2Host2.ID.String(), v1beta1.SpecSyncedCondition, v1beta1.SyncedOkReason)
		checkAgentCondition(ctx, day2Host2.ID.String(), v1beta1.ConnectedCondition, v1beta1.AgentConnectedReason)
		checkAgentCondition(ctx, day2Host2.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsPassingReason)
	})

	It("deploy clusterDeployment with invalid machine cidr", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		aciSNOSpec.Networking.MachineNetwork = []hiveext.MachineNetworkEntry{{CIDR: "1.2.3.5/24"}}
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
	})

	It("deploy clusterDeployment without machine cidr", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		aciSNOSpec.Networking.MachineNetwork = []hiveext.MachineNetworkEntry{}
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
	})

	It("deploy clusterDeployment with invalid clusterImageSet", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		aciSpec.ImageSetRef.Name = "invalid"
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterBackendErrorReason)
	})

	It("deploy clusterDeployment with missing clusterImageSet", func() {
		// Remove ClusterImageSet that was created in the test setup
		imageSetKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      aciSpec.ImageSetRef.Name,
		}
		Expect(kubeClient.Delete(ctx, getClusterImageSetCRD(ctx, kubeClient, imageSetKey))).ShouldNot(HaveOccurred())
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterBackendErrorReason)

		// Create ClusterImageSet
		deployClusterImageSetCRD(ctx, kubeClient, aciSpec.ImageSetRef)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)
	})

	It("Delete clusterDeployment and validate deletion of ACI", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		Eventually(func() bool {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.ObjectMeta.OwnerReferences != nil
		}, "30s", "10s").Should(Equal(true))

		clusterDeploymentCRD := getClusterDeploymentCRD(ctx, kubeClient, clusterKey)
		Expect(kubeClient.Delete(ctx, clusterDeploymentCRD)).ShouldNot(HaveOccurred())

		Eventually(func() bool {
			aci := &hiveext.AgentClusterInstall{}
			err := kubeClient.Get(ctx, installkey, aci)
			return apierrors.IsNotFound(err)
		}, "30s", "10s").Should(Equal(true))
	})

	It("deploy agentClusterInstall with manifest reference with bad manifest and then fixing it ", func() {
		By("Create cluster")
		ref := &corev1.LocalObjectReference{Name: "cluster-install-config"}
		aciSNOSpec.ManifestsConfigMapRef = ref
		content := `apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: master
  name: 99-openshift-machineconfig-master-kargs
spec:
  kernelArguments:
    - 'loglevel=7'`

		By("Start installation without config map")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")
		By("Approve Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterReadyReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterBackendErrorReason)

		By("Deploy bad config map")
		data := map[string]string{"test.yaml": content, "test.dc": "test"}
		cm := deployOrUpdateConfigMap(ctx, kubeClient, ref.Name, data)
		defer func() {
			_ = kubeClient.Delete(ctx, cm)
		}()

		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterReadyReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterInputErrorReason)

		By("Fixing configmap and expecting installation to start")
		// adding sleep to be sure all reconciles will finish, will test that requeue worked as expected
		time.Sleep(30 * time.Second)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterReadyReason)

		data = map[string]string{"test.yaml": content, "test2.yaml": content}
		deployOrUpdateConfigMap(ctx, kubeClient, ref.Name, data)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
	})

	It("deploy agentClusterInstall with multiple manifest references (in invalid format and then fix it)", func() {
		By("Create cluster")
		configMapName1 := "cluster-install-config-1"
		configMapName2 := "cluster-install-config-2"
		refs := []hiveext.ManifestsConfigMapReference{
			{Name: configMapName1},
			{Name: configMapName2},
		}
		aciSNOSpec.ManifestsConfigMapRefs = refs
		content := `apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: master
  name: 99-openshift-machineconfig-master-kargs
spec:
  kernelArguments:
    - 'loglevel=7'`

		By("Start installation without config map")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")
		By("Approve Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterReadyReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterBackendErrorReason)

		By("Deploy bad config map")
		data1 := map[string]string{"test1.yaml": content, "test.dc.1": "test"}
		data2 := map[string]string{"test2.yaml": content, "test.dc.2": "test"}
		cm1 := deployOrUpdateConfigMap(ctx, kubeClient, refs[0].Name, data1)
		defer func() {
			_ = kubeClient.Delete(ctx, cm1)
		}()
		cm2 := deployOrUpdateConfigMap(ctx, kubeClient, refs[1].Name, data2)
		defer func() {
			_ = kubeClient.Delete(ctx, cm2)
		}()

		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterReadyReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterInputErrorReason)

		By("Fixing configmap and expecting installation to start")
		// adding sleep to be sure all reconciles will finish, will test that requeue worked as expected
		time.Sleep(30 * time.Second)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterReadyReason)

		deployOrUpdateConfigMap(ctx, kubeClient, refs[0].Name, map[string]string{"test1.yaml": content})
		deployOrUpdateConfigMap(ctx, kubeClient, refs[1].Name, map[string]string{"test2.yaml": content})
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
	})

	It("ConfigMap delete and recreate triggers re-validation of custom manifests", func() {
		By("Create SNO cluster with Cilium network type, ConfigMap ref, and hold installation")
		configMapName := "cni-manifests"
		aciSNOSpec.Networking.NetworkType = models.ClusterNetworkTypeCilium
		aciSNOSpec.ManifestsConfigMapRefs = []hiveext.ManifestsConfigMapReference{{Name: configMapName}}
		aciSNOSpec.HoldInstallation = true

		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], host)
		key := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}
		utils_test.TestContext.GenerateDomainResolution(ctx, host, clusterDeploymentSpec.ClusterName, "hive.example.com")
		By("Approve Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, key)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}

		By("Without ConfigMap, validation should fail for custom manifests")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsFailingReason)

		By("Create ConfigMap with manifest data — cluster should become ready (held)")
		content := `apiVersion: v1
kind: Namespace
metadata:
  name: cilium`
		cm := deployOrUpdateConfigMap(ctx, kubeClient, configMapName, map[string]string{"cilium-ns.yaml": content})
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterReadyReason)

		By("Delete ConfigMap — validation should fail again")
		Expect(kubeClient.Delete(ctx, cm)).To(BeNil())
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsFailingReason)

		By("Recreate ConfigMap — cluster should become ready again")
		cm = deployOrUpdateConfigMap(ctx, kubeClient, configMapName, map[string]string{"cilium-ns.yaml": content})
		defer func() {
			_ = kubeClient.Delete(ctx, cm)
		}()
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterReadyReason)
	})

	It("delete agent and validate host deregistration", func() {
		By("Deploy SNO cluster")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterNotReadyReason)
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		By("Validate no hosts currently belong to the cluster and clusterDeployment")
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(0))

		Eventually(func() int {
			return len(getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout).Hosts)
		}, "2m", "2s").Should(Equal(0))

		By("Register a Host and validate that an agent CR was created")
		configureLocalAgentClient(infraEnv.ID.String())
		utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(1))

		By("Validate that the backend reflects single host belong to the cluster")
		Eventually(func() int {
			return len(getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout).Hosts)
		}, "2m", "2s").Should(Equal(1))

		By("Add skip-spoke-cleanup annotiaion")
		Eventually(func() error {
			agent := getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items[0]
			annotations := agent.GetAnnotations()
			annotations[controllers.AgentSkipSpokeCleanupAnnotation] = "true"
			agent.SetAnnotations(annotations)
			return kubeClient.Update(ctx, &agent)
		}, "2m", "2s").Should(BeNil())

		By("Delete agent CR and validate")
		agent := getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items[0]
		Expect(kubeClient.Delete(ctx, &agent)).To(BeNil())
		Eventually(func() int {
			return len(getClusterDeploymentAgents(ctx, kubeClient, clusterKey).Items)
		}, "2m", "2s").Should(Equal(0))

		By("Validate that the backend reflects that no hosts belong to the cluster")
		Eventually(func() int {
			return len(getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout).Hosts)
		}, "2m", "2s").Should(Equal(0))
	})

	It("Verify garbage collector inactive cluster deregistration isn't triggered for clusters created via ClusterDeployment", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}

		By("Update cluster's updated_at attribute to become eligible for deregistration due to inactivity")
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		db.Model(&cluster).UpdateColumn("updated_at", time.Now().AddDate(-1, 0, 0))

		By("Verify no event for deregistering the cluster was emitted")
		msg := "Cluster is deregistered"
		Consistently(func() []*common.Event {
			cluster = getClusterFromDB(ctx, kubeClient, db, clusterKey, 1)
			eventsHandler := events.New(db, nil, nil, logrus.New())
			response, err := eventsHandler.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(cluster.ID, nil, nil))
			Expect(err).NotTo(HaveOccurred())
			events := response.GetEvents()
			return events
		}, "15s", "5s").ShouldNot(ContainElement(eventMatcher{event: &common.Event{Event: models.Event{Message: &msg, ClusterID: cluster.ID}}}))
	})

	It("Verify garbage collector deletes unregistered cluster for clusters created via ClusterDeployment", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)

		By("Delete clusterdeployment to deregister the cluster")
		Expect(kubeClient.Delete(ctx, getAgentClusterInstallCRD(ctx, kubeClient, installkey))).ShouldNot(HaveOccurred())
		Expect(kubeClient.Delete(ctx, getClusterDeploymentCRD(ctx, kubeClient, clusterKey))).ShouldNot(HaveOccurred())

		By("Verify cluster record remains in the DB")
		Consistently(func() error {
			_, err := common.GetClusterFromDBWhere(db, common.UseEagerLoading, common.IncludeDeletedRecords, "kube_key_name = ? and kube_key_namespace = ?", clusterKey.Name, clusterKey.Namespace)
			return err
		}, "15s", "5s").ShouldNot(HaveOccurred())

		By("Update cluster's deleted_at attribute to become eligible for permanent removal")
		db.Unscoped().Where("id = ?", cluster.ID.String()).Model(&cluster).UpdateColumn("deleted_at", time.Now().AddDate(-1, 0, 0))

		By("Fetch cluster to make sure it was permanently removed by the garbage collector")
		Eventually(func() error {
			_, err := common.GetClusterFromDBWhere(db, common.UseEagerLoading, common.IncludeDeletedRecords, "kube_key_name = ? and kube_key_namespace = ?", clusterKey.Name, clusterKey.Namespace)
			return err
		}, "1m", "10s").Should(HaveOccurred())
	})

	It("deploy AgentClusterInstall with missing ClusterDeployment", func() {
		By("Create AgentClusterInstall")
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		By("Verify InputError")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterInputErrorReason)

		By("Create ClusterDeployment")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)

		By("Verify SyncOK")
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)
		checkAgentClusterInstallConditionConsistency(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)
	})

	It("import installed cluster", func() {
		By("deploy installed cluster deployment")
		clusterDeploymentSpec.Installed = true
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		By("deploy agent cluster install")
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("check ACI conditions")
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterStoppedCompletedReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsPassingReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterFailedCondition, hiveext.ClusterNotFailedReason)
	})

	It("import installed cluster - platform=Nutanix", func() {
		By("deploy installed cluster deployment")
		clusterDeploymentSpec.Installed = true
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		By("deploy agent cluster install")

		aciSpec.PlatformType = hiveext.NutanixPlatformType
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("check ACI conditions")
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterStoppedCompletedReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsPassingReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterFailedCondition, hiveext.ClusterNotFailedReason)
	})

	It("import installed cluster - platform=VSphere", func() {
		By("deploy installed cluster deployment")
		clusterDeploymentSpec.Installed = true
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		By("deploy agent cluster install")

		aciSpec.PlatformType = hiveext.VSpherePlatformType
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("check ACI conditions")
		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterSyncedOkReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterCompletedCondition, hiveext.ClusterStoppedCompletedReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterRequirementsMetCondition, hiveext.ClusterAlreadyInstallingReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterValidatedCondition, hiveext.ClusterValidationsPassingReason)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterFailedCondition, hiveext.ClusterNotFailedReason)
	})

	It("Fail Create ACI with UserManagedNetworking true and cluster VIPs", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.Networking.UserManagedNetworking = swag.Bool(true)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		Eventually(func() bool {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.ObjectMeta.OwnerReferences != nil
		}, "30s", "10s").Should(Equal(true))

		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterInputErrorReason)
		condition := controllers.FindStatusCondition(getAgentClusterInstallCRD(ctx, kubeClient, installkey).Status.Conditions,
			hiveext.ClusterSpecSyncedCondition)
		Expect(condition.Message).To(ContainSubstring("API VIPs cannot be set with User Managed Networking"))
	})

	It("Fail Update ACI with UserManagedNetworking true when VIPs were already set", func() {
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		aciSpec = getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.Networking.UserManagedNetworking = swag.Bool(false)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		installkey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterInstallRef.Name,
		}
		Eventually(func() bool {
			aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
			return aci.ObjectMeta.OwnerReferences != nil
		}, "30s", "10s").Should(Equal(true))

		aci := getAgentClusterInstallCRD(ctx, kubeClient, installkey)
		aci.Spec.Networking.UserManagedNetworking = swag.Bool(true)
		updateAgentClusterInstallCRD(ctx, kubeClient, installkey, &aci.Spec)
		checkAgentClusterInstallCondition(ctx, installkey, hiveext.ClusterSpecSyncedCondition, hiveext.ClusterInputErrorReason)
		condition := controllers.FindStatusCondition(getAgentClusterInstallCRD(ctx, kubeClient, installkey).Status.Conditions,
			hiveext.ClusterSpecSyncedCondition)
		Expect(condition.Message).To(ContainSubstring("User Managed Networking cannot be set with API VIP"))
	})

	It("updating infraenv OSImageVersion updates the image URL", func() {
		initialVersion := common.TestVersion().Oldest().Version()
		updatedVersion := common.TestVersion().Version()
		if initialVersion == updatedVersion {
			Skip("requires at least two distinct OCP versions")
		}

		infraEnvSpec.ClusterRef = nil
		infraEnvSpec.OSImageVersion = initialVersion
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		var url string
		Eventually(func() string {
			url = getInfraEnvCRD(ctx, kubeClient, infraNsName).Status.ISODownloadURL
			return url
		}, "15s", "1s").Should(Not(BeEmpty()))

		Eventually(func() error {
			infraEnv := getInfraEnvCRD(ctx, kubeClient, infraNsName)
			infraEnv.Spec.OSImageVersion = updatedVersion
			return kubeClient.Update(ctx, infraEnv)
		}, "1m", "20s").Should(BeNil())

		var newURL string
		Eventually(func() string {
			newURL = getInfraEnvCRD(ctx, kubeClient, infraNsName).Status.ISODownloadURL
			return newURL
		}, "15s", "1s").Should(Not(Equal(url)))

		updatedInfraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraNsName, waitForReconcileTimeout)
		Expect(updatedInfraEnv.OpenshiftVersion).To(Equal(updatedVersion))
	})

	It("deploying cluster with 4 masters and 1 worker (non-standard HA)", func() {
		builder := common.TestVersion().GreaterThanOrEqual(common.MinimumVersionForNonStandardHAOCPControlPlane)
		nonStdHAVersion, ok := builder.TryVersion()
		if !ok {
			Skip("no version >= " + common.MinimumVersionForNonStandardHAOCPControlPlane + " available")
		}
		// Temporary imageSet entry; default map lacks a version-specific entry for this test
		nonStdHAImageSetName := "openshift-v" + nonStdHAVersion + "-nonstdha"
		imageSetsData[nonStdHAImageSetName] = builder.ReleaseImageURL()
		defer delete(imageSetsData, nonStdHAImageSetName)
		clusterImageSetReference := hivev1.ClusterImageSetReference{
			Name: nonStdHAImageSetName,
		}
		deployClusterImageSetCRD(ctx, kubeClient, &clusterImageSetReference)

		By("Deploy cluster deployment")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)

		By("Deploy agent cluster install")
		aciSpec := getDefaultAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		aciSpec.ProvisionRequirements.ControlPlaneAgents = 4
		aciSpec.ProvisionRequirements.WorkerAgents = 1
		aciSpec.ImageSetRef = &clusterImageSetReference
		aciSpec.Networking.NetworkType = models.ClusterCreateParamsNetworkTypeOVNKubernetes
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		Eventually(func() *common.Cluster {
			cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
			return cluster
		}, "15s", "1s").Should(Not(BeNil()))

		By("Deploy infraenv")
		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		Eventually(func() string {
			url := getInfraEnvCRD(ctx, kubeClient, infraEnvKey).Status.ISODownloadURL
			return url
		}, "30s", "3s").Should(Not(BeEmpty()))

		By("Register hosts")
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		Expect(infraEnv).ToNot(BeNil())

		configureLocalAgentClient(infraEnv.ID.String())
		ips := hostutil.GenerateIPv4Addresses(5, utils_test.DefaultCIDRv4)
		hosts := make([]*models.Host, 0)

		for i := 0; i < 5; i++ {
			hostname := fmt.Sprintf("h%d", i)
			hosts = append(hosts, utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, hostname, ips[i]))
		}

		for _, host := range hosts {
			checkAgentCondition(ctx, host.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsFailingReason)
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			agent := getAgentCRD(ctx, kubeClient, hostkey)
			Expect(agent.Status.ValidationsInfo).ToNot(BeNil())
		}

		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], hosts...)

		for _, h := range hosts {
			utils_test.TestContext.GenerateDomainResolution(ctx, h, clusterDeploymentSpec.ClusterName, "hive.example.com")
		}

		// approving the agents so the infraenv could be deregistered successfully
		By("Wait for agent roles and approve")
		masterCount := 0
		workerCount := 0

		for _, host := range hosts {
			hostkey := types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}

			var agent *v1beta1.Agent
			Eventually(func() bool {
				agent = getAgentCRD(ctx, kubeClient, hostkey)
				if agent == nil {
					return false
				}

				if agent.Status.Role == models.HostRoleAutoAssign {
					return false
				}

				return true
			}, "30s", "10s").Should(BeTrue())

			if agent.Status.Role == models.HostRoleMaster {
				masterCount++
			}

			if agent.Status.Role == models.HostRoleWorker {
				workerCount++
			}

			Eventually(func() error {
				latestAgent := getAgentCRD(ctx, kubeClient, hostkey)
				if latestAgent == nil {
					return fmt.Errorf("failed to get agent %s", host.ID.String())
				}
				if latestAgent.Spec.Approved {
					return nil
				}
				latestAgent.Spec.Approved = true
				return kubeClient.Update(ctx, latestAgent)
			}, "30s", "10s").Should(BeNil())
		}

		Expect(masterCount).To(Equal(4))
		Expect(workerCount).To(Equal(1))
	})
})

var _ = Describe("bmac reconcile flow", func() {
	if !Options.EnableKubeAPI {
		return
	}

	ctx := context.Background()

	var (
		bmh         *metal3_v1alpha1.BareMetalHost
		bmhNsName   types.NamespacedName
		agentNsName types.NamespacedName
		infraNsName types.NamespacedName
		db          *gorm.DB
	)

	BeforeEach(func() {
		db = utils_test.TestContext.GetDB()
		secretRef := deployLocalObjectSecretIfNeeded(ctx, kubeClient)
		clusterDeploymentSpec := getDefaultClusterDeploymentSpec(secretRef)
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		snoAciSpec := getDefaultSNOAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		deployClusterImageSetCRD(ctx, kubeClient, snoAciSpec.ImageSetRef)
		deployAgentClusterInstallCRD(ctx, kubeClient, snoAciSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		infraNsName = types.NamespacedName{
			Name:      "infraenv",
			Namespace: Options.Namespace,
		}
		infraEnvSpec := getDefaultInfraEnvSpec(secretRef, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

		infraEnvKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      infraNsName.Name,
		}
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
		configureLocalAgentClient(infraEnv.ID.String())
		host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)
		agentNsName = types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      host.ID.String(),
		}

		bmhSpec := metal3_v1alpha1.BareMetalHostSpec{HardwareProfile: "empty"}
		deployBMHCRD(ctx, kubeClient, host.ID.String(), &bmhSpec)
		bmhNsName = types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      createBMHCRDNameFromID(host.ID.String()),
		}
	})

	Context("sno reconcile flow", func() {
		It("reconciles the infraenv", func() {
			bmh = getBmhCRD(ctx, kubeClient, bmhNsName)
			bmh.Spec.BootMACAddress = getAgentMac(ctx, kubeClient, agentNsName)
			bmh.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			Expect(kubeClient.Update(ctx, bmh)).ToNot(HaveOccurred())

			Eventually(func() bool {
				bmh = getBmhCRD(ctx, kubeClient, bmhNsName)
				return bmh.Spec.Image != nil && bmh.Spec.Image.URL != ""
			}, "90s", "10s").Should(Equal(true))

			Expect(bmh.Spec.AutomatedCleaningMode).To(Equal(metal3_v1alpha1.CleaningModeDisabled))
			Expect(bmh.ObjectMeta.Annotations).To(HaveKey(controllers.BMH_INSPECT_ANNOTATION))
			Expect(bmh.ObjectMeta.Annotations[controllers.BMH_INSPECT_ANNOTATION]).To(Equal("disabled"))
		})

		It("reconciles the agent", func() {
			bmh = getBmhCRD(ctx, kubeClient, bmhNsName)
			bmh.Spec.BootMACAddress = getAgentMac(ctx, kubeClient, agentNsName)
			bmh.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			Expect(kubeClient.Update(ctx, bmh)).ToNot(HaveOccurred())

			Eventually(func() bool {
				// expect bmh hardware annotation to be set
				bmh = getBmhCRD(ctx, kubeClient, bmhNsName)
				if bmh.ObjectMeta.Annotations == nil || bmh.ObjectMeta.Annotations[controllers.BMH_HARDWARE_DETAILS_ANNOTATION] == "" {
					return false
				}
				// expect agent bmh reference to be set
				agent := getAgentCRD(ctx, kubeClient, agentNsName)
				if agent.Labels == nil || agent.Labels[controllers.AGENT_BMH_LABEL] != bmh.Name {
					return false
				}
				return true
			}, "90s", "10s").Should(Equal(true))
		})
		It("reconcile bmh cluster deployment", func() {
			const (
				clusterNamespace = "cluster-namespace"
				clusterName      = "cluster-name"
			)
			// Infraenv needs to have no cluster reference before we run this test
			// otherwise the label will not be applied.
			By("Clear cluster reference on infraenv")
			infraEnv := getInfraEnvCRD(ctx, kubeClient, types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      infraNsName.Name,
			})
			infraEnv.Spec.ClusterRef = nil
			Expect(kubeClient.Update(ctx, infraEnv)).ToNot(HaveOccurred())

			By("Set cluster reference annotation on BMH")
			bmh = getBmhCRD(ctx, kubeClient, bmhNsName)
			bmh.Spec.BootMACAddress = getAgentMac(ctx, kubeClient, agentNsName)
			bmh.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			if bmh.ObjectMeta.Annotations == nil {
				bmh.ObjectMeta.Annotations = make(map[string]string)
				bmh.ObjectMeta.Annotations[controllers.BMH_CLUSTER_REFERENCE] = fmt.Sprintf(`%s/%s`, clusterNamespace, clusterName)
			}
			Expect(kubeClient.Update(ctx, bmh)).ToNot(HaveOccurred())

			Eventually(func() bool {
				// expect agent cluster reference to be set
				agent := getAgentCRD(ctx, kubeClient, agentNsName)
				return reflect.DeepEqual(agent.Spec.ClusterDeploymentName, &v1beta1.ClusterReference{
					Name:      clusterName,
					Namespace: clusterNamespace,
				})
			}, "90s", "10s").Should(Equal(true))

			By("Clear cluster reference annotation on BMH")
			bmh = getBmhCRD(ctx, kubeClient, bmhNsName)
			if bmh.ObjectMeta.Annotations != nil {
				bmh.ObjectMeta.Annotations[controllers.BMH_CLUSTER_REFERENCE] = ""
			}
			Expect(kubeClient.Update(ctx, bmh)).ToNot(HaveOccurred())

			Eventually(func() bool {
				// expect agent cluster reference to be set
				agent := getAgentCRD(ctx, kubeClient, agentNsName)
				return agent.Spec.ClusterDeploymentName == nil
			}, "90s", "10s").Should(Equal(true))
		})
	})
})

var _ = PDescribe("PreprovisioningImage reconcile flow", func() { // Disabled until MGMT-20104 is resolved
	if !Options.EnableKubeAPI {
		return
	}
	ctx := context.Background()

	var (
		db *gorm.DB
	)

	BeforeEach(func() {
		db = utils_test.TestContext.GetDB()
	})

	It("will correctly set the image url after an invalid infraenv is corrected", func() {
		infraNsName := types.NamespacedName{
			Name:      "infraenv",
			Namespace: Options.Namespace,
		}
		infraEnv := &v1beta1.InfraEnv{
			TypeMeta: metav1.TypeMeta{
				Kind:       "InfraEnv",
				APIVersion: getAPIVersion(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   Options.Namespace,
				Name:        infraNsName.Name,
				Annotations: map[string]string{controllers.EnableIronicAgentAnnotation: "true"},
			},
			Spec: v1beta1.InfraEnvSpec{
				PullSecretRef:    deployLocalObjectSecretIfNeeded(ctx, kubeClient),
				SSHAuthorizedKey: "invalid",
			},
		}
		Expect(kubeClient.Create(ctx, infraEnv)).To(Succeed())

		ppiNsName := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      "test-image",
		}
		ppi := &metal3_v1alpha1.PreprovisioningImage{
			TypeMeta: metav1.TypeMeta{
				Kind:       "PreprovisioningImage",
				APIVersion: "metal3.io/v1alpha1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: Options.Namespace,
				Name:      ppiNsName.Name,
				Labels:    map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name},
			},
			Spec: metal3_v1alpha1.PreprovisioningImageSpec{
				AcceptFormats: []metal3_v1alpha1.ImageFormat{
					metal3_v1alpha1.ImageFormatISO,
				},
			},
		}
		Expect(kubeClient.Create(ctx, ppi)).To(Succeed())

		// check for not created condition
		Eventually(func() bool {
			ppi = getPPICRD(ctx, kubeClient, ppiNsName)
			readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
			if readyCondition != nil &&
				readyCondition.Status == metav1.ConditionFalse &&
				readyCondition.Message == "Waiting for InfraEnv image to be created" {
				return true
			}
			return false
		}, "30s", "5s").Should(Equal(true))

		// correct public key
		Eventually(func() error {
			infraEnv := getInfraEnvCRD(ctx, kubeClient, infraNsName)
			infraEnv.Spec.SSHAuthorizedKey = utils_test.SshPublicKey
			return kubeClient.Update(ctx, infraEnv)
		}, "30s", "5s").Should(Succeed())

		// ensure image gets set
		Eventually(func() bool {
			ppi = getPPICRD(ctx, kubeClient, ppiNsName)
			readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
			if readyCondition == nil {
				return false
			}
			return readyCondition.Status == metav1.ConditionTrue
		}, "120s", "10s").Should(Equal(true))
		ppi = getPPICRD(ctx, kubeClient, ppiNsName)
		infraEnvURL := getInfraEnvFromDBByKubeKey(ctx, db, infraNsName, waitForReconcileTimeout).DownloadURL
		Expect(ppi.Status.ImageUrl).To(Equal(infraEnvURL))
	})

	Context("PPI with infraEnv label", func() {

		var (
			ppi         *metal3_v1alpha1.PreprovisioningImage
			ppiNsName   types.NamespacedName
			infraNsName types.NamespacedName
			infraEnvKey types.NamespacedName
			db          *gorm.DB
		)

		BeforeEach(func() {
			secretRef := deployLocalObjectSecretIfNeeded(ctx, kubeClient)
			clusterDeploymentSpec := getDefaultClusterDeploymentSpec(secretRef)
			deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
			snoSpec := getDefaultSNOAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
			deployAgentClusterInstallCRD(ctx, kubeClient, snoSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
			deployClusterImageSetCRD(ctx, kubeClient, snoSpec.ImageSetRef)

			infraNsName = types.NamespacedName{
				Name:      "infraenv",
				Namespace: Options.Namespace,
			}
			infraEnvSpec := getDefaultInfraEnvSpec(secretRef, clusterDeploymentSpec)
			deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)

			infraEnvKey = types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      infraNsName.Name,
			}
			infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
			configureLocalAgentClient(infraEnv.ID.String())
			host := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "hostname1", utils_test.DefaultCIDRv4)

			ppiSpec := metal3_v1alpha1.PreprovisioningImageSpec{AcceptFormats: []metal3_v1alpha1.ImageFormat{metal3_v1alpha1.ImageFormatISO}}
			deployPPICRD(ctx, kubeClient, host.ID.String(), &ppiSpec)
			ppiNsName = types.NamespacedName{
				Namespace: Options.Namespace,
				Name:      host.ID.String(),
			}
			db = utils_test.TestContext.GetDB()
		})

		It("should trigger an infraenv update", func() {
			ppi = getPPICRD(ctx, kubeClient, ppiNsName)
			ppi.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			Expect(kubeClient.Update(ctx, ppi)).ToNot(HaveOccurred())

			Eventually(func() bool {
				infraEnv := getInfraEnvCRD(ctx, kubeClient, infraNsName)
				value, ok := infraEnv.GetAnnotations()[controllers.EnableIronicAgentAnnotation]
				if !ok {
					return false
				}
				return value == "true"
			}, "30s", "10s").Should(Equal(true))
			infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
			Expect(infraEnv.InternalIgnitionConfigOverride).Should(ContainSubstring("ironic-agent.service"))

			By("updates the ignition when an ironic agent override image is specified")
			overrideImage := "example.com/ironic/agent:latest"
			Expect(infraEnv.InternalIgnitionConfigOverride).ShouldNot(ContainSubstring(overrideImage))
			Eventually(func() error {
				infraEnv := getInfraEnvCRD(ctx, kubeClient, infraNsName)
				infraEnv.ObjectMeta.Annotations["infraenv.agent-install.openshift.io/ironic-agent-image-override"] = overrideImage
				return kubeClient.Update(ctx, infraEnv)
			}, "30s", "5s").Should(Succeed())
			Eventually(func() string {
				return getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout).InternalIgnitionConfigOverride
			}, "30s", "5s").Should(ContainSubstring(overrideImage))
		})
		It("should get ImageUrl from the infraEnv", func() {
			ppi = getPPICRD(ctx, kubeClient, ppiNsName)
			ppi.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			Expect(kubeClient.Update(ctx, ppi)).ToNot(HaveOccurred())

			Eventually(func() bool {
				ppi = getPPICRD(ctx, kubeClient, ppiNsName)
				readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
				if readyCondition == nil {
					return false
				}
				return readyCondition.Status == metav1.ConditionTrue
			}, "120s", "10s").Should(Equal(true))
			ppi = getPPICRD(ctx, kubeClient, ppiNsName)
			infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraEnvKey, waitForReconcileTimeout)
			Expect(ppi.Status.ImageUrl).To(Equal(infraEnv.DownloadURL))
			readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageReady))
			Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
		})
		It("and unsupported image format should have error condition set to true", func() {
			ppi = getPPICRD(ctx, kubeClient, ppiNsName)
			ppi.Spec.AcceptFormats = []metal3_v1alpha1.ImageFormat{metal3_v1alpha1.ImageFormatInitRD}
			ppi.SetLabels(map[string]string{controllers.BMH_INFRA_ENV_LABEL: infraNsName.Name})
			Expect(kubeClient.Update(ctx, ppi)).ToNot(HaveOccurred())

			// Wait for error condition status to be true
			Eventually(func() bool {
				ppi = getPPICRD(ctx, kubeClient, ppiNsName)
				log.Info(ppi)
				readyCondition := meta.FindStatusCondition(ppi.Status.Conditions, string(metal3_v1alpha1.ConditionImageError))
				if readyCondition == nil {
					return false
				}
				return readyCondition.Status == metav1.ConditionTrue
			}, "30s", "10s").Should(Equal(true))
		})
	})
})

var _ = Describe("restore Host by Agent flow", func() {
	if !Options.EnableKubeAPI {
		return
	}

	ctx := context.Background()

	var (
		clusterDeploymentSpec *hivev1.ClusterDeploymentSpec
		infraEnvSpec          *v1beta1.InfraEnvSpec
		agentSpec             *v1beta1.AgentSpec
		infraNsName           types.NamespacedName
		agentNsName           types.NamespacedName
		clusterNsName         types.NamespacedName
		aciSNOSpec            *hiveext.AgentClusterInstallSpec
		secretRef             *corev1.LocalObjectReference
		db                    *gorm.DB
	)

	BeforeEach(func() {
		db = utils_test.TestContext.GetDB()
		secretRef = deployLocalObjectSecretIfNeeded(ctx, kubeClient)
		clusterDeploymentSpec = getDefaultClusterDeploymentSpec(secretRef)
		aciSNOSpec = getDefaultSNOAgentClusterInstallSpec(clusterDeploymentSpec.ClusterName)
		infraEnvSpec = getDefaultInfraEnvSpec(secretRef, clusterDeploymentSpec)
		agentSpec = getDefaultAgentSpec(clusterDeploymentSpec, models.HostRoleMaster)
		deployClusterImageSetCRD(ctx, kubeClient, aciSNOSpec.ImageSetRef)

		clusterNsName = types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		infraNsName = types.NamespacedName{
			Name:      "infraenv" + randomNameSuffix(),
			Namespace: Options.Namespace,
		}
		agentNsName = types.NamespacedName{
			Name:      "agent" + randomNameSuffix(),
			Namespace: Options.Namespace,
		}
	})

	It("Should restore a bound Host if missing", func() {
		By("Create an Agent without an associated Host")
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraNsName, waitForReconcileTimeout)
		deployAgentCRD(ctx, kubeClient, agentNsName.Name, agentSpec, infraNsName, models.HostStatusInstalled)
		configureLocalAgentClient(infraEnv.ID.String())

		By("Wait for the Host to get restored")
		Eventually(func() bool {
			host := GetHostByKubeKey(ctx, db, agentNsName, waitForReconcileTimeout)
			agent := getAgentCRD(ctx, kubeClient, agentNsName)
			cluster := getClusterFromDB(ctx, kubeClient, db, clusterNsName, waitForReconcileTimeout)
			Expect(host.RegisteredAt).To(Equal(strfmt.DateTime(agent.CreationTimestamp.Time)))
			Expect(host.CheckedInAt).To(Equal(strfmt.DateTime(agent.CreationTimestamp.Time)))
			Expect(host.Role).To(Equal(agent.Spec.Role))
			Expect(host.SuggestedRole).To(Equal(agent.Spec.Role))
			Expect(host.Status).To(Equal(swag.String(models.HostStatusInstalled)))
			Expect(host.ClusterID).To(Equal(cluster.ID))
			Expect(host.InfraEnvID).To(Equal(*infraEnv.ID))
			return true
		}, "30s", "1s").Should(BeTrue())
	})

	It("Should restore an unbound Host if missing", func() {
		By("Create an Agent without an associated Host")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraNsName, waitForReconcileTimeout)
		agentSpec.ClusterDeploymentName = nil
		deployAgentCRD(ctx, kubeClient, agentNsName.Name, agentSpec, infraNsName, models.HostStatusInstalled)
		configureLocalAgentClient(infraEnv.ID.String())

		By("Wait for the Host to get restored")
		Eventually(func() bool {
			host := GetHostByKubeKey(ctx, db, agentNsName, waitForReconcileTimeout)
			agent := getAgentCRD(ctx, kubeClient, agentNsName)
			Expect(host.RegisteredAt).To(Equal(strfmt.DateTime(agent.CreationTimestamp.Time)))
			Expect(host.CheckedInAt).To(Equal(strfmt.DateTime(agent.CreationTimestamp.Time)))
			Expect(host.Role).To(Equal(agent.Spec.Role))
			Expect(host.SuggestedRole).To(Equal(agent.Spec.Role))
			Expect(host.Status).To(Equal(swag.String(models.HostStatusInstalled)))
			Expect(host.InfraEnvID).To(Equal(*infraEnv.ID))
			Expect(host.ClusterID).To(BeNil())
			return true
		}, "30s", "1s").Should(BeTrue())
	})

	It("Should be able to bind a restored unbound host to an installed cluster", func() {
		By("Create an Agent without an associated Host")
		infraEnvSpec.ClusterRef = nil
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraNsName, waitForReconcileTimeout)
		agentSpec.ClusterDeploymentName = nil
		deployAgentCRD(ctx, kubeClient, agentNsName.Name, agentSpec, infraNsName, models.HostStatusKnownUnbound)
		configureLocalAgentClient(infraEnv.ID.String())

		By("Wait for the Host to get restored")
		Eventually(func() bool {
			host := GetHostByKubeKey(ctx, db, agentNsName, waitForReconcileTimeout)
			agent := getAgentCRD(ctx, kubeClient, agentNsName)
			return host.ID.String() == agent.Name
		}, "30s", "1s").Should(BeTrue())

		By("Create cluster")
		clusterDeploymentSpec.Installed = true
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("Bind Agent")
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, agentNsName)
			agent.Spec.ClusterDeploymentName = &v1beta1.ClusterReference{
				Namespace: Options.Namespace,
				Name:      clusterDeploymentSpec.ClusterName,
			}
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())
		Eventually(func() bool {
			agent := getAgentCRD(ctx, kubeClient, agentNsName)
			return agent.Spec.ClusterDeploymentName != nil
		}, "30s", "1s").Should(BeTrue())
		Eventually(func() bool {
			host := GetHostByKubeKey(ctx, db, agentNsName, waitForReconcileTimeout)
			return host.ClusterID != nil
		}, "30s", "1s").Should(BeTrue())
	})

	It("Clusters with restored Hosts should support adding day2 Hosts", func() {
		By("Create a cluster in 'installed' state")
		clusterDeploymentSpec.Installed = true
		deployClusterDeploymentCRD(ctx, kubeClient, clusterDeploymentSpec)
		deployAgentClusterInstallCRD(ctx, kubeClient, aciSNOSpec, clusterDeploymentSpec.ClusterInstallRef.Name)

		By("Create an Agent without an associated Host")
		deployInfraEnvCRD(ctx, kubeClient, infraNsName.Name, infraEnvSpec)
		infraEnv := getInfraEnvFromDBByKubeKey(ctx, db, infraNsName, waitForReconcileTimeout)
		deployAgentCRD(ctx, kubeClient, agentNsName.Name, agentSpec, infraNsName, models.HostStatusInstalled)
		configureLocalAgentClient(infraEnv.ID.String())

		By("Wait for the Host to get restored")
		Eventually(func() bool {
			host := GetHostByKubeKey(ctx, db, agentNsName, waitForReconcileTimeout)
			agent := getAgentCRD(ctx, kubeClient, agentNsName)
			cluster := getClusterFromDB(ctx, kubeClient, db, clusterNsName, waitForReconcileTimeout)
			Expect(host.RegisteredAt).To(Equal(strfmt.DateTime(agent.CreationTimestamp.Time)))
			Expect(host.CheckedInAt).To(Equal(strfmt.DateTime(agent.CreationTimestamp.Time)))
			Expect(host.Role).To(Equal(agent.Spec.Role))
			Expect(host.SuggestedRole).To(Equal(agent.Spec.Role))
			Expect(host.Status).To(Equal(swag.String(models.HostStatusInstalled)))
			Expect(host.ClusterID).To(Equal(cluster.ID))
			Expect(host.InfraEnvID).To(Equal(*infraEnv.ID))
			return true
		}, "30s", "1s").Should(BeTrue())

		By("Verify cluster is in 'adding-hosts' status")
		clusterKey := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      clusterDeploymentSpec.ClusterName,
		}
		cluster := getClusterFromDB(ctx, kubeClient, db, clusterKey, waitForReconcileTimeout)
		Expect(*cluster.Kind).Should(Equal(models.ClusterKindAddHostsCluster))
		Expect(*cluster.Status).Should(Equal(models.ClusterStatusAddingHosts))

		By("Add Day 2 host")
		ips := hostutil.GenerateIPv4Addresses(1, utils_test.DefaultCIDRv4)
		configureLocalAgentClient(infraEnv.ID.String())
		day2Host1 := utils_test.TestContext.RegisterNode(ctx, *infraEnv.ID, "firsthostnameday2", ips[0])
		utils_test.TestContext.GenerateApiVipPostStepReply(ctx, day2Host1, &cluster.Cluster, true)
		utils_test.TestContext.GenerateFullMeshConnectivity(ctx, ips[0], day2Host1)
		utils_test.TestContext.GenerateDomainResolution(ctx, day2Host1, clusterDeploymentSpec.ClusterName, "hive.example.com")
		utils_test.TestContext.GenerateCommonDomainReply(ctx, day2Host1, clusterDeploymentSpec.ClusterName, clusterDeploymentSpec.BaseDomain)

		By("Approve Day 2 agents")
		k1 := types.NamespacedName{
			Namespace: Options.Namespace,
			Name:      day2Host1.ID.String(),
		}
		Eventually(func() error {
			agent := getAgentCRD(ctx, kubeClient, k1)
			agent.Spec.Approved = true
			return kubeClient.Update(ctx, agent)
		}, "30s", "10s").Should(BeNil())

		By("Verify Day 2 agent conditions")
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.InstalledCondition, v1beta1.InstallationInProgressReason)
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.RequirementsMetCondition, v1beta1.AgentAlreadyInstallingReason)
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.SpecSyncedCondition, v1beta1.SyncedOkReason)
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.ConnectedCondition, v1beta1.AgentConnectedReason)
		checkAgentCondition(ctx, day2Host1.ID.String(), v1beta1.ValidatedCondition, v1beta1.ValidationsPassingReason)
	})
})

// custom matcher for events based on partial attributes (cluster ID and message)
type eventMatcher struct {
	event *common.Event
}

func (e eventMatcher) Match(input interface{}) (bool, error) {
	event, ok := input.(*common.Event)
	if !ok {
		return false, nil
	}
	if e.event.ClusterID != event.Event.ClusterID {
		return false, nil
	}
	if !strings.Contains(*event.Message, *e.event.Message) {
		return false, nil
	}
	return true, nil
}

func (e eventMatcher) FailureMessage(actual interface{}) string {
	return "event does not match"
}

func (e eventMatcher) NegatedFailureMessage(actual interface{}) string {
	return "event matches"
}

func testEventUrl(url string) (models.EventList, error) {
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	list := models.EventList{}
	err = json.Unmarshal(body, &list)
	if err != nil {
		return nil, err
	}
	Expect(list).NotTo(BeEmpty())
	return list, nil
}
