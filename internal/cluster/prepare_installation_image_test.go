package cluster

import (
	"context"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/internal/common"
	eventgen "github.com/openshift/assisted-service/internal/common/events"
	commontesting "github.com/openshift/assisted-service/internal/common/testing"
	eventsapi "github.com/openshift/assisted-service/internal/events/api"
	"github.com/openshift/assisted-service/internal/events/eventstest"
	"github.com/openshift/assisted-service/internal/metrics"
	"github.com/openshift/assisted-service/models"
	"go.uber.org/mock/gomock"
)

// A failed image pull moves the host to preparing-failed. The cluster
// validation all-hosts-are-ready-to-install then fails, and the change from
// success emits cluster_validation_failed.
var _ = Describe("test_prepare_installation_unable_download_image", func() {
	It("fails all-hosts-are-ready-to-install when image preparation fails", func() {
		clusterID := strfmt.UUID(uuid.New().String())
		hostID := strfmt.UUID(uuid.New().String())
		cluster := &common.Cluster{Cluster: models.Cluster{
			ID: &clusterID,
			Hosts: []*models.Host{{
				ID:     &hostID,
				Status: swag.String(models.HostStatusPreparingFailed),
				Role:   models.HostRoleMaster,
			}},
		}}
		validator := clusterValidator{log: common.GetTestLog()}
		status, message := validator.allHostsAreReadyToInstall(newClusterValidationContext(cluster, nil))
		Expect(status).To(Equal(ValidationFailure))
		Expect(message).To(ContainSubstring("not ready to install"))

		ctrl := gomock.NewController(GinkgoT())
		defer ctrl.Finish()
		mockEvents := eventsapi.NewMockHandler(ctrl)
		mockMetrics := metrics.NewMockAPI(ctrl)
		manager := NewManager(getDefaultConfig(), common.GetTestLog(), nil, commontesting.GetDummyNotificationStream(ctrl),
			mockEvents, nil, nil, mockMetrics, nil, nil, nil, nil, nil, nil, nil, nil, false, nil)

		previous := ValidationsStatus{
			"hosts-data": {{ID: AllHostsAreReadyToInstall, Status: ValidationSuccess, Message: "All hosts in the cluster are ready to install."}},
		}
		current := ValidationsStatus{
			"hosts-data": {{ID: AllHostsAreReadyToInstall, Status: ValidationFailure, Message: message}},
		}
		mockMetrics.EXPECT().ClusterValidationChanged(models.ClusterValidationIDAllHostsAreReadyToInstall)
		mockEvents.EXPECT().SendClusterEvent(gomock.Any(), eventstest.NewEventMatcher(
			eventstest.WithNameMatcher(eventgen.ClusterValidationFailedEventName),
			eventstest.WithMessageContainsMatcher("Cluster validation 'all-hosts-are-ready-to-install' that used to succeed is now failing"),
		)).Times(1)
		manager.reportValidationStatusChanged(context.Background(), cluster, current, previous)

		cluster.Hosts[0].Status = swag.String(models.HostStatusKnown)
		status, _ = validator.allHostsAreReadyToInstall(newClusterValidationContext(cluster, nil))
		Expect(status).To(Equal(ValidationSuccess))
	})
})
