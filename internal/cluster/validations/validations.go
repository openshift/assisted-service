package validations

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/distribution/reference"
	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/hashicorp/go-multierror"
	"github.com/openshift/assisted-image-service/pkg/isoeditor"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/internal/featuresupport"
	"github.com/openshift/assisted-service/internal/network"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/tang"
	"github.com/openshift/assisted-service/pkg/validations"
	"github.com/pkg/errors"
	"github.com/thoas/go-funk"
	"golang.org/x/crypto/ssh"
)

type Config struct {
	PublicRegistries string `envconfig:"PUBLIC_CONTAINER_REGISTRIES" default:""`
}

const (
	clusterNameRegex                = "^([a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	clusterNameRegexForNonePlatform = "^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*)*$"
	CloudOpenShiftCom               = "cloud.openshift.com"
	// sshPublicKeyRegex matches a supported public-key line (OCPBUGSM-13814).
	// Known authorized_keys options are stripped before matching so prefixes
	// such as from= are accepted (MGMT-25133) while junk prefixes are not.
	sshPublicKeyRegex = "^(ssh-rsa AAAAB3NzaC1yc2|ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNT|ecdsa-sha2-nistp384 AAAAE2VjZHNhLXNoYTItbmlzdHAzODQAAAAIbmlzdHAzOD|ecdsa-sha2-nistp521 AAAAE2VjZHNhLXNoYTItbmlzdHA1MjEAAAAIbmlzdHA1Mj|ssh-ed25519 AAAAC3NzaC1lZDI1NTE5|ssh-dss AAAAB3NzaC1kc3)[0-9A-Za-z+/]+[=]{0,3}( .*)?$"
	// Size of the file used to embed an ignition config archive within an RHCOS ISO: 256 KiB
	// See: https://github.com/coreos/coreos-assembler/blob/d2c968a1f3c75713a4e1449e3da657c5d5a5d7e7/src/cmd-buildextend-live#L113-L114
	IgnitionImageSizePadding = 256 * 1024
)

var regexpSshPublicKey *regexp.Regexp

func init() {
	regexpSshPublicKey, _ = regexp.Compile(sshPublicKeyRegex)
}

// allowedSSHAuthorizedKeyOptions maps sshd(8) authorized_keys option keywords
// (lowercase) to whether the option requires a value.
var allowedSSHAuthorizedKeyOptions = map[string]bool{
	"agent-forwarding":    false,
	"cert-authority":      false,
	"command":             true,
	"environment":         true,
	"expiry-time":         true,
	"from":                true,
	"no-agent-forwarding": false,
	"no-port-forwarding":  false,
	"no-pty":              false,
	"no-touch-required":   false,
	"no-user-rc":          false,
	"no-x11-forwarding":   false,
	"permitlisten":        true,
	"permitopen":          true,
	"port-forwarding":     false,
	"principals":          true,
	"pty":                 false,
	"restrict":            false,
	"tunnel":              true,
	"user-rc":             false,
	"verify-required":     false,
	"x11-forwarding":      false,
}

// ValidateClusterNameFormat validates specified cluster name format
func ValidateClusterNameFormat(name string, platform string) error {
	regex := clusterNameRegex
	if platform == string(models.PlatformTypeNone) {
		regex = clusterNameRegexForNonePlatform
	}
	if matched, _ := regexp.MatchString(regex, name); !matched {
		return errors.Errorf("Cluster name format is not valid: '%s'. "+
			"Name must start and end with either a letter or number and "+
			"consist of lower-case letters, numbers, and hyphens. "+
			"Subdomains in cluster names are only valid with %s platform.",
			name, models.PlatformTypeNone)
	}
	return nil
}

// ValidateNoProxyFormat validates the no-proxy format which should be a comma-separated list
// of destination domain names, domains, IP addresses or other network CIDRs. A domain can be
// prefaced with '.' to include all subdomains of that domain.
// Use '*' to bypass proxy for all destinations in OCP 4.8 or later.
func ValidateNoProxyFormat(noProxy string, ocpVersion string) error {
	// TODO MGMT-11401: Remove noProxy wildcard validation when OCP 4.8 gets deprecated.
	if strings.Contains(noProxy, "*") {
		if ocpVersion == "" { // a case where ValidateNoProxyFormat got called for InfraEnv
			return nil
		}
		if wildcardSupported, err := common.VersionGreaterOrEqual(ocpVersion, "4.8.0-fc.4"); err != nil {
			return err
		} else if wildcardSupported {
			return nil
		}
		return errors.Errorf("Sorry, no-proxy value '*' is not supported in release: %s", ocpVersion)
	}

	return validations.ValidateNoProxyFormat(noProxy)
}

