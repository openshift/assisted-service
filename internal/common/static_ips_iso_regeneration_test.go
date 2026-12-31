package common

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"

	"github.com/go-openapi/strfmt"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/models"
	"gorm.io/gorm"
)

type staticHostNetwork struct {
	NetworkYAML string `json:"network_yaml"`
}

func offsetIPv4(ip string, offset int) string {
	parsed := net.ParseIP(ip).To4()
	Expect(parsed).NotTo(BeNil())
	value := binary.BigEndian.Uint32(parsed)
	updated := make(net.IP, net.IPv4len)
	binary.BigEndian.PutUint32(updated, value+uint32(offset))
	return updated.String()
}

func staticNetworkConfig(ip string) string {
	body, err := json.Marshal([]staticHostNetwork{{
		NetworkYAML: fmt.Sprintf("interfaces:\n- ipv4:\n    address:\n    - ip: %s\n      prefix-length: 24\n", ip),
	}})
	Expect(err).NotTo(HaveOccurred())
	return string(body)
}

// test_static_ips_iso_regeneration stores the static network config on the
// infra-env. Replacing it with offset addresses clears Generated, so the next
// image download rebuilds the ISO from the new config.
var _ = Describe("test_static_ips_iso_regeneration", func() {
	var (
		db     *gorm.DB
		dbName string
	)

	BeforeEach(func() {
		db, dbName = PrepareTestDB()
	})

	AfterEach(func() {
		DeleteTestDB(db, dbName)
	})

	It("replaces the static network config used for the next image", func() {
		const originalIP = "10.0.0.5"
		updatedIP := offsetIPv4(originalIP, 10)
		Expect(updatedIP).To(Equal("10.0.0.15"))

		infraEnvID := strfmt.UUID(uuid.New().String())
		infraEnv := InfraEnv{InfraEnv: models.InfraEnv{
			ID:                  &infraEnvID,
			StaticNetworkConfig: staticNetworkConfig(originalIP),
		}, Generated: true}
		Expect(db.Create(&infraEnv).Error).To(Succeed())

		var stored InfraEnv
		Expect(db.Take(&stored, "id = ?", infraEnvID).Error).To(Succeed())
		Expect(stored.StaticNetworkConfig).To(ContainSubstring(originalIP))
		Expect(stored.Generated).To(BeTrue())

		Expect(db.Model(&InfraEnv{}).Where("id = ?", infraEnvID).Updates(map[string]interface{}{
			"static_network_config": staticNetworkConfig(updatedIP),
			"generated":             false,
		}).Error).To(Succeed())

		Expect(db.Take(&stored, "id = ?", infraEnvID).Error).To(Succeed())
		Expect(stored.StaticNetworkConfig).To(ContainSubstring(updatedIP))
		Expect(stored.StaticNetworkConfig).NotTo(ContainSubstring(originalIP))
		Expect(stored.Generated).To(BeFalse())

		var configs []staticHostNetwork
		Expect(json.Unmarshal([]byte(stored.StaticNetworkConfig), &configs)).To(Succeed())
		Expect(configs).To(HaveLen(1))
		Expect(configs[0].NetworkYAML).To(ContainSubstring("ip: " + updatedIP))
	})
})
