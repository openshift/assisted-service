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
	"github.com/openshift/assisted-service/models"
	"github.com/pkg/errors"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

// The API test looks for prepare_installation_failed once install-config
// generation returns an error. That recording happens in HandlePreInstallError.
var _ = Describe("test_prepare_installation_invalid_override_config", func() {
	var (
		ctx        = context.Background()
		db         *gorm.DB
		dbName     string
		ctrl       *gomock.Controller
		mockEvents *eventsapi.MockHandler
		capi       API
		clusterID  strfmt.UUID
	)

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		ctrl = gomock.NewController(GinkgoT())
		mockEvents = eventsapi.NewMockHandler(ctrl)
		capi = NewManager(getDefaultConfig(), common.GetTestLog(), db, commontesting.GetDummyNotificationStream(ctrl),
			mockEvents, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, nil)
		clusterID = strfmt.UUID(uuid.New().String())
		Expect(db.Create(&common.Cluster{Cluster: models.Cluster{
			ID:     &clusterID,
			Status: swag.String(models.ClusterStatusPreparingForInstallation),
		}}).Error).To(Succeed())
	})

	AfterEach(func() {
		ctrl.Finish()
		common.DeleteTestDB(db, dbName)
	})

	It("records prepare_installation_failed when install-config generation fails", func() {
		reason := "failed generating install config for cluster " + clusterID.String()
		mockEvents.EXPECT().SendClusterEvent(gomock.Any(), eventstest.NewEventMatcher(
			eventstest.WithNameMatcher(eventgen.PrepareInstallationFailedEventName),
			eventstest.WithMessageContainsMatcher("Failed to prepare the installation due to an unexpected error: failed generating install config"),
		)).Times(1)

		capi.HandlePreInstallError(ctx, &common.Cluster{Cluster: models.Cluster{ID: &clusterID}}, errors.Errorf("%s", reason))

		var stored models.Cluster
		Expect(db.Take(&stored, "id = ?", clusterID).Error).To(Succeed())
		Expect(stored.LastInstallationPreparation.Status).To(Equal(models.LastInstallationPreparationStatusFailed))
		Expect(stored.LastInstallationPreparation.Reason).To(ContainSubstring("failed generating install config"))
	})
})