func ValidateSSHPublicKey(sshPublicKeys string) error {
	if regexpSshPublicKey == nil {
		return errors.New("Can't parse SSH keys.")
	}

	for _, sshPublicKey := range strings.Split(sshPublicKeys, "\n") {
		sshPublicKey = strings.TrimSpace(sshPublicKey)
		if sshPublicKey == "" {
			continue
		}

		pub, _, options, _, err := ssh.ParseAuthorizedKey([]byte(sshPublicKey))
		if err != nil {
			return errors.Wrapf(err, "Malformed SSH key: %s", sshPublicKey)
		}

		keyForRegex := sshKeyLineForTypeRegex(sshPublicKey, pub, options)
		if !regexpSshPublicKey.Match([]byte(keyForRegex)) {
			return errors.Errorf(
				"SSH key: %s does not match any supported type: ssh-rsa, ssh-ed25519, ecdsa-[VARIANT]",
				sshPublicKey)
		}
	}

	return nil
}

func sshAuthorizedKeyOptionsAllowed(options []string) bool {
	for _, opt := range options {
		name, _, hasValue := strings.Cut(opt, "=")
		requiresValue, ok := allowedSSHAuthorizedKeyOptions[strings.ToLower(name)]
		if !ok {
			return false
		}
		if requiresValue != hasValue {
			return false
		}
	}
	return true
}

func sshKeyLineForTypeRegex(sshPublicKey string, pub ssh.PublicKey, options []string) string {
	if len(options) == 0 || !sshAuthorizedKeyOptionsAllowed(options) {
		return sshPublicKey
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func ValidatePEMCertificateBundle(bundle string) error {
	// From https://github.com/openshift/installer/blob/56e61f1df5aa51ff244465d4bebcd1649003b0c9/pkg/validate/validate.go#L29-L47
	rest := []byte(bundle)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return errors.Errorf("invalid block")
		}
		_, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("parse failed: %w", err)
		}
		if len(rest) == 0 {
			break
		}
	}
	return nil
}

// ParseRegistry extracts the registry from a full image name, or returns
// the default if the name does not start with a registry.
func ParseRegistry(image string) (string, error) {
	parsed, err := reference.ParseNormalizedNamed(strings.TrimSpace(image))
	if err != nil {
		return "", err
	}
	return reference.Domain(parsed), nil
}

// ParseFullRegistry extracts the registry (base domain) + path from a full image name, or returns
// the default (docker.io) with the path appended if the name does not start with a registry.
func ParseFullRegistry(image string) (string, error) {
	parsed, err := reference.ParseNormalizedNamed(strings.TrimSpace(image))
	if err != nil {
		return "", err
	}
	return reference.TrimNamed(parsed).Name(), nil
}

// ParseBaseRegistry extracts the base domain for a registry.
func ParseBaseRegistry(registry string) string {
	registryParts := strings.Split(strings.TrimSpace(registry), "/")
	return registryParts[0]
}

// ValidateVipDHCPAllocationWithIPv6 returns an error in case of VIP DHCP allocation
// being used with IPv6 machine network
func ValidateVipDHCPAllocationWithIPv6(vipDhcpAllocation bool, machineNetworkCIDR string) error {
	if !vipDhcpAllocation {
		return nil
	}
	if network.IsIPv6CIDR(machineNetworkCIDR) {
		return errors.Errorf("VIP DHCP allocation is unsupported with IPv6 network %s", machineNetworkCIDR)
	}
	return nil
}

func HandleApiVipBackwardsCompatibility(clusterId *strfmt.UUID, apiVip string, apiVips []*models.APIVip) ([]*models.APIVip, error) {
	// APIVip provided, but APIVips were not.
	if apiVip != "" && len(apiVips) == 0 {
		vips := []*models.APIVip{{IP: models.IP(apiVip)}}
		if clusterId != nil {
			vips[0].ClusterID = *clusterId
		}
		return vips, nil
	}
	// Both APIVip and APIVips were provided.
	if apiVip != "" && len(apiVips) > 0 && !models.IP(apiVip).Equal(apiVips[0].IP) {
		return nil, errors.New("apiVIP must be the same as the first element of apiVIPs")
	}
	return apiVips, nil
}

func HandleIngressVipBackwardsCompatibility(clusterId *strfmt.UUID, ingressVip string, ingressVips []*models.IngressVip) ([]*models.IngressVip, error) {
	// IngressVip provided, but IngressVips were not.
	if ingressVip != "" && len(ingressVips) == 0 {
		vips := []*models.IngressVip{{IP: models.IP(ingressVip)}}
		if clusterId != nil {
			vips[0].ClusterID = *clusterId
		}
		return vips, nil
	}
	// Both IngressVip and IngressVips were provided.
	if ingressVip != "" && len(ingressVips) > 0 && !models.IP(ingressVip).Equal(ingressVips[0].IP) {
		return nil, errors.New("ingressVIP must be the same as the first element of ingressVIPs")
	}
	return ingressVips, nil
}

