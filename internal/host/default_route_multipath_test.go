package host

import (
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/models"
	"golang.org/x/sys/unix"
)

// Covers api_tests/test_default_route_validations.py::TestDefaultRouteValidations::test_default_route_validation_with_multipath.
// An IPv6 multipath default route is several default nexthops. The host still has
// a default route. Attaching the libvirt networks and restarting the agent stay
// in the API test.
var _ = Describe("test_default_route_validation_with_multipath", func() {
	It("accepts several IPv6 default nexthops as a default route", func() {
		v := &validator{log: common.GetTestLog()}
		status, message := v.hasDefaultRoute(&validationContext{
			inventory: &models.Inventory{
				Routes: []*models.Route{
					{Destination: "::", Gateway: "fe80::1", Interface: "ens9", Family: int32(unix.AF_INET6)},
					{Destination: "::", Gateway: "fe80::2", Interface: "ens10", Family: int32(unix.AF_INET6)},
					{Destination: "::", Gateway: "fe80::3", Interface: "ens11", Family: int32(unix.AF_INET6)},
				},
			},
		})
		Expect(status).To(Equal(ValidationSuccess))
		Expect(message).To(Equal("Host has been configured with at least one default route."))
	})
})
