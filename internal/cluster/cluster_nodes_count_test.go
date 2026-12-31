package cluster

import (
	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/models"
)

func hostWithRole(role models.HostRole) *models.Host {
	id := strfmt.UUID(uuid.New().String())
	return &models.Host{
		ID:     &id,
		Role:   role,
		Status: swag.String(models.HostStatusKnown),
	}
}

// test_cluster_nodes_count checks sufficient-masters-count for 3 control plane
// nodes and 2 workers. A worker promoted to master fails the count. Removing
// workers leaves it successful. Removing a master fails it.
var _ = Describe("test_cluster_nodes_count", func() {
	It("keeps three control plane nodes while workers change", func() {
		clusterID := strfmt.UUID(uuid.New().String())
		masters := []*models.Host{hostWithRole(models.HostRoleMaster), hostWithRole(models.HostRoleMaster), hostWithRole(models.HostRoleMaster)}
		workers := []*models.Host{hostWithRole(models.HostRoleWorker), hostWithRole(models.HostRoleWorker)}
		cluster := &common.Cluster{Cluster: models.Cluster{
			ID:                &clusterID,
			ControlPlaneCount: int64(common.MinMasterHostsNeededForInstallationInHaMode),
			Hosts:             append(append([]*models.Host{}, masters...), workers...),
		}}
		validator := clusterValidator{log: common.GetTestLog()}
		current := func() *clusterPreprocessContext {
			return newClusterValidationContext(cluster, nil)
		}

		expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationSuccess)

		workers[0].Role = models.HostRoleMaster
		expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationFailure)

		workers[0].Role = models.HostRoleWorker
		expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationSuccess)

		for len(workers) > 0 {
			cluster.Hosts = append(append([]*models.Host{}, masters...), workers[1:]...)
			workers = workers[1:]
			expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationSuccess)
		}

		cluster.Hosts = masters[1:]
		expectClusterValidation(validator, current(), validator.SufficientMastersCount, ValidationFailure)
	})
})