func ValidateClusterCreateIPAddresses(ipV6Supported bool, clusterId strfmt.UUID, params *models.ClusterCreateParams, primaryIPStack *common.PrimaryIPStack) error {
	targetConfiguration := common.Cluster{}

	if (len(params.APIVips) > 1 || len(params.IngressVips) > 1) &&
		!featuresupport.IsFeatureAvailable(models.FeatureSupportLevelIDDUALSTACKVIPS, swag.StringValue(params.OpenshiftVersion), swag.String(params.CPUArchitecture)) {

		return common.NewApiError(http.StatusBadRequest, errors.Errorf("%s %s", "dual-stack VIPs are not supported in OpenShift", *params.OpenshiftVersion))
	}

	targetConfiguration.UserManagedNetworking = swag.Bool(false)
	if params.UserManagedNetworking != nil {
		targetConfiguration.UserManagedNetworking = params.UserManagedNetworking
	}
	targetConfiguration.VipDhcpAllocation = swag.Bool(false)
	if params.VipDhcpAllocation != nil {
		targetConfiguration.VipDhcpAllocation = params.VipDhcpAllocation
	}
	haMode, controlPlaneCount := common.GetDefaultHighAvailabilityAndMasterCountParams(params.HighAvailabilityMode, params.ControlPlaneCount)
	targetConfiguration.ID = &clusterId
	targetConfiguration.APIVips = params.APIVips
	targetConfiguration.IngressVips = params.IngressVips
	targetConfiguration.UserManagedNetworking = params.UserManagedNetworking
	targetConfiguration.ControlPlaneCount = swag.Int64Value(controlPlaneCount)
	targetConfiguration.VipDhcpAllocation = params.VipDhcpAllocation
	targetConfiguration.HighAvailabilityMode = haMode
	targetConfiguration.ClusterNetworks = params.ClusterNetworks
	targetConfiguration.ServiceNetworks = params.ServiceNetworks
	targetConfiguration.MachineNetworks = params.MachineNetworks
	targetConfiguration.LoadBalancer = params.LoadBalancer
	targetConfiguration.OpenshiftVersion = swag.StringValue(params.OpenshiftVersion)
	targetConfiguration.PrimaryIPStack = primaryIPStack
	targetLBType := network.TargetLoadBalancerType(&targetConfiguration, nil)
	return validateVIPAddresses(ipV6Supported, targetConfiguration, targetLBType, swag.BoolValue(targetConfiguration.UserManagedNetworking))
}

func validateVIPsWithUMA(cluster *common.Cluster, params *models.V2ClusterUpdateParams, vipDhcpAllocation bool) error {
	var (
		apiVips     []*models.APIVip
		ingressVips []*models.IngressVip
	)

	if swag.BoolValue(cluster.VipDhcpAllocation) {
		return ValidateVIPsWereNotSetUserManagedNetworking(
			apiVips, ingressVips, vipDhcpAllocation,
		)
	}

	apiVips = cluster.APIVips
	ingressVips = cluster.IngressVips

	if params.APIVips != nil {
		apiVips = params.APIVips
	}
	if params.IngressVips != nil {
		ingressVips = params.IngressVips
	}

	return ValidateVIPsWereNotSetUserManagedNetworking(
		apiVips, ingressVips, vipDhcpAllocation,
	)
}

