package network

import (
	"github.com/go-openapi/swag"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/models"
)

func makeClusterWithNetworks(machineNetworks []string, clusterNetworks []string, serviceNetworks []string) *common.Cluster {
	cluster := common.Cluster{Cluster: models.Cluster{}}
	for _, cidr := range machineNetworks {
		cluster.MachineNetworks = append(cluster.MachineNetworks, &models.MachineNetwork{Cidr: models.Subnet(cidr)})
	}
	for _, cidr := range clusterNetworks {
		cluster.ClusterNetworks = append(cluster.ClusterNetworks, &models.ClusterNetwork{Cidr: models.Subnet(cidr)})
	}
	for _, cidr := range serviceNetworks {
		cluster.ServiceNetworks = append(cluster.ServiceNetworks, &models.ServiceNetwork{Cidr: models.Subnet(cidr)})
	}
	return &cluster
}

var _ = Describe("CIDR validations", func() {
	Context("VerifyClusterCidrSize", func() {
		It("IPv6 overflow", func() {
			Expect(VerifyClusterCidrSize(120, "8::/30", 4)).ToNot(HaveOccurred())
		})
		It("IPv6 no overflow", func() {
			Expect(VerifyClusterCidrSize(120, "8::/80", 4)).ToNot(HaveOccurred())
		})
		It("IPv6 negative", func() {
			Expect(VerifyClusterCidrSize(64, "8::/80", 4)).To(HaveOccurred())
		})
		It("IPv6 zero", func() {
			Expect(VerifyClusterCidrSize(64, "8::/64", 4)).To(HaveOccurred())
		})
		It("IPv6 just enough", func() {
			Expect(VerifyClusterCidrSize(66, "8::/64", 4)).ToNot(HaveOccurred())
		})
		It("single-node not enough", func() {
			Expect(VerifyClusterCidrSize(26, "192.168.1.0/25", 1)).To(HaveOccurred())
		})
		It("single-node just enough", func() {
			Expect(VerifyClusterCidrSize(25, "192.168.1.0/25", 1)).ToNot(HaveOccurred())
		})
		It("single-node more than enough", func() {
			Expect(VerifyClusterCidrSize(25, "192.168.1.0/24", 1)).ToNot(HaveOccurred())
		})
	})
	Context("Verify CIDRs", func() {
		It("Machine CIDR 24 OK", func() {
			Expect(VerifyMachineCIDR("1.2.3.0/24", false, false)).ToNot(HaveOccurred())
		})
		It("Machine CIDR 26 OK", func() {
			Expect(VerifyMachineCIDR("1.2.3.128/26", false, false)).ToNot(HaveOccurred())
		})
		It("Machine CIDR 29 Fail", func() {
			Expect(VerifyMachineCIDR("1.2.3.128/29", false, false)).To(HaveOccurred())
		})
		It("Machine CIDR 27 OK", func() {
			Expect(VerifyMachineCIDR("1.2.3.128/27", false, false)).ToNot(HaveOccurred())
		})

		It("Machine CIDR 31 Ok for SNO", func() {
			Expect(VerifyMachineCIDR("1.2.3.128/31", true, false)).ToNot(HaveOccurred())
		})

		It("Machine CIDR 32 Fail for SNO", func() {
			Expect(VerifyMachineCIDR("1.2.3.128/32", true, false)).To(HaveOccurred())
		})

		It("Machine CIDR 30 Ok for user managed load balancer", func() {
			Expect(VerifyMachineCIDR("1.2.3.128/30", false, true)).ToNot(HaveOccurred())
		})

		It("Machine CIDR 31 Fail for user managed load balancer", func() {
			Expect(VerifyMachineCIDR("1.2.3.128/31", false, true)).To(HaveOccurred())
		})

		It("Service CIDR 26 Fail", func() {
			Expect(VerifyClusterOrServiceCIDR("1.2.3.0/26")).To(HaveOccurred())
		})
		It("Service CIDR 25 OK", func() {
			Expect(VerifyClusterOrServiceCIDR("1.2.3.0/25")).ToNot(HaveOccurred())
		})
	})
	Context("VerifyClusterNetworksDoNotOverlap", func() {
		It("no overlap with multiple machine networks", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/24", "10.1.0.0/24"},
				[]string{"10.128.0.0/14"},
				[]string{"172.30.0.0/16"})
			Expect(VerifyClusterNetworksDoNotOverlap(cluster)).ToNot(HaveOccurred())
		})
		It("second machine network overlaps cluster network", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/24", "10.128.0.0/16"},
				[]string{"10.128.0.0/14"},
				[]string{"172.30.0.0/16"})
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("MachineNetworkCIDR and ClusterNetworkCidr: CIDRS 10.128.0.0/16 and 10.128.0.0/14 overlap"))
		})
		It("second machine network overlaps service network", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/24", "172.30.1.0/24"},
				[]string{"10.128.0.0/14"},
				[]string{"172.30.0.0/16"})
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("MachineNetworkCIDR and ServiceNetworkCIDR: CIDRS 172.30.1.0/24 and 172.30.0.0/16 overlap"))
		})
		It("machine networks overlap each other", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/8", "10.1.0.0/16"},
				[]string{"192.168.0.0/16"},
				[]string{"172.30.0.0/16"})
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("MachineNetworkCIDR and MachineNetworkCIDR: CIDRS 10.0.0.0/8 and 10.1.0.0/16 overlap"))
		})
		It("machine network overlaps cluster network", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.128.0.0/16"},
				[]string{"10.128.0.0/14"},
				[]string{"172.30.0.0/16"})
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("MachineNetworkCIDR and ClusterNetworkCidr: CIDRS 10.128.0.0/16 and 10.128.0.0/14 overlap"))
		})
		It("machine network overlaps service network", func() {
			cluster := makeClusterWithNetworks(
				[]string{"172.30.0.0/16"},
				[]string{"10.128.0.0/14"},
				[]string{"172.30.0.0/16"})
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("MachineNetworkCIDR and ServiceNetworkCIDR: CIDRS 172.30.0.0/16 and 172.30.0.0/16 overlap"))
		})
		It("cluster network overlaps service network", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/24"},
				[]string{"172.30.0.0/14"},
				[]string{"172.30.0.0/16"})
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("ServiceNetworkCIDR and ClusterNetworkCidr: CIDRS 172.30.0.0/16 and 172.30.0.0/14 overlap"))
		})
		It("cluster networks overlap each other", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/24"},
				[]string{"10.128.0.0/14", "10.128.1.0/24"},
				[]string{"172.30.0.0/16"})
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("ClusterNetworkCidr and ClusterNetworkCidr: CIDRS 10.128.0.0/14 and 10.128.1.0/24 overlap"))
		})
		It("service networks overlap each other", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/24"},
				[]string{"10.128.0.0/14"},
				[]string{"172.30.0.0/16", "172.30.1.0/24"})
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("ServiceNetworkCIDR and ServiceNetworkCIDR: CIDRS 172.30.0.0/16 and 172.30.1.0/24 overlap"))
		})
		It("dual-stack networks without overlap", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/24", "1001:db8::/120"},
				[]string{"10.128.0.0/14", "1003:db8::/53"},
				[]string{"172.30.0.0/16", "1002:db8::/119"})
			Expect(VerifyClusterNetworksDoNotOverlap(cluster)).ToNot(HaveOccurred())
		})
		It("dual-stack machine network of one family overlaps cluster network of the other family is not reported", func() {
			cluster := makeClusterWithNetworks(
				[]string{"1001:db8::/120"},
				[]string{"10.128.0.0/14", "1003:db8::/53"},
				[]string{"172.30.0.0/16", "1002:db8::/119"})
			Expect(VerifyClusterNetworksDoNotOverlap(cluster)).ToNot(HaveOccurred())
		})
		It("unspecified networks are skipped", func() {
			cluster := makeClusterWithNetworks(nil, []string{"10.128.0.0/14"}, []string{"172.30.0.0/16"})
			Expect(VerifyClusterNetworksDoNotOverlap(cluster)).ToNot(HaveOccurred())
		})
		It("nil network entries and empty CIDRs are skipped", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.0.0.0/24", ""},
				[]string{"10.128.0.0/14", ""},
				[]string{"172.30.0.0/16", ""})
			cluster.MachineNetworks = append(cluster.MachineNetworks, nil)
			cluster.ClusterNetworks = append(cluster.ClusterNetworks, nil)
			cluster.ServiceNetworks = append(cluster.ServiceNetworks, nil)
			Expect(VerifyClusterNetworksDoNotOverlap(cluster)).ToNot(HaveOccurred())
		})
		It("machine networks are checked when machine network is not required", func() {
			cluster := makeClusterWithNetworks(
				[]string{"10.128.0.0/16"},
				[]string{"10.128.0.0/14"},
				[]string{"172.30.0.0/16"})
			cluster.UserManagedNetworking = swag.Bool(true)
			err := VerifyClusterNetworksDoNotOverlap(cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("MachineNetworkCIDR and ClusterNetworkCidr"))
		})
	})
})
