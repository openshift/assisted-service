package cluster

import (
	"encoding/json"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/models"
)

func expectClusterValidation(v clusterValidator, c *clusterPreprocessContext, check func(*clusterPreprocessContext) (ValidationStatus, string), expected ValidationStatus) {
	status, message := check(c)
	Expect(status).To(Equal(expected), message)
}

// test_basic_cluster_validations checks the validation results a new cluster
// reports, then the same results after DNS, the pull secret, hosts, network
// parameters, and a disconnected master change.
var _ = Describe("test_basic_cluster_validations", func() {
	It("reports the initial validations and updates them as the cluster is completed", func() {
		clusterID := strfmt.UUID(uuid.New().String())
		networkType := models.ClusterNetworkTypeOVNKubernetes
		cluster := &common.Cluster{Cluster: models.Cluster{
			ID:                &clusterID,
			PullSecretSet:     true,
			BaseDNSDomain:     "example.com",
			ControlPlaneCount: int64(common.MinMasterHostsNeededForInstallationInHaMode),
			NetworkType:       &networkType,
			ClusterNetworks:   []*models.ClusterNetwork{{Cidr: "1.3.0.0/16", HostPrefix: 24, ClusterID: clusterID}},
			ServiceNetworks:   []*models.ServiceNetwork{{Cidr: "1.2.5.0/24", ClusterID: clusterID}},
		}}
		validator := clusterValidator{log: common.GetTestLog()}
		current := func() *clusterPreprocessContext {
			return newClusterValidationContext(cluster, nil)
		}

		expectClusterValidation(validator, current(), validator.isPullSecretSet, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.allHostsAreReadyToInstall, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationFailure)
		expectClusterValidation(validator, current(), validator.isMachineCidrDefined, ValidationPending)
		expectClusterValidation(validator, current(), validator.isMachineCidrEqualsToCalculatedCidr, ValidationPending)
		expectClusterValidation(validator, current(), validator.areApiVipsDefined, ValidationFailure)
		expectClusterValidation(validator, current(), validator.areApiVipsValid, ValidationPending)
		expectClusterValidation(validator, current(), validator.areIngressVipsDefined, ValidationFailure)
		expectClusterValidation(validator, current(), validator.areIngressVipsValid, ValidationPending)
		expectClusterValidation(validator, current(), validator.isDNSDomainDefined, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.isClusterCidrDefined, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.isServiceCidrDefined, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.noCidrsOverlapping, ValidationPending)
		expectClusterValidation(validator, current(), validator.networkPrefixValid, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.isNtpServerConfigured, ValidationSuccess)

		cluster.BaseDNSDomain = ""
		expectClusterValidation(validator, current(), validator.isDNSDomainDefined, ValidationFailure)
		cluster.BaseDNSDomain = "example.com"
		expectClusterValidation(validator, current(), validator.isDNSDomainDefined, ValidationSuccess)

		cluster.PullSecretSet = false
		expectClusterValidation(validator, current(), validator.isPullSecretSet, ValidationFailure)
		cluster.PullSecretSet = true
		expectClusterValidation(validator, current(), validator.isPullSecretSet, ValidationSuccess)

		inventory, err := json.Marshal(models.Inventory{
			Interfaces: []*models.Interface{{IPV4Addresses: []string{"1.2.3.10/24"}}},
		})
		Expect(err).NotTo(HaveOccurred())
		hosts := make([]*models.Host, 3)
		for i := range hosts {
			id := strfmt.UUID(uuid.New().String())
			hosts[i] = &models.Host{
				ID:        &id,
				ClusterID: &clusterID,
				Status:    swag.String(models.HostStatusInsufficient),
				Role:      models.HostRoleMaster,
				Inventory: string(inventory),
			}
		}
		cluster.Hosts = hosts
		expectClusterValidation(validator, current(), validator.allHostsAreReadyToInstall, ValidationFailure)
		expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.isMachineCidrDefined, ValidationFailure)
		expectClusterValidation(validator, current(), validator.areApiVipsDefined, ValidationFailure)
		expectClusterValidation(validator, current(), validator.areApiVipsValid, ValidationPending)
		expectClusterValidation(validator, current(), validator.areIngressVipsDefined, ValidationFailure)
		expectClusterValidation(validator, current(), validator.areIngressVipsValid, ValidationPending)

		for _, host := range cluster.Hosts {
			host.Status = swag.String(models.HostStatusKnown)
		}
		verification := models.VipVerificationSucceeded
		cluster.MachineNetworks = []*models.MachineNetwork{{Cidr: "1.2.3.0/24", ClusterID: clusterID}}
		cluster.APIVips = []*models.APIVip{{IP: "1.2.3.5", ClusterID: clusterID, Verification: &verification}}
		cluster.IngressVips = []*models.IngressVip{{IP: "1.2.3.6", ClusterID: clusterID, Verification: &verification}}
		expectClusterValidation(validator, current(), validator.allHostsAreReadyToInstall, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.isMachineCidrDefined, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.isMachineCidrEqualsToCalculatedCidr, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.areApiVipsDefined, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.areApiVipsValid, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.areIngressVipsDefined, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.areIngressVipsValid, ValidationSuccess)
		expectClusterValidation(validator, current(), validator.noCidrsOverlapping, ValidationSuccess)

		cluster.Hosts[0].Status = swag.String(models.HostStatusDisconnected)
		expectClusterValidation(validator, current(), validator.allHostsAreReadyToInstall, ValidationFailure)
		expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationSuccess)
	})
})