func ValidateClusterUpdateVIPAddresses(ipV6Supported bool, cluster *common.Cluster, params *models.V2ClusterUpdateParams, primaryIPStack *common.PrimaryIPStack) error {
	var (
		err error
	)
	effectiveUserManagedNetworking := swag.BoolValue(cluster.UserManagedNetworking)
	if params.UserManagedNetworking != nil {
		effectiveUserManagedNetworking = swag.BoolValue(params.UserManagedNetworking)
	}

	apiVips := cluster.APIVips
	if params.APIVips != nil {
		apiVips = params.APIVips
	}
	ingressVips := cluster.IngressVips
	if params.IngressVips != nil {
		ingressVips = params.IngressVips
	}
	// Clear VIPs when DHCP allocation mode changes (to or from DHCP) and the user
	// didn't explicitly provide VIPs in the update params. This matches the behavior
	// in inventory.go:updateNetworkParams which clears VIPs when VipDhcpAllocation
	// changes to prevent:
	// 1. Non-DHCP mode using VIPs previously obtained via DHCP
	// 2. DHCP mode being fed with manually provided VIPs
	// If the user explicitly provides VIPs while changing DHCP mode, validation will
	// fail appropriately (e.g., "Setting API VIPs is forbidden when cluster is in
	// vip-dhcp-allocation mode").
	dhcpModeChanging := params.VipDhcpAllocation != nil && swag.BoolValue(params.VipDhcpAllocation) != swag.BoolValue(cluster.VipDhcpAllocation)
	if dhcpModeChanging && params.APIVips == nil && params.IngressVips == nil {
		apiVips = []*models.APIVip{}
		ingressVips = []*models.IngressVip{}
	}

	if (len(params.APIVips) > 1 || len(params.IngressVips) > 1) &&
		!featuresupport.IsFeatureAvailable(models.FeatureSupportLevelIDDUALSTACKVIPS, cluster.OpenshiftVersion, swag.String(cluster.CPUArchitecture)) {

		return common.NewApiError(http.StatusBadRequest, errors.Errorf("%s %s", "dual-stack VIPs are not supported in OpenShift", cluster.OpenshiftVersion))
	}

	if err != nil && !strings.Contains(err.Error(), "0 errors occurred") {
		return common.NewApiError(http.StatusBadRequest, err)
	}

	if params.UserManagedNetworking != nil && swag.BoolValue(params.UserManagedNetworking) {
		vipDhcpAllocation := swag.BoolValue(cluster.VipDhcpAllocation)
		if params.VipDhcpAllocation != nil { // VipDhcpAllocation from update params should take precedence
			vipDhcpAllocation = swag.BoolValue(params.VipDhcpAllocation)
		}

		if err = validateVIPsWithUMA(cluster, params, vipDhcpAllocation); err != nil {
			// reformat error to match order of actions
			errParts := strings.Split(err.Error(), " cannot be set with ")
			err = errors.Errorf("%s cannot be set with %s", errParts[1], errParts[0])
			return common.NewApiError(http.StatusBadRequest, err)
		}
	}

	targetConfiguration := common.Cluster{}
	targetConfiguration.ID = cluster.ID
	targetConfiguration.VipDhcpAllocation = params.VipDhcpAllocation
	targetConfiguration.APIVips = apiVips
	targetConfiguration.IngressVips = ingressVips
	// Keep the update parameter here so the existing VIP checks remain scoped to
	// explicitly requested changes. The effective value is passed separately for
	// determining whether Machine Networks are required.
	targetConfiguration.UserManagedNetworking = params.UserManagedNetworking
	targetConfiguration.ClusterNetworks = params.ClusterNetworks
	targetConfiguration.ServiceNetworks = params.ServiceNetworks
	targetConfiguration.MachineNetworks = params.MachineNetworks
	if params.ClusterNetworks == nil {
		targetConfiguration.ClusterNetworks = cluster.ClusterNetworks
	}
	if params.ServiceNetworks == nil {
		targetConfiguration.ServiceNetworks = cluster.ServiceNetworks
	}
	if params.MachineNetworks == nil {
		targetConfiguration.MachineNetworks = cluster.MachineNetworks
	}
	targetConfiguration.LoadBalancer = cluster.LoadBalancer

	// Copy fields that should be preserved from the existing cluster
	targetConfiguration.OpenshiftVersion = cluster.OpenshiftVersion
	targetConfiguration.CPUArchitecture = cluster.CPUArchitecture

	targetConfiguration.ControlPlaneCount = cluster.ControlPlaneCount
	if params.ControlPlaneCount != nil {
		targetConfiguration.ControlPlaneCount = *params.ControlPlaneCount
	}

	if params.LoadBalancer != nil {
		targetConfiguration.LoadBalancer = params.LoadBalancer
	}

	targetConfiguration.PrimaryIPStack = primaryIPStack
	targetLBType := network.TargetLoadBalancerType(cluster, params)
	return validateVIPAddresses(ipV6Supported, targetConfiguration, targetLBType, effectiveUserManagedNetworking)
}

func validateVIPIP(ip, vipType string, index int) error {
	if ip == "" {
		return errors.Errorf("%s VIP IP at index %d cannot be empty", vipType, index)
	}
	if net.ParseIP(ip) == nil {
		return errors.Errorf("Could not parse VIP ip %s", ip)
	}
	return nil
}

func VerifyParsableVIPs(apiVips []*models.APIVip, ingressVips []*models.IngressVip) error {
	var multiErr error

	for i := range apiVips {
		if err := validateVIPIP(string(apiVips[i].IP), "API", i); err != nil {
			multiErr = multierror.Append(multiErr, err)
		}
	}
	for i := range ingressVips {
		if err := validateVIPIP(string(ingressVips[i].IP), "Ingress", i); err != nil {
			multiErr = multierror.Append(multiErr, err)
		}
	}
	if multiErr != nil && !strings.Contains(multiErr.Error(), "0 errors occurred") {
		return multiErr
	}

	return nil
}

