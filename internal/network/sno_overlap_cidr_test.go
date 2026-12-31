package network

import (
	"net/http"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/internal/common"
)

// test_sno_overlap_machine_and_cluster_cidr covers a single-node cluster with
// user-managed networking. Setting the cluster network to the machine network
// CIDR is rejected. The update handler returns that error as 400 Bad Request.
var _ = Describe("test_sno_overlap_machine_and_cluster_cidr", func() {
	const (
		machineCIDR = "192.168.122.0/24"
		serviceCIDR = "172.30.0.0/16"
		hostPrefix  = 24
		hosts       = 1
	)

	// userManagedNetworking is true for this single-node cluster, and that is
	// the flag the cluster update passes into the overlap check.
	const machineNetworkChecked = true

	It("rejects a cluster network that overlaps the machine network", func() {
		Expect(VerifyClusterOrServiceCIDR(machineCIDR)).To(Succeed())
		Expect(VerifyNetworkHostPrefix(hostPrefix)).To(Succeed())
		Expect(VerifyClusterCidrSize(hostPrefix, machineCIDR, hosts)).To(Succeed())

		err := VerifyClusterCIDRsNotOverlap(machineCIDR, machineCIDR, serviceCIDR, machineNetworkChecked)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("MachineNetworkCIDR and ClusterNetworkCidr"))
		Expect(err.Error()).To(ContainSubstring(machineCIDR))

		apiErr := common.NewApiError(http.StatusBadRequest, err)
		Expect(apiErr.StatusCode()).To(Equal(int32(http.StatusBadRequest)))

		const separateClusterCIDR = "10.128.0.0/14"
		Expect(VerifyClusterOrServiceCIDR(separateClusterCIDR)).To(Succeed())
		Expect(VerifyClusterCidrSize(23, separateClusterCIDR, hosts)).To(Succeed())
		Expect(VerifyClusterCIDRsNotOverlap(machineCIDR, separateClusterCIDR, serviceCIDR, machineNetworkChecked)).To(Succeed())
	})
})
