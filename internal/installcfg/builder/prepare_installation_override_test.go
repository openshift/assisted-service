package builder

import (
	"encoding/json"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/installcfg"
	"github.com/openshift/assisted-service/models"
)

// test_prepare_installation_invalid_override_config covers the install-config
// half of the API test. The capability name is stored as given. A corrected
// capability set is what a later prepare-for-installation uses.
var _ = Describe("test_prepare_installation_invalid_override_config", func() {
	var (
		installConfig    *installConfigBuilder
		cluster          common.Cluster
		clusterInfraenvs []*common.InfraEnv
	)

	BeforeEach(func() {
		installConfig = createInstallConfigBuilder()
		clusterID := strfmt.UUID(uuid.New().String())
		cluster = common.Cluster{Cluster: models.Cluster{
			ID:               &clusterID,
			OpenshiftVersion: common.TestDefaultConfig.OpenShiftVersion,
			Name:             "test-cluster",
			BaseDNSDomain:    "redhat.com",
			ClusterNetworks:  []*models.ClusterNetwork{{Cidr: "1.1.1.0/24"}},
			ServiceNetworks:  []*models.ServiceNetwork{{Cidr: "2.2.2.0/24"}},
			MachineNetworks:  []*models.MachineNetwork{{Cidr: "1.2.3.0/24"}},
			APIVips:          []*models.APIVip{{IP: "1.2.3.11", ClusterID: clusterID}},
			IngressVips:      []*models.IngressVip{{IP: "1.2.3.12", ClusterID: clusterID}},
			ImageInfo:        &models.ImageInfo{},
			Platform:         &models.Platform{Type: common.PlatformTypePtr(models.PlatformTypeBaremetal)},
			NetworkType:      swag.String(models.ClusterNetworkTypeOpenShiftSDN),
		}}
		hostID := strfmt.UUID(uuid.New().String())
		cluster.Hosts = []*models.Host{{
			ID:        &hostID,
			ClusterID: &clusterID,
			Status:    swag.String(models.HostStatusKnown),
			Role:      models.HostRoleMaster,
			Inventory: getInventoryStr("master-0", "bios", true, false),
		}}
		clusterInfraenvs = []*common.InfraEnv{}
		mockMirrorRegistriesConfigBuilder.EXPECT().IsMirrorRegistriesConfigured().Return(false).AnyTimes()
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	It("stores the capability override and applies a corrected capability set", func() {
		invalidOverride := `{"capabilities":{"additionalEnabledCapabilities":["123454baremetal"]}}`
		Expect(installConfig.ValidateInstallConfigPatch(&cluster, clusterInfraenvs, invalidOverride)).To(Succeed())

		cluster.InstallConfigOverrides = invalidOverride
		data, err := installConfig.GetInstallConfig(&cluster, clusterInfraenvs, "")
		Expect(err).NotTo(HaveOccurred())
		var invalidConfig installcfg.InstallerConfigBaremetal
		Expect(json.Unmarshal(data, &invalidConfig)).To(Succeed())
		Expect(invalidConfig.Capabilities).NotTo(BeNil())
		Expect(invalidConfig.Capabilities.AdditionalEnabledCapabilities).To(ConsistOf(configv1.ClusterVersionCapability("123454baremetal")))

		fixedOverride := `{"capabilities":{"baselineCapabilitySet":"v4.14","additionalEnabledCapabilities":["baremetal"]}}`
		Expect(installConfig.ValidateInstallConfigPatch(&cluster, clusterInfraenvs, fixedOverride)).To(Succeed())

		cluster.InstallConfigOverrides = fixedOverride
		data, err = installConfig.GetInstallConfig(&cluster, clusterInfraenvs, "")
		Expect(err).NotTo(HaveOccurred())
		var fixedConfig installcfg.InstallerConfigBaremetal
		Expect(json.Unmarshal(data, &fixedConfig)).To(Succeed())
		Expect(fixedConfig.Capabilities).NotTo(BeNil())
		Expect(string(fixedConfig.Capabilities.BaselineCapabilitySet)).To(Equal("v4.14"))
		Expect(fixedConfig.Capabilities.AdditionalEnabledCapabilities).To(ConsistOf(configv1.ClusterVersionCapability("baremetal")))
	})
})