// ValidateNetworkCIDRs validates that the CIDRs for all networksare parsable and not empty
func ValidateNetworkCIDRs(machineNetworks []*models.MachineNetwork, serviceNetworks []*models.ServiceNetwork, clusterNetworks []*models.ClusterNetwork) error {
	var multiErr error

	for i, mn := range machineNetworks {
		if mn != nil {
			if string(mn.Cidr) == "" {
				multiErr = multierror.Append(multiErr, errors.Errorf("Machine Network CIDR cannot be empty (index %d)", i))
				continue
			}
			if _, _, err := net.ParseCIDR(string(mn.Cidr)); err != nil {
				multiErr = multierror.Append(multiErr, errors.Errorf("Could not parse Machine Network CIDR %s (index %d): %v", string(mn.Cidr), i, err))
			}
		}
	}
	for i, sn := range serviceNetworks {
		if sn != nil {
			if string(sn.Cidr) == "" {
				multiErr = multierror.Append(multiErr, errors.Errorf("Service Network CIDR cannot be empty (index %d)", i))
				continue
			}
			if _, _, err := net.ParseCIDR(string(sn.Cidr)); err != nil {
				multiErr = multierror.Append(multiErr, errors.Errorf("Could not parse Service Network CIDR %s (index %d): %v", string(sn.Cidr), i, err))
			}
		}
	}
	for i, cn := range clusterNetworks {
		if cn != nil {
			if string(cn.Cidr) == "" {
				multiErr = multierror.Append(multiErr, errors.Errorf("Cluster Network CIDR cannot be empty (index %d)", i))
				continue
			}
			if _, _, err := net.ParseCIDR(string(cn.Cidr)); err != nil {
				multiErr = multierror.Append(multiErr, errors.Errorf("Could not parse Cluster Network CIDR %s (index %d): %v", string(cn.Cidr), i, err))
			}
		}
	}
	if multiErr != nil && !strings.Contains(multiErr.Error(), "0 errors occurred") {
		return multiErr
	}

	return nil
}

func validateApiVipAddressesInput(apiVips []*models.APIVip) error {
	if len(apiVips) > 2 {
		return errors.Errorf("apiVIPs supports 2 vips. got: %d", len(apiVips))
	}

	if err := VerifyParsableVIPs(apiVips, nil); err != nil {
		return err
	}
	return nil
}

func validateIngressVipAddressesInput(ingressVips []*models.IngressVip) error {
	if len(ingressVips) > 2 {
		return errors.Errorf("ingressVips supports 2 vips. got: %d", len(ingressVips))
	}

	if err := VerifyParsableVIPs(nil, ingressVips); err != nil {
		return err
	}
	return nil
}

func validateIPAddressesInput(apiVips []*models.APIVip, ingressVips []*models.IngressVip) error {
	var err error
	var multiErr error

	if err = validateApiVipAddressesInput(apiVips); err != nil {
		multiErr = multierror.Append(multiErr, err)
	}
	if err = validateIngressVipAddressesInput(ingressVips); err != nil {
		multiErr = multierror.Append(multiErr, err)
	}
	if len(apiVips) != len(ingressVips) {
		err = errors.Errorf("configuration must include the same number of apiVIPs (got %d) and ingressVIPs (got %d)",
			len(apiVips), len(ingressVips))
		multiErr = multierror.Append(multiErr, err)

	}
	if multiErr != nil && !strings.Contains(multiErr.Error(), "0 errors occurred") {
		return multiErr
	}
	return nil
}

func validateNetworksIPAddressFamily(ipV6Supported bool, targetConfiguration common.Cluster) error {
	var (
		networks []*string
		err      error
		multiErr error
	)

	machineNetworks := network.DerefMachineNetworks(funk.Get(targetConfiguration, "MachineNetworks"))
	serviceNetworks := network.DerefServiceNetworks(funk.Get(targetConfiguration, "ServiceNetworks"))
	clusterNetworks := network.DerefClusterNetworks(funk.Get(targetConfiguration, "ClusterNetworks"))

	for i := range machineNetworks {
		networks = append(networks, swag.String(string(machineNetworks[i].Cidr)))
	}
	if err = ValidateIPAddressFamily(ipV6Supported, "machine networks", targetConfiguration.PrimaryIPStack, networks...); err != nil {
		multiErr = multierror.Append(multiErr, err)
	}
	for i := range serviceNetworks {
		networks = append(networks, swag.String(string(serviceNetworks[i].Cidr)))
	}
	if err = ValidateIPAddressFamily(ipV6Supported, "service networks", targetConfiguration.PrimaryIPStack, networks...); err != nil {
		multiErr = multierror.Append(multiErr, err)
	}
	for i := range clusterNetworks {
		networks = append(networks, swag.String(string(clusterNetworks[i].Cidr)))
	}
	if err = ValidateIPAddressFamily(ipV6Supported, "cluster networks", targetConfiguration.PrimaryIPStack, networks...); err != nil {
		multiErr = multierror.Append(multiErr, err)
	}

	if multiErr != nil && !strings.Contains(multiErr.Error(), "0 errors occurred") {
		return multiErr
	}
	return nil
}

func validateVIPAddressFamily(ipV6Supported bool, targetConfiguration common.Cluster) ([]*string, error) {
	var allAddresses []*string
	var err error

	if len(targetConfiguration.APIVips) == 1 {
		if network.IsIPv6Addr(network.GetApiVipById(&targetConfiguration, 0)) && !ipV6Supported && targetConfiguration.PrimaryIPStack == nil {
			err = errors.New("Single stack IPv6 is not supported in this setup. Please verify your API Vips configuration")
			return nil, err
		}
		allAddresses = append(allAddresses, swag.String(network.GetApiVipById(&targetConfiguration, 0)))
	} else if len(targetConfiguration.APIVips) == 2 {
		// Extract VIP addresses
		vipAddresses := []string{
			network.GetApiVipById(&targetConfiguration, 0),
			network.GetApiVipById(&targetConfiguration, 1),
		}

		// Validate dual-stack VIP ordering
		if err = network.ValidateDualStackOrder(vipAddresses, "apiVIPs", "address", targetConfiguration.OpenshiftVersion, network.IsIPv4Addr, network.IsIPv6Addr); err != nil {
			return nil, err
		}

		// Add to allAddresses for further processing
		for _, addr := range vipAddresses {
			allAddresses = append(allAddresses, swag.String(addr))
		}
	}

	if len(targetConfiguration.IngressVips) == 1 {
		if network.IsIPv6Addr(network.GetIngressVipById(&targetConfiguration, 0)) && !ipV6Supported && targetConfiguration.PrimaryIPStack == nil {
			err = errors.New("Single stack IPv6 is not supported in this setup. Please verify your Ingress Vips configuration")
			return nil, err
		}
		allAddresses = append(allAddresses, swag.String(network.GetIngressVipById(&targetConfiguration, 0)))
	} else if len(targetConfiguration.IngressVips) == 2 {
		// Extract VIP addresses
		vipAddresses := []string{
			network.GetIngressVipById(&targetConfiguration, 0),
			network.GetIngressVipById(&targetConfiguration, 1),
		}

		// Validate dual-stack VIP ordering
		if err := network.ValidateDualStackOrder(vipAddresses, "ingressVips", "address", targetConfiguration.OpenshiftVersion, network.IsIPv4Addr, network.IsIPv6Addr); err != nil {
			return nil, err
		}

		// Add to allAddresses for further processing
		for _, addr := range vipAddresses {
			allAddresses = append(allAddresses, swag.String(addr))
		}
	}
	return allAddresses, nil
}

func validateVIPAddresses(ipV6Supported bool, targetConfiguration common.Cluster, targetLBType string, effectiveUserManagedNetworking bool) error {
	var allAddresses []*string
	var multiErr error
	var err error

	// Basic input validations
	if err = validateIPAddressesInput(targetConfiguration.APIVips, targetConfiguration.IngressVips); err != nil {
		return common.NewApiError(http.StatusBadRequest, err)
	}

	// In-depth input validations
	if err = network.ValidateNoVIPAddressesDuplicates(targetConfiguration.APIVips, targetConfiguration.IngressVips, network.IsLoadBalancerUserManaged(&targetConfiguration)); err != nil {
		return common.NewApiError(http.StatusBadRequest, err)
	}

	if err = validateNetworksIPAddressFamily(ipV6Supported, targetConfiguration); err != nil {
		return common.NewApiError(http.StatusBadRequest, err)
	}

	if allAddresses, err = validateVIPAddressFamily(ipV6Supported, targetConfiguration); err != nil {
		return common.NewApiError(http.StatusBadRequest, err)
	}

	allAddresses = append(allAddresses, common.GetNetworksCidrs(targetConfiguration)...)
	err = ValidateIPAddressFamily(ipV6Supported, "VIPs and networks", targetConfiguration.PrimaryIPStack, allAddresses...)
	if err != nil {
		return err
	}

	err = ValidateDualStackNetworks(targetConfiguration, false, targetLBType, targetConfiguration.OpenshiftVersion)
	if err != nil {
		return err
	}

	// When running with User Managed Networking we do not allow setting any advanced network
	// parameters via the Cluster configuration
	if swag.BoolValue(targetConfiguration.UserManagedNetworking) {
		if err = ValidateVIPsWereNotSetUserManagedNetworking(
			targetConfiguration.APIVips, targetConfiguration.IngressVips, swag.BoolValue(targetConfiguration.VipDhcpAllocation)); err != nil {
			return common.NewApiError(http.StatusBadRequest, err)
		}
	}

	reqDualStack := network.CheckIfClusterIsDualStack(&targetConfiguration)
	hasStaticVIPs := len(targetConfiguration.APIVips) > 0 || len(targetConfiguration.IngressVips) > 0
	machineNetworkRequirementConfiguration := targetConfiguration
	machineNetworkRequirementConfiguration.UserManagedNetworking = swag.Bool(effectiveUserManagedNetworking)

	// In any case, if VIPs are provided, they must pass the validation for being part of the
	// primary Machine Network and for non-overlapping addresses
	if swag.BoolValue(targetConfiguration.VipDhcpAllocation) {
		if err = ValidateVIPsWereNotSetDhcpMode(
			targetConfiguration.APIVips, targetConfiguration.IngressVips); err != nil {
			return common.NewApiError(http.StatusBadRequest, err)
		}
	} else if !network.IsLoadBalancerUserManaged(&targetConfiguration) {
		if len(targetConfiguration.MachineNetworks) > 0 {
			for i := range targetConfiguration.APIVips { // len of APIVips and IngressVips should be the same. asserted above.
				err = network.VerifyVipsForClusterManagedLoadBalancer(
					nil,
					string(targetConfiguration.MachineNetworks[i].Cidr),
					string(targetConfiguration.APIVips[i].IP),
					string(targetConfiguration.IngressVips[i].IP),
					nil,
				)
				if err != nil {
					multiErr = multierror.Append(multiErr, err)
				}
			}
			if multiErr != nil && !strings.Contains(multiErr.Error(), "0 errors occurred") {
				return multiErr
			}
		} else if reqDualStack && (network.IsMachineNetworkRequired(&machineNetworkRequirementConfiguration) || hasStaticVIPs) {
			// Cluster-managed networking requires Machine Networks. Multi-node user-managed
			// networking can omit them when there are no static VIPs to validate.
			return errors.New("Dual-stack cluster cannot be created with empty Machine Networks")
		}
	} else {
		if len(targetConfiguration.MachineNetworks) == 0 || len(targetConfiguration.APIVips) == 0 || len(targetConfiguration.IngressVips) == 0 {
			return nil
		}

		for i := range targetConfiguration.APIVips { // len of APIVips and IngressVips should be the same. asserted above.
			err = network.VerifyVipsForUserManangedLoadBalancer(
				nil,
				targetConfiguration.MachineNetworks,
				string(targetConfiguration.APIVips[i].IP),
				string(targetConfiguration.IngressVips[i].IP),
				nil,
			)
			if err != nil {
				multiErr = multierror.Append(multiErr, err)
			}
		}
		if multiErr != nil && !strings.Contains(multiErr.Error(), "0 errors occurred") {
			return multiErr
		}
	}

	return nil
}

func ValidateVIPsWereNotSetUserManagedNetworking(apiVips []*models.APIVip, ingressVips []*models.IngressVip, vipDhcpAllocation bool) error {
	if vipDhcpAllocation {
		err := errors.Errorf("VIP DHCP Allocation cannot be set with User Managed Networking")
		return err
	}
	if len(apiVips) > 0 {
		err := errors.New("API VIPs cannot be set with User Managed Networking")
		return err
	}
	if len(ingressVips) > 0 {
		err := errors.New("Ingress VIPs cannot be set with User Managed Networking")
		return err
	}
	return nil
}

func ValidateVIPsWereNotSetDhcpMode(apiVips []*models.APIVip, ingressVips []*models.IngressVip) error {
	if len(apiVips) > 0 {
		err := errors.New("Setting API VIPs is forbidden when cluster is in vip-dhcp-allocation mode")
		return err
	}
	if len(ingressVips) > 0 {
		err := errors.New("Setting Ingress VIPs is forbidden when cluster is in vip-dhcp-allocation mode")
		return err
	}
	return nil
}

func ValidateDualStackNetworks(clusterParams interface{}, alreadyDualStack bool, targetLoadBalancerType string, openshiftVersion string) error {
	var machineNetworks []*models.MachineNetwork
	var serviceNetworks []*models.ServiceNetwork
	var clusterNetworks []*models.ClusterNetwork
	var err error
	var ipv4, ipv6 bool
	reqDualStack := false

	machineNetworks = network.DerefMachineNetworks(funk.Get(clusterParams, "MachineNetworks"))
	serviceNetworks = network.DerefServiceNetworks(funk.Get(clusterParams, "ServiceNetworks"))
	clusterNetworks = network.DerefClusterNetworks(funk.Get(clusterParams, "ClusterNetworks"))

	ipv4, ipv6, err = network.GetAddressFamilies(machineNetworks)
	if err != nil {
		return err
	}
	reqDualStack = reqDualStack || (ipv4 && ipv6)

	if !reqDualStack {
		ipv4, ipv6, err = network.GetAddressFamilies(serviceNetworks)
		if err != nil {
			return err
		}
		reqDualStack = ipv4 && ipv6
	}

	if !reqDualStack {
		ipv4, ipv6, err = network.GetAddressFamilies(clusterNetworks)
		if err != nil {
			return err
		}
		reqDualStack = ipv4 && ipv6
	}

	// When creating a cluster, we are always first creating an object with empty Machine Networks
	// and only afterwards we update it with requested Machine Networks. Because of this, the
	// creation cluster payload never contains both Cluster/Service and Machine Networks. In order
	// to overcome this, we are checking for dual-stackness in the current payload as well as
	// in the current cluster object.
	if len(serviceNetworks) == 0 && len(clusterNetworks) == 0 && !reqDualStack {
		reqDualStack = alreadyDualStack
	}

	if reqDualStack {
		if common.IsSliceNonEmpty(machineNetworks) {
			if err := network.VerifyMachineNetworksDualStack(machineNetworks, true, openshiftVersion, targetLoadBalancerType == models.LoadBalancerTypeUserManaged); err != nil {
				return err
			}
		}
		if common.IsSliceNonEmpty(serviceNetworks) {
			if err := network.VerifyServiceNetworksDualStack(serviceNetworks, true, openshiftVersion); err != nil {
				return err
			}
		}
		if common.IsSliceNonEmpty(clusterNetworks) {
			if err := network.VerifyClusterNetworksDualStack(clusterNetworks, true, openshiftVersion); err != nil {
				return err
			}
		}
	} else {
		if len(machineNetworks) > 1 && targetLoadBalancerType == models.LoadBalancerTypeClusterManaged {
			err := errors.Errorf("Single-stack cluster with managed load balancer cannot contain multiple Machine Networks")
			return err
		}
	}
	return nil
}

// ValidateIPAddressFamily returns an error if the argument contains only IPv6 networks and IPv6
// support is turned off. Dual-stack setup is supported even if IPv6 support is turned off.
// context is used in the error message to indicate which configuration section has the issue
// (e.g., "machine networks", "service networks", "cluster networks", "VIPs and networks").
func ValidateIPAddressFamily(ipV6Supported bool, context string, primaryIPStack *common.PrimaryIPStack, elements ...*string) error {
	if ipV6Supported {
		return nil
	}
	ipv4 := false
	ipv6 := false
	for _, e := range elements {
		if e == nil || *e == "" {
			continue
		}
		currRecordIPv6Stack := strings.Contains(*e, ":")
		ipv4 = ipv4 || !currRecordIPv6Stack
		ipv6 = ipv6 || currRecordIPv6Stack
	}
	if ipv6 && !ipv4 && primaryIPStack == nil {
		return errors.Errorf("Single stack IPv6 is not supported in this setup. Please verify your %s configuration", context)
	}
	return nil
}

func ValidateDiskEncryptionParams(diskEncryptionParams *models.DiskEncryption, DiskEncryptionSupport bool) error {
	if diskEncryptionParams == nil {
		return nil
	}
	if !DiskEncryptionSupport && common.RequestsConfiguration(diskEncryptionParams) {
		return errors.New("Disk encryption support is not enabled. Cannot apply configurations to the cluster")
	}
	if common.HasMode(diskEncryptionParams, models.DiskEncryptionModeTang) {
		if diskEncryptionParams.TangServers == "" {
			return errors.New("Setting Tang mode but tang_servers isn't set")
		}
		tangServers, err := tang.UnmarshalTangServers(diskEncryptionParams.TangServers)
		if err != nil {
			return err
		}
		for _, ts := range tangServers {
			if _, err := url.ParseRequestURI(ts.Url); err != nil {
				return errors.Wrap(err, "Tang URL isn't valid")
			}
			if ts.Thumbprint == "" {
				return errors.New("Tang thumbprint isn't set")
			}
		}
	}
	return nil
}

func ValidateControlPlaneCountWithPlatform(controlPlaneCount *int64, platform *models.Platform) error {
	if swag.Int64Value(controlPlaneCount) == 1 {
		if platform != nil && platform.Type != nil && *platform.Type != models.PlatformTypeNone && !common.IsPlatformExternal(platform) {
			return errors.Errorf("Single node cluster is not supported alongside %s platform", *platform.Type)
		}
	}

	return nil
}

func ValidateIgnitionImageSize(config string) error {
	var err error
	var data *bytes.Reader

	// Ensure that the ignition archive isn't larger than 256KiB
	configBytes := []byte(config)
	content := isoeditor.IgnitionContent{Config: configBytes}
	data, err = content.Archive()
	if err != nil {
		return errors.Wrap(err, "Failed to create ignition archive")
	}
	ignitionImageSize := data.Len()
	if ignitionImageSize > IgnitionImageSizePadding {
		return errors.New(fmt.Sprintf("The ignition archive size (%d KiB) is over the maximum allowable size (%d KiB)",
			ignitionImageSize/1024, IgnitionImageSizePadding/1024))
	}

	return nil
}
