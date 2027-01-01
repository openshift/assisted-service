package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/ginkgo/extensions/table"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	"github.com/openshift/assisted-service/internal/common"
	eventgen "github.com/openshift/assisted-service/internal/common/events"
	commontesting "github.com/openshift/assisted-service/internal/common/testing"
	eventsapi "github.com/openshift/assisted-service/internal/events/api"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/auth"
	"github.com/openshift/assisted-service/pkg/ocm"
	"github.com/openshift/assisted-service/pkg/requestid"
	"github.com/openshift/assisted-service/restapi"
	"github.com/openshift/assisted-service/restapi/operations/events"
	"github.com/patrickmn/go-cache"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/thoas/go-funk"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

var _ = Describe("Add event", func() {
	const (
		eventMessage    = "Event message"
		eventName       = "EventName"
		severityInfo    = "info"
		severityWarning = "warning"
	)
	var (
		ctrl       *gomock.Controller
		db         *gorm.DB
		theEvents  eventsapi.Handler
		dbName     string
		api        *Api
		inputEvent *models.Event
	)
	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		ctrl = gomock.NewController(GinkgoT())
		log := logrus.WithField("pkg", "events")
		theEvents = New(db, nil, commontesting.GetDummyNotificationStream(ctrl), log)
		cfg := &auth.Config{AuthType: auth.TypeRHSSO, EnableOrgTenancy: true}
		authz_handler := auth.NewAuthzHandler(cfg, nil, logrus.New(), db)
		theEvents.(*Events).authz = authz_handler
		api = &Api{handler: theEvents, log: log, db: db}
		inputEvent = &models.Event{
			Message:  swag.String(eventMessage),
			Name:     eventName,
			Category: "",
			Severity: swag.String(severityInfo),
		}
	})
	AfterEach(func() {
		ctrl.Finish()
		common.DeleteTestDB(db, dbName)
	})
	validateDbEvent := func(srcEvent, dbEvent *models.Event, category string) {
		Expect(srcEvent.ClusterID).To(Equal(dbEvent.ClusterID))
		Expect(srcEvent.HostID).To(Equal(dbEvent.HostID))
		Expect(srcEvent.InfraEnvID).To(Equal(dbEvent.InfraEnvID))
		Expect(srcEvent.Name).To(Equal(dbEvent.Name))
		Expect(srcEvent.Message).To(Equal(dbEvent.Message))
		Expect(dbEvent.EventTime).ToNot(BeNil())
		Expect(dbEvent.Category).To(Equal(category))
		Expect(time.Time(*dbEvent.EventTime)).To(BeTemporally("~", time.Now(), 100*time.Millisecond))
	}
	marshal := func(v interface{}) string {
		b, err := json.Marshal(v)
		Expect(err).ToNot(HaveOccurred())
		return string(b)
	}
	unmarshal := func(s string) interface{} {
		var v interface{}
		Expect(json.Unmarshal([]byte(s), &v)).ToNot(HaveOccurred())
		return v
	}

	addAndVerify := func(category string, m map[string]interface{}) {
		ret := api.V2TriggerEvent(context.Background(), events.V2TriggerEventParams{
			TriggerEventParams: inputEvent,
		})
		Expect(ret).To(Equal(events.NewV2TriggerEventCreated()))
		var events []*common.Event
		Expect(db.Find(&events).Error).ToNot(HaveOccurred())
		Expect(events).To(HaveLen(1))
		dbEvent := &events[0].Event
		validateDbEvent(inputEvent, dbEvent, category)
		if m != nil {
			Expect(unmarshal(dbEvent.Props)).To(Equal(m))
		}
	}

	It("Cluster event", func() {
		clusterId := strfmt.UUID(uuid.New().String())
		inputEvent.ClusterID = &clusterId
		addAndVerify(models.EventCategoryUser, nil)
	})
	It("Cluster event - explicit user category", func() {
		clusterId := strfmt.UUID(uuid.New().String())
		inputEvent.ClusterID = &clusterId
		inputEvent.Category = models.EventCategoryUser
		addAndVerify(models.EventCategoryUser, nil)
	})

	It("Cluster event - explicit metrics category", func() {
		clusterId := strfmt.UUID(uuid.New().String())
		inputEvent.ClusterID = &clusterId
		inputEvent.Category = models.EventCategoryMetrics
		addAndVerify(models.EventCategoryMetrics, nil)
	})

	It("Cluster event - bad category", func() {
		clusterId := strfmt.UUID(uuid.New().String())
		inputEvent.ClusterID = &clusterId
		inputEvent.Category = "bad-category"
		ret := api.V2TriggerEvent(context.Background(), events.V2TriggerEventParams{
			TriggerEventParams: inputEvent,
		})
		Expect(ret).To(BeAssignableToTypeOf(&common.ApiErrorResponse{}))
		Expect(ret.(*common.ApiErrorResponse).Code()).To(Equal(int32(http.StatusBadRequest)))
	})

	It("Infraenv event", func() {
		infraenvId := strfmt.UUID(uuid.New().String())
		inputEvent.InfraEnvID = &infraenvId
		inputEvent.Severity = swag.String(severityWarning)
		addAndVerify(models.EventCategoryUser, nil)
	})

	It("Host event with map props", func() {
		m := map[string]interface{}{
			"key1": "val1",
			"key2": 2.0,
		}
		infraenvId := strfmt.UUID(uuid.New().String())
		hostId := strfmt.UUID(uuid.New().String())
		inputEvent.InfraEnvID = &infraenvId
		inputEvent.HostID = &hostId
		inputEvent.Props = marshal(m)
		addAndVerify(models.EventCategoryUser, m)
	})

	It("Host event with list props", func() {
		m := map[string]interface{}{
			"key1": "val1",
			"key2": 2.0,
		}
		infraenvId := strfmt.UUID(uuid.New().String())
		hostId := strfmt.UUID(uuid.New().String())
		inputEvent.InfraEnvID = &infraenvId
		inputEvent.HostID = &hostId
		inputEvent.Props = marshal([]interface{}{"key1", "val1", "key2", 2})
		addAndVerify(models.EventCategoryUser, m)
	})
})

var _ = Describe("Events library", func() {
	var (
		ctrl      *gomock.Controller
		db        *gorm.DB
		theEvents eventsapi.Handler
		dbName    string
		cluster1  = strfmt.UUID("46a8d745-dfce-4fd8-9df0-549ee8eabb3d")
		cluster2  = strfmt.UUID("60415d9c-7c44-4978-89f5-53d510b03a47")
		infraEnv1 = strfmt.UUID("46a8d745-dfce-4a69-9df0-a0c627217f3e")
		infraEnv2 = strfmt.UUID("705c994b-eaa0-4b77-880b-66d4cd34cb4e")
		host      = strfmt.UUID("1e45d128-4a69-4e71-9b50-a0c627217f3e")
		host2     = strfmt.UUID("ad647798-a7af-4b1d-b96e-69f1beb9b4c3")
		i1        common.InfraEnv
		i2        common.InfraEnv
	)
	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		ctrl = gomock.NewController(GinkgoT())
		theEvents = New(db, nil, commontesting.GetDummyNotificationStream(ctrl), logrus.WithField("pkg", "events"))
		c1 := common.Cluster{Cluster: models.Cluster{ID: &cluster1, OpenshiftClusterID: strfmt.UUID(uuid.New().String()), UserName: "user1", OrgID: "org1"}}
		Expect(db.Create(&c1).Error).ShouldNot(HaveOccurred())
		c2 := common.Cluster{Cluster: models.Cluster{ID: &cluster2, OpenshiftClusterID: strfmt.UUID(uuid.New().String()), UserName: "user2", OrgID: "org1"}}
		Expect(db.Create(&c2).Error).ShouldNot(HaveOccurred())
		i1 = common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnv1, UserName: "user1", OrgID: "org1"}}
		Expect(db.Create(&i1).Error).ShouldNot(HaveOccurred())
		i2 = common.InfraEnv{InfraEnv: models.InfraEnv{ID: &infraEnv2, UserName: "user2", OrgID: "org1"}}
		Expect(db.Create(&i2).Error).ShouldNot(HaveOccurred())
	})
	numOfEventsRetrieved := func(clusterID *strfmt.UUID, HostIds []strfmt.UUID, infraEnvID *strfmt.UUID) int {
		response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(clusterID, HostIds, infraEnvID))
		Expect(err).Should(BeNil())
		return len(response.GetEvents())
	}

	Context("Initially", func() {
		It("No events for cluster1 ", func() {
			nEvents := numOfEventsRetrieved(&cluster1, nil, nil)
			Expect(nEvents).Should(Equal(0))
		})
		It("No events for cluster2 ", func() {
			nEvents := numOfEventsRetrieved(&cluster2, nil, nil)
			Expect(nEvents).Should(Equal(0))
		})

	})

	Context("With events", func() {
		It("Adding a cluster event", func() {
			theEvents.V2AddEvent(context.TODO(), &cluster1, nil, nil,
				eventgen.ClusterRegistrationSucceededEventName, models.EventSeverityInfo, "the event1", time.Now())
			Expect(numOfEventsRetrieved(&cluster1, nil, nil)).Should(Equal(1))
			Expect(numOfEventsRetrieved(&cluster2, nil, nil)).Should(Equal(0))

			response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil))
			evs := response.GetEvents()
			Expect(err).Should(BeNil())
			Expect(evs[0]).Should(WithMessage(swag.String("the event1")))
			Expect(evs[0]).Should(WithSeverity(swag.String(models.EventSeverityInfo)))

			theEvents.V2AddEvent(context.TODO(), &cluster2, nil, nil,
				eventgen.ClusterRegistrationSucceededEventName, models.EventSeverityInfo, "event2", time.Now())
			Expect(numOfEventsRetrieved(&cluster1, nil, nil)).Should(Equal(1))
			Expect(numOfEventsRetrieved(&cluster2, nil, nil)).Should(Equal(1))
		})

		It("Adding a host event ", func() {
			test_host := &common.Host{
				KubeKeyNamespace: "test_namespace",
				Host: models.Host{
					ID:         &host,
					InfraEnvID: infraEnv1,
				},
			}
			Expect(db.Create(&test_host).Error).ShouldNot(HaveOccurred())
			theEvents.V2AddEvent(context.TODO(), &cluster1, nil, nil,
				eventgen.HostRegistrationSucceededEventName, models.EventSeverityInfo, "event1", time.Now())
			Expect(numOfEventsRetrieved(&cluster1, nil, nil)).Should(Equal(1))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, nil)).Should(Equal(0))

			theEvents.V2AddEvent(context.TODO(), &cluster1, &host, nil, eventgen.HostRegistrationSucceededEventName, models.EventSeverityInfo, "event2", time.Now())
			Expect(numOfEventsRetrieved(&cluster1, nil, nil)).Should(Equal(2))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, nil)).Should(Equal(1))
		})

		It("Adding same event multiple times", func() {
			t1 := time.Now().Add(-1 * time.Second) // 1 second ago
			theEvents.V2AddEvent(context.TODO(), &cluster1, nil, nil,
				eventgen.ClusterRegistrationSucceededEventName, models.EventSeverityInfo, "event1", t1)
			Expect(numOfEventsRetrieved(&cluster1, nil, nil)).Should(Equal(1))
			response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil))
			evs := response.GetEvents()
			Expect(err).Should(BeNil())
			Expect(evs[0]).Should(WithMessage(swag.String("event1")))
			Expect(evs[0]).Should(WithTime(t1))
			Expect(evs[0]).Should(WithSeverity(swag.String(models.EventSeverityInfo)))

			t2 := time.Now()
			theEvents.V2AddEvent(context.TODO(), &cluster1, nil, nil,
				eventgen.ClusterRegistrationSucceededEventName, models.EventSeverityInfo, "event1", t2)
			Expect(numOfEventsRetrieved(&cluster1, nil, nil)).Should(Equal(2))

			response, err = theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil))
			Expect(err).Should(BeNil())
			evs = response.GetEvents()
			Expect(evs[0]).Should(WithMessage(swag.String("event1")))
			Expect(evs[0]).Should(WithTime(t1))
			Expect(evs[0]).Should(WithSeverity(swag.String(models.EventSeverityInfo)))

			Expect(numOfEventsRetrieved(&cluster2, nil, nil)).Should(Equal(0))
		})

		It("Should only list host specific events if infraenv for that host is present", func() {
			// Create a host and link it to an infraEnv
			h := models.Host{InfraEnvID: infraEnv1, ID: &host}
			Expect(db.Create(&h).Error).ShouldNot(HaveOccurred())

			// Generate some events for this host and infraenv combination
			for i := 1; i <= 10; i++ {
				theEvents.V2AddEvent(context.TODO(), nil, &host, &infraEnv1,
					eventgen.HostRegistrationFailedEventName, models.EventSeverityInfo, fmt.Sprintf("Registration failed event %d:", i), time.Now())
			}
			Expect(numOfEventsRetrieved(nil, []strfmt.UUID{host}, nil)).Should(Equal(10))

			// Delete the infraenv
			Expect(db.Delete(&i1).Error).ShouldNot(HaveOccurred())
			// Delete the host
			Expect(db.Delete(&h).Error).ShouldNot(HaveOccurred())
			// Recreate the host with a different infraenv
			h = models.Host{InfraEnvID: infraEnv2, ID: &host}
			Expect(db.Create(&h).Error).ShouldNot(HaveOccurred())

			// Generate some events for the same host under the new infraenv
			for i := 1; i <= 9; i++ {
				theEvents.V2AddEvent(context.TODO(), nil, &host, &infraEnv2,
					eventgen.HostRegistrationFailedEventName, models.EventSeverityInfo, fmt.Sprintf("Registration failed event %d:", i), time.Now())
			}
			// We should expect only the events for the new infraenv under the same host id
			Expect(numOfEventsRetrieved(nil, []strfmt.UUID{host}, nil)).Should(Equal(9))
		})
	})

	Context("events with request ID", func() {
		It("events with request ID", func() {
			ctx := context.Background()
			rid1 := uuid.New().String()
			ctx = requestid.ToContext(ctx, rid1)
			test_host := &common.Host{
				KubeKeyNamespace: "test_namespace",
				Host: models.Host{
					ID:         &host,
					InfraEnvID: infraEnv1,
				},
			}
			Expect(db.Create(&test_host).Error).ShouldNot(HaveOccurred())
			theEvents.V2AddEvent(ctx, &cluster1, &host, nil, eventgen.HostRegistrationSucceededEventName, models.EventSeverityInfo, "event1", time.Now())
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, nil)).Should(Equal(1))

			response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil))
			Expect(err).Should(BeNil())
			evs := response.GetEvents()
			Expect(evs[0]).Should(WithMessage(swag.String("event1")))
			Expect(evs[0]).Should(WithRequestID(rid1))
			Expect(evs[0]).Should(WithSeverity(swag.String(models.EventSeverityInfo)))

			response, err = theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, []strfmt.UUID{host}, nil))
			Expect(err).Should(BeNil())
			evs = response.GetEvents()
			Expect(evs[0]).Should(WithMessage(swag.String("event1")))
			Expect(evs[0]).Should(WithRequestID(rid1))
			Expect(evs[0]).Should(WithSeverity(swag.String(models.EventSeverityInfo)))
		})
	})

	Context("additional properties", func() {
		It("multiple properties", func() {
			theEvents.V2AddMetricsEvent(context.TODO(), &cluster1, nil, nil, "fake_event", models.EventSeverityInfo, "e1", time.Now(),
				"p1", "abcd", "p2", 6.0)
			response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil, models.EventCategoryMetrics))
			Expect(err).Should(BeNil())
			evs := response.GetEvents()
			Expect(len(evs)).Should(Equal(1))
			Expect(evs[0]).Should(WithProperty("p1", "abcd"))
			Expect(evs[0]).Should(WithProperty("p2", 6.0))
		})

		It("map properties", func() {
			var props = map[string]interface{}{"p1": "abcd"}
			theEvents.V2AddEvent(context.TODO(), &cluster1, nil, nil, "fake_event", models.EventSeverityInfo, "e1", time.Now(),
				props)
			response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil, models.EventCategoryUser))
			Expect(err).Should(BeNil())
			evs := response.GetEvents()
			Expect(len(evs)).Should(Equal(1))
			Expect(evs[0]).Should(WithProperty("p1", "abcd"))
		})

		It("bad properties", func() {
			theEvents.V2AddMetricsEvent(context.TODO(), &cluster1, nil, nil, "fake_event", models.EventSeverityInfo, "e1", time.Now(),
				"p1")
			response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil, models.EventCategoryMetrics))
			Expect(err).Should(BeNil())
			evs := response.GetEvents()
			Expect(len(evs)).Should(Equal(1))
			Expect(evs[0].Props).Should(Equal(""))
		})
	})

	Context("event category", func() {
		BeforeEach(func() {
			for _, s := range eventsapi.DefaultEventCategories {
				theEvents.V2AddEvent(context.TODO(), &cluster1, nil, nil, "fake_event", models.EventSeverityInfo, s, time.Now())
			}
			theEvents.V2AddMetricsEvent(context.TODO(), &cluster1, nil, nil, "fake_event", models.EventSeverityInfo, "metrics", time.Now())
		})
		It("GetEvents with default category", func() {
			response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil))
			Expect(err).Should(BeNil())
			evs := response.GetEvents()
			Expect(len(evs)).Should(Equal(len(eventsapi.DefaultEventCategories)))
		})
		It("GetEvents with selected category", func() {
			response, err := theEvents.V2GetEvents(context.TODO(), common.GetDefaultV2GetEventsParams(&cluster1, nil, nil, models.EventCategoryMetrics))
			Expect(err).Should(BeNil())
			evs := response.GetEvents()
			Expect(len(evs)).Should(Equal(1))
			Expect(*evs[0].Message).Should(Equal("metrics"))
		})
	})

	Context("authorization", func() {
		var ctx context.Context
		var cluster3 strfmt.UUID

		BeforeEach(func() {
			ctx = context.TODO()
			cluster3 = strfmt.UUID(uuid.New().String())
			c3 := common.Cluster{Cluster: models.Cluster{ID: &cluster3, OpenshiftClusterID: strfmt.UUID(uuid.New().String()), UserName: "user1", OrgID: "org3"}}
			Expect(db.Create(&c3).Error).ShouldNot(HaveOccurred())

			host1 := common.Host{Host: models.Host{ID: &host, InfraEnvID: infraEnv1, ClusterID: &cluster1}}
			Expect(db.Create(&host1).Error).ShouldNot(HaveOccurred())

			theEvents.V2AddEvent(ctx, &cluster1, nil, nil,
				"cluster1-org1", models.EventSeverityInfo, "msg", time.Now())
			theEvents.V2AddEvent(ctx, &cluster2, nil, nil,
				"cluster2-org1", models.EventSeverityInfo, "msg", time.Now())
			theEvents.V2AddEvent(ctx, &cluster3, nil, nil,
				"cluster3-org3", models.EventSeverityInfo, "msg", time.Now())
			theEvents.V2AddEvent(ctx, nil, nil, &infraEnv1,
				"unbound-infra1-org1", models.EventSeverityInfo, "msg", time.Now())
			theEvents.V2AddEvent(ctx, nil, &host, &infraEnv1,
				"unbound-host-infra1-org1", models.EventSeverityInfo, "msg", time.Now())
			theEvents.V2AddEvent(ctx, &cluster1, &host, &infraEnv1,
				"bound-host-on-cluster1-infra1-org1", models.EventSeverityInfo, "msg", time.Now())
		})

		JustBeforeEach(func() {
			//inject RHSSO authorizer to the event handler
			cfg := &auth.Config{AuthType: auth.TypeRHSSO, EnableOrgTenancy: true}
			// Existing organization-wide visibility is available to provisioners.
			client := &ocm.Client{Cache: cache.New(time.Minute, time.Minute)}
			client.Cache.Set("assisted-installer-create:user1", true, cache.DefaultExpiration)
			authz_handler := auth.NewAuthzHandler(cfg, client, logrus.New(), db)
			theEvents.(*Events).authz = authz_handler
		})

		hasEvent := func(events []*common.Event, name string) bool {
			eventNames := funk.Map(events, func(ev *common.Event) string {
				return ev.Name
			}).([]string)
			return funk.ContainsString(eventNames, name)
		}
		Context("with admin role", func() {
			BeforeEach(func() {
				payload := &ocm.AuthPayload{}
				payload.Role = ocm.AdminRole
				ctx = context.WithValue(context.TODO(), restapi.AuthKey, payload)
			})
			It("gets all events", func() {
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, nil, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(6))
			})

			It("gets cluster's events when specifying cluster", func() {
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&cluster1, nil, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(2))
				Expect(hasEvent(evs, "cluster1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "bound-host-on-cluster1-infra1-org1")).To(BeTrue())
			})

			It("gets infra-env's events when specifying infra-env", func() {
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, nil, &infraEnv1))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(3))
				Expect(hasEvent(evs, "unbound-infra1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "unbound-host-infra1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "bound-host-on-cluster1-infra1-org1")).To(BeTrue())

			})
			It("gets hosts's events when specifying host", func() {
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, []strfmt.UUID{host}, &infraEnv1))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(2))
				Expect(hasEvent(evs, "unbound-host-infra1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "bound-host-on-cluster1-infra1-org1")).To(BeTrue())
			})

			It("non-existing id returns empty list", func() {
				id := strfmt.UUID(uuid.New().String())
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&id, nil, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(0))
			})
		})

		Context("with user role", func() {
			BeforeEach(func() {
				payload := &ocm.AuthPayload{}
				payload.Role = ocm.UserRole
				payload.Username = "user1"
				payload.Organization = "org1"
				ctx = context.WithValue(context.TODO(), restapi.AuthKey, payload)
			})
			It("gets events on own clusters", func() {
				By("strictly own cluster")
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&cluster1, nil, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(2))
				Expect(hasEvent(evs, "cluster1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "bound-host-on-cluster1-infra1-org1")).To(BeTrue())

				By("cluster owned by another user on the same org")
				response, err = theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&cluster2, nil, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs = response.GetEvents()
				Expect(len(evs)).To(Equal(1))
				Expect(hasEvent(evs, "cluster2-org1")).To(BeTrue())
			})

			It("cannot get events across orgs", func() {
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&cluster3, nil, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(0))
			})

			It("get events on own infra_env", func() {
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, nil, &infraEnv1))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(3))
				Expect(hasEvent(evs, "unbound-infra1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "unbound-host-infra1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "bound-host-on-cluster1-infra1-org1")).To(BeTrue())
			})

			It("gets own events on bound host", func() {
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&cluster1, []strfmt.UUID{host}, &infraEnv1))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(1))
				Expect(hasEvent(evs, "bound-host-on-cluster1-infra1-org1")).To(BeTrue())
			})

			It("gets own events on host with non bound infra-env", func() {
				//returns all events of host (bound and unbound)
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, []strfmt.UUID{host}, &infraEnv1))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(2))
				Expect(hasEvent(evs, "unbound-host-infra1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "bound-host-on-cluster1-infra1-org1")).To(BeTrue())
			})

			It("get own events on host by query the host id alone", func() {
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, []strfmt.UUID{host}, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(2))
				Expect(hasEvent(evs, "unbound-host-infra1-org1")).To(BeTrue())
				Expect(hasEvent(evs, "bound-host-on-cluster1-infra1-org1")).To(BeTrue())
			})

			It("can not get all events", func() {
				//This kind of query is restricted to admins only.
				//In reality, it only used by the ELK server
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, nil, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(0))
			})

			It("non-existing returns empty list", func() {
				id := strfmt.UUID(uuid.New().String())
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&id, nil, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(0))
			})

			It("can fetch events by host id when org tenancy is not enabled", func() {
				cfg := &auth.Config{AuthType: auth.TypeRHSSO, EnableOrgTenancy: false}
				authz_handler := auth.NewAuthzHandler(cfg, nil, logrus.New(), db)
				theEvents.(*Events).authz = authz_handler
				response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, []strfmt.UUID{host}, nil))
				Expect(err).ShouldNot(HaveOccurred())
				evs := response.GetEvents()
				Expect(len(evs)).To(Equal(2))
			})

			It("can fetch events with deleted_hosts=true without ambiguity on deleted_at", func() {
				cfg := &auth.Config{AuthType: auth.TypeRHSSO, EnableOrgTenancy: false}
				authz_handler := auth.NewAuthzHandler(cfg, nil, logrus.New(), db)
				theEvents.(*Events).authz = authz_handler

				params := common.GetDefaultV2GetEventsParams(&cluster1, nil, nil)
				trueVal := true
				params.DeletedHosts = &trueVal

				response, err := theEvents.V2GetEvents(ctx, params)
				Expect(err).ShouldNot(HaveOccurred(), "expected no error when querying with deleted_hosts=true")

				evs := response.GetEvents()
				Expect(evs).NotTo(BeNil())
			})
		})
	})

	Context("Limits", func() {
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		DescribeTable(
			"Discards event if sent multiple times",
			func(count int) {
				for i := 0; i < count; i++ {
					theEvents.V2AddEvent(
						ctx,
						&cluster1,
						&host,
						&infraEnv1,
						eventgen.UpgradeAgentFailedEventName,
						models.EventSeverityError,
						"Upgrade failed",
						time.Now(),
					)
				}
				response, err := theEvents.V2GetEvents(
					ctx,
					common.GetDefaultV2GetEventsParams(&cluster1, []strfmt.UUID{host}, &infraEnv1, models.EventCategoryUser),
				)
				Expect(err).ToNot(HaveOccurred())
				events := response.GetEvents()
				Expect(events).To(HaveLen(1))
			},
			Entry("Twice", 2),
			Entry("Ten times", 10),
			Entry("Many times", 42),
		)

		It("Doesn't discard events from different clusters", func() {
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host,
				&infraEnv1,
				eventgen.UpgradeAgentFailedEventName,
				models.EventSeverityError,
				"Upgrade failed",
				time.Now(),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster2,
				&host2,
				&infraEnv2,
				eventgen.UpgradeAgentFailedEventName,
				models.EventSeverityError,
				"Upgrade failed",
				time.Now(),
			)
			response, err := theEvents.V2GetEvents(
				ctx,
				common.GetDefaultV2GetEventsParams(&cluster1, []strfmt.UUID{host}, &infraEnv1, models.EventCategoryUser),
			)
			Expect(err).ToNot(HaveOccurred())
			events1 := response.GetEvents()
			Expect(events1).To(HaveLen(1))
			response, err = theEvents.V2GetEvents(
				ctx,
				common.GetDefaultV2GetEventsParams(&cluster2, []strfmt.UUID{host2}, &infraEnv2, models.EventCategoryUser),
			)
			Expect(err).ToNot(HaveOccurred())
			events2 := response.GetEvents()
			Expect(events2).To(HaveLen(1))
		})

		It("Doesn't discard event that doesn't exceed limit", func() {
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host,
				&infraEnv1,
				eventgen.UpgradeAgentFailedEventName,
				models.EventSeverityError,
				"Upgrade failed",
				time.Now().Add(-2*time.Hour),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host,
				&infraEnv1,
				eventgen.UpgradeAgentFailedEventName,
				models.EventSeverityError,
				"Upgrade failed",
				time.Now(),
			)
			response, err := theEvents.V2GetEvents(
				ctx,
				common.GetDefaultV2GetEventsParams(&cluster1, []strfmt.UUID{host}, &infraEnv1, models.EventCategoryUser),
			)
			Expect(err).ToNot(HaveOccurred())
			events := response.GetEvents()
			Expect(events).To(HaveLen(2))
		})

		It("Doesn't discard events that don't have limits", func() {
			for i := 0; i < 2; i++ {
				theEvents.V2AddEvent(
					ctx,
					&cluster1,
					&host,
					&infraEnv1,
					eventgen.ClusterInstallationCompletedEventName,
					models.EventSeverityInfo,
					"Installation completed",
					time.Now(),
				)
			}
			response, err := theEvents.V2GetEvents(
				ctx,
				common.GetDefaultV2GetEventsParams(&cluster1, []strfmt.UUID{host}, &infraEnv1, models.EventCategoryUser),
			)
			Expect(err).ToNot(HaveOccurred())
			events := response.GetEvents()
			Expect(events).To(HaveLen(2))
		})
	})

	Context("Pagination", func() {
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		BeforeEach(func() {
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host,
				&infraEnv1,
				eventgen.ClusterInstallationCompletedEventName,
				models.EventSeverityInfo,
				"Installation completed",
				time.Date(2023, 2, 21, 20, 0, 0, 0, time.UTC),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host,
				&infraEnv1,
				eventgen.ClusterInstallationFailedEventName,
				models.EventSeverityInfo,
				"Installation failed",
				time.Date(2023, 2, 21, 30, 0, 0, 0, time.UTC),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host,
				&infraEnv1,
				eventgen.ClusterInstallationCanceledEventName,
				models.EventSeverityInfo,
				"Installation canceled",
				time.Date(2023, 2, 21, 40, 0, 0, 0, time.UTC),
			)
		})

		// limit = -1 means no limit
		It("Get all events ascending order", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				common.GetDefaultV2GetEventsParams(&cluster1, []strfmt.UUID{host}, &infraEnv1, models.EventCategoryUser),
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(3))
			Expect(*events[0].Message).To(Equal("Installation completed"))
		})

		// Get second event
		It("limit: 1, offset: 1", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Limit:      swag.Int64(1),
					Offset:     swag.Int64(1),
					Categories: []string{models.EventCategoryUser},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Name).To(Equal(eventgen.ClusterInstallationFailedEventName))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
		})

		// Page size is larger than number of events left - should return all events left
		It("limit: 3, offset: 1", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Limit:      swag.Int64(3),
					Offset:     swag.Int64(1),
					Categories: []string{models.EventCategoryUser},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(2))
			Expect(events[0].Name).To(Equal(eventgen.ClusterInstallationFailedEventName))
			Expect(events[1].Name).To(Equal(eventgen.ClusterInstallationCanceledEventName))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
		})

		// Limit is negative - should be set to default (currently 5000)
		It("limit: -10, offset: 0", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Limit:      swag.Int64(-10),
					Offset:     swag.Int64(0),
					Categories: []string{models.EventCategoryUser},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(3))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
		})

		// Offset is negative - Should start from first page
		It("limit: 2, offset: -2", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Limit:      swag.Int64(2),
					Offset:     swag.Int64(-2),
					Categories: []string{models.EventCategoryUser},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(2))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
		})

		// Offset is larger than number of records - should return empty list of events
		It("limit: 2, offset: 4", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Limit:      swag.Int64(2),
					Offset:     swag.Int64(4),
					Categories: []string{models.EventCategoryUser},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(0))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
		})

		// No limit - should be set to default (currently 5000)
		It("limit: nil, offset: 1", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Limit:      nil,
					Offset:     swag.Int64(1),
					Categories: []string{models.EventCategoryUser},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(2))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
		})

		// limit is 0 - should return empty list
		It("limit: 0, offset: 2", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Limit:      swag.Int64(0),
					Offset:     swag.Int64(2),
					Categories: []string{models.EventCategoryUser},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(0))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
		})

		// No offset - should be set to 0
		It("limit: 1, offset: nil", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Limit:      swag.Int64(1),
					Offset:     nil,
					Categories: []string{models.EventCategoryUser},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(1))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
		})

		It("descending order", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host},
					InfraEnvID: &infraEnv1,
					Categories: []string{models.EventCategoryUser},
					Order:      swag.String("descending"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			Expect(events).To(HaveLen(3))
			Expect(numOfEventsRetrieved(&cluster1, []strfmt.UUID{host}, &infraEnv1)).To(Equal(3))
			Expect(*events[0].Message).To(Equal("Installation canceled"))
			Expect(*events[1].Message).To(Equal("Installation failed"))
			Expect(*events[2].Message).To(Equal("Installation completed"))
		})
	})

	Context("Filtering", func() {

		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
			deletedHostID1 := strfmt.UUID("1e45d128-4a69-4e71-9b50-b7e289a09d9a")
			deletedHost1 := &common.Host{
				Host: models.Host{
					ID:         &deletedHostID1,
					ClusterID:  &cluster1,
					InfraEnvID: infraEnv1,
					DeletedAt:  gorm.DeletedAt{Time: time.Now(), Valid: true},
				},
			}
			db.Create(&deletedHost1)
			deletedHostID2 := strfmt.UUID("2a635bca-29ac-34bc-12ad-ac38475abc12")
			deletedHost2 := &common.Host{
				Host: models.Host{
					ID:         &deletedHostID2,
					ClusterID:  &cluster1,
					InfraEnvID: infraEnv1,
					DeletedAt:  gorm.DeletedAt{Time: time.Now(), Valid: true},
				},
			}
			db.Create(&deletedHost2)

			// hosts events

			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host,
				&infraEnv1,
				eventgen.ClusterInstallationCompletedEventName,
				models.EventSeverityInfo,
				"Installation completed",
				time.Date(2023, 2, 21, 20, 0, 0, 0, time.UTC),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host,
				&infraEnv1,
				eventgen.ClusterInstallationFailedEventName,
				models.EventSeverityWarning,
				"Installation failed",
				time.Date(2023, 2, 21, 30, 0, 0, 0, time.UTC),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host2,
				&infraEnv1,
				eventgen.ClusterInstallationCanceledEventName,
				models.EventSeverityError,
				"Installation canceled",
				time.Date(2023, 2, 21, 40, 0, 0, 0, time.UTC),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				&host2,
				&infraEnv1,
				eventgen.ClusterInstallationCanceledEventName,
				models.EventSeverityCritical,
				"Upgrade failed",
				time.Date(2023, 2, 21, 50, 0, 0, 0, time.UTC),
			)

			// cluster level events

			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				nil,
				nil,
				eventgen.ClusterPrepareInstallationStartedEventName,
				models.EventSeverityInfo,
				"Cluster installation prepare",
				time.Date(2023, 2, 22, 0, 0, 0, 0, time.UTC),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				nil,
				nil,
				eventgen.ClusterInstallationCompletedEventName,
				models.EventSeverityWarning,
				"Cluster installation completed",
				time.Date(2023, 2, 22, 10, 0, 0, 0, time.UTC),
			)
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				nil,
				nil,
				eventgen.ClusterInstallationCompletedEventName,
				models.EventSeverityError,
				"Cluster installation not completed",
				time.Date(2023, 2, 22, 10, 0, 0, 0, time.UTC),
			)

			// deleted hosts events

			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				deletedHost1.ID,
				&infraEnv1,
				eventgen.HostCancelInstallationFailedEventName,
				models.EventSeverityInfo,
				"Host cancel installation failed",
				time.Date(2023, 2, 21, 30, 0, 0, 0, time.UTC),
			)

			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				deletedHost2.ID,
				&infraEnv1,
				eventgen.HostCancelInstallationFailedEventName,
				models.EventSeverityWarning,
				"Host disconnected",
				time.Date(2023, 2, 21, 30, 0, 0, 0, time.UTC),
			)

			// different cluster events

			theEvents.V2AddEvent(
				ctx,
				&cluster2,
				nil,
				nil,
				eventgen.ClusterInstallationCompletedEventName,
				models.EventSeverityCritical,
				"Cluster is not ready for installation",
				time.Date(2023, 2, 22, 20, 0, 0, 0, time.UTC),
			)
		})

		It("Get correct counts without filtering non severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					Severities: []string{models.EventSeverityWarning},
					Limit:      swag.Int64(2),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(3)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(1))
			Expect(events).To(HaveLen(2))
		})

		It("Get correct counts with filtering non severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					Severities: []string{models.EventSeverityInfo},
					Message:    swag.String("installation"),
					Limit:      swag.Int64(1),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(3)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					Severities: []string{models.EventSeverityInfo},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(3)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(1))
			Expect(events).To(HaveLen(3))
		})

		It("Filter by exact message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("Installation failed"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(2)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(2))
		})

		It("Filter by substring message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("failed"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(3)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(1))
			Expect(events).To(HaveLen(3))
		})

		It("Filter by message and severities", func() {

			responseNoMatch, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					Severities: []string{models.EventSeverityWarning},
					Message:    swag.String("Installation canceled"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := responseNoMatch.GetEvents()
			eventSeverityCount := responseNoMatch.GetEventSeverityCount()
			eventCount := responseNoMatch.GetEventCount()
			Expect(*eventCount).To(Equal(int64(0)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(0))

			responseMatch, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					Severities: []string{models.EventSeverityError},
					Message:    swag.String("Installation canceled"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = responseMatch.GetEvents()
			eventSeverityCount = responseMatch.GetEventSeverityCount()
			eventCount = responseMatch.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		// hosts_id and infra_env_id should be nil
		It("Filter with cluster level events flag", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(3)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(3))
		})

		It("Filter by deleted hosts", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(2)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(2))
		})

		It("Filter by hosts only", func() {
			response, err := theEvents.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&cluster1, []strfmt.UUID{host}, nil))
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(2)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(2))
		})

		It("Filter by cluster level and deleted hosts events flags", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					DeletedHosts: swag.Bool(true),
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(5)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(5))
		})

		It("Filter by cluster level events flag and specific hosts", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					HostIds:      []strfmt.UUID{host},
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(5)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(5))
		})

		It("Filter by deleted hosts events flag and specific hosts", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					HostIds:      []strfmt.UUID{host2},
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(4)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(1))
			Expect(events).To(HaveLen(4))
		})

		It("Filter by deleted hosts, cluster level events flag and specific hosts", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					HostIds:      []strfmt.UUID{host},
					ClusterLevel: swag.Bool(true),
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(7)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(7))
		})

		It("Filter by cluster level events flag and severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					Severities:   []string{models.EventSeverityInfo},
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by deleted hosts events flag and severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					Severities:   []string{models.EventSeverityInfo},
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by specific hosts and severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host2},
					Severities: []string{models.EventSeverityError},
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(1))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by specific hosts, severities and messages", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:  &cluster1,
					HostIds:    []strfmt.UUID{host2},
					Severities: []string{models.EventSeverityWarning},
					Message:    swag.String("Upgrade failed"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(0)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(1))
			Expect(events).To(HaveLen(0))
		})

		It("Filter by cluster level events, specific hosts events and severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					HostIds:      []strfmt.UUID{host2},
					Severities:   []string{models.EventSeverityError},
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(2)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(1))
			Expect(events).To(HaveLen(2))
		})

		It("Filter by cluster level events, deleted hosts events and severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					Severities:   []string{models.EventSeverityInfo},
					ClusterLevel: swag.Bool(true),
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(2)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(2))
		})

		It("Filter by specific hosts events, deleted hosts events and severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					Severities:   []string{models.EventSeverityInfo},
					HostIds:      []strfmt.UUID{host},
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(2)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(2))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(2))
		})

		It("Filter by cluster level events, deleted hosts, specific hosts events and severities", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					HostIds:      []strfmt.UUID{host},
					Severities:   []string{models.EventSeverityInfo},
					DeletedHosts: swag.Bool(true),
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(3)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(3))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(3))
		})

		It("Filter by cluster level events flag and message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					Message:      swag.String("Cluster installation completed"),
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by deleted hosts events flag and message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					Message:      swag.String("Host disconnected"),
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by specific hosts and message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					HostIds:   []strfmt.UUID{host2},
					Message:   swag.String("Installation canceled"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by cluster level events, specific hosts events and message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					HostIds:      []strfmt.UUID{host2},
					Message:      swag.String("Installation canceled"),
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by cluster level events, deleted hosts events and message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					Message:      swag.String("Cluster installation prepare"),
					ClusterLevel: swag.Bool(true),
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by specific hosts events, deleted hosts events and message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					Message:      swag.String("Installation canceled"),
					HostIds:      []strfmt.UUID{host2},
					DeletedHosts: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by cluster level events, deleted hosts, specific hosts events and message", func() {
			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID:    &cluster1,
					HostIds:      []strfmt.UUID{host2},
					Message:      swag.String("Installation canceled"),
					DeletedHosts: swag.Bool(true),
					ClusterLevel: swag.Bool(true),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))
		})

		It("Filter by message with wildcards", func() {
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				nil,
				nil,
				eventgen.ClusterInstallationCompletedEventName,
				models.EventSeverityInfo,
				"Host: jg-test-16386-master-1, reached installation stage Writing image to disk: 24_ rest",
				time.Date(2023, 2, 25, 40, 0, 0, 0, time.UTC),
			)

			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				nil,
				nil,
				eventgen.ClusterInstallationCompletedEventName,
				models.EventSeverityInfo,
				"Host: jg-test-16386-master-1, reached installation stage Writing image to disk: 24% rest",
				time.Date(2023, 2, 25, 50, 0, 0, 0, time.UTC),
			)

			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("%"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))

			response, err = theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("24%"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = response.GetEvents()
			eventSeverityCount = response.GetEventSeverityCount()
			eventCount = response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))

			response, err = theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("%%"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = response.GetEvents()
			eventSeverityCount = response.GetEventSeverityCount()
			eventCount = response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(0)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(0))

			response, err = theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("\\%"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = response.GetEvents()
			eventSeverityCount = response.GetEventSeverityCount()
			eventCount = response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(0)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(0))

			response, err = theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("_"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = response.GetEvents()
			eventSeverityCount = response.GetEventSeverityCount()
			eventCount = response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))

			response, err = theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("24_"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = response.GetEvents()
			eventSeverityCount = response.GetEventSeverityCount()
			eventCount = response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(1)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(1))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(1))

			response, err = theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("__"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = response.GetEvents()
			eventSeverityCount = response.GetEventSeverityCount()
			eventCount = response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(0)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(0))

			response, err = theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("\\_"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = response.GetEvents()
			eventSeverityCount = response.GetEventSeverityCount()
			eventCount = response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(0)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(0))
		})

		It("Filter by message with escape char ('\\')", func() {
			theEvents.V2AddEvent(
				ctx,
				&cluster1,
				nil,
				nil,
				eventgen.ClusterInstallationCompletedEventName,
				models.EventSeverityInfo,
				"Host: test-infra-cluster-bd49f89a-worker-1, reached installation stage Writing image to disk: 97%",
				time.Date(2023, 2, 25, 50, 0, 0, 0, time.UTC),
			)

			response, err := theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("\\"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events := response.GetEvents()
			eventSeverityCount := response.GetEventSeverityCount()
			eventCount := response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(0)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(0))

			response, err = theEvents.V2GetEvents(
				ctx,
				&common.V2GetEventsParams{
					ClusterID: &cluster1,
					Message:   swag.String("%35C"),
				},
			)
			Expect(err).ToNot(HaveOccurred())

			events = response.GetEvents()
			eventSeverityCount = response.GetEventSeverityCount()
			eventCount = response.GetEventCount()
			Expect(*eventCount).To(Equal(int64(0)))
			Expect(int((*eventSeverityCount)[models.EventSeverityInfo])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityWarning])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityError])).To(Equal(0))
			Expect(int((*eventSeverityCount)[models.EventSeverityCritical])).To(Equal(0))
			Expect(events).To(HaveLen(0))
		})

	})

	AfterEach(func() {
		common.DeleteTestDB(db, dbName)
	})
})

var _ = Describe("InitializeEventLimits", func() {
	var (
		log            *logrus.Logger
		originalLimits map[string]time.Duration
	)

	BeforeEach(func() {
		// Create a simple logger
		log = logrus.New()

		// Save original eventLimits to restore after test
		originalLimits = make(map[string]time.Duration)
		for k, v := range eventLimits {
			originalLimits[k] = v
		}

		// Reset eventLimits to known hardcoded defaults
		eventLimits = map[string]time.Duration{
			eventgen.UpgradeAgentFailedEventName:   time.Hour,
			eventgen.UpgradeAgentFinishedEventName: time.Hour,
			eventgen.UpgradeAgentStartedEventName:  time.Hour,
		}
	})

	AfterEach(func() {
		// Restore original eventLimits
		eventLimits = originalLimits
	})

	// verifyEventLimitDefaults verifies that all three default event limits are present with their default values
	verifyEventLimitDefaults := func() {
		Expect(eventLimits[eventgen.UpgradeAgentFailedEventName]).To(Equal(time.Hour))
		Expect(eventLimits[eventgen.UpgradeAgentFinishedEventName]).To(Equal(time.Hour))
		Expect(eventLimits[eventgen.UpgradeAgentStartedEventName]).To(Equal(time.Hour))
	}

	Context("with empty or default configuration", func() {
		It("should succeed and preserve hardcoded defaults", func() {
			err := InitializeEventLimits("", log)

			Expect(err).ToNot(HaveOccurred())
			Expect(eventLimits).To(HaveLen(3))
			verifyEventLimitDefaults()
		})
	})

	Context("with valid custom configuration", func() {
		It("should add new event limits", func() {
			err := InitializeEventLimits(`{"new_event":"5m"}`, log)

			Expect(err).ToNot(HaveOccurred())
			Expect(eventLimits).To(HaveLen(4)) // 3 defaults + 1 new
			Expect(eventLimits["new_event"]).To(Equal(5 * time.Minute))
			// Verify defaults are still there
			verifyEventLimitDefaults()
		})

		It("should override existing defaults", func() {
			err := InitializeEventLimits(`{"upgrade_agent_failed":"2h"}`, log)

			Expect(err).ToNot(HaveOccurred())
			Expect(eventLimits).To(HaveLen(3)) // Same count
			Expect(eventLimits[eventgen.UpgradeAgentFailedEventName]).To(Equal(2 * time.Hour))
			// Verify other defaults unchanged
			Expect(eventLimits[eventgen.UpgradeAgentFinishedEventName]).To(Equal(time.Hour))
			Expect(eventLimits[eventgen.UpgradeAgentStartedEventName]).To(Equal(time.Hour))
		})

		It("should handle multiple events", func() {
			err := InitializeEventLimits(`{"event1":"5m","event2":"1h"}`, log)

			Expect(err).ToNot(HaveOccurred())
			Expect(eventLimits).To(HaveLen(5)) // 3 defaults + 2 new
			Expect(eventLimits["event1"]).To(Equal(5 * time.Minute))
			Expect(eventLimits["event2"]).To(Equal(time.Hour))
		})

		It("should support various duration formats", func() {
			err := InitializeEventLimits(`{"e1":"30s","e2":"5m","e3":"1h30m","e4":"2h"}`, log)

			Expect(err).ToNot(HaveOccurred())
			Expect(eventLimits["e1"]).To(Equal(30 * time.Second))
			Expect(eventLimits["e2"]).To(Equal(5 * time.Minute))
			Expect(eventLimits["e3"]).To(Equal(90 * time.Minute))
			Expect(eventLimits["e4"]).To(Equal(2 * time.Hour))
		})

		It("should handle mix of override and new events", func() {
			err := InitializeEventLimits(`{"upgrade_agent_failed":"2h","new_event":"30m"}`, log)

			Expect(err).ToNot(HaveOccurred())
			Expect(eventLimits).To(HaveLen(4)) // 3 defaults (1 overridden) + 1 new
			Expect(eventLimits[eventgen.UpgradeAgentFailedEventName]).To(Equal(2 * time.Hour))
			Expect(eventLimits["new_event"]).To(Equal(30 * time.Minute))
			// Verify other defaults unchanged
			Expect(eventLimits[eventgen.UpgradeAgentFinishedEventName]).To(Equal(time.Hour))
			Expect(eventLimits[eventgen.UpgradeAgentStartedEventName]).To(Equal(time.Hour))
		})
	})

	Context("with invalid JSON", func() {
		It("should fail with malformed JSON", func() {
			err := InitializeEventLimits(`{bad json}`, log)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to parse EVENT_RATE_LIMITS json"))
			Expect(err.Error()).To(ContainSubstring("{bad json}"))
		})

		It("should fail with incomplete JSON", func() {
			err := InitializeEventLimits(`{"event":"5m"`, log)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to parse EVENT_RATE_LIMITS json"))
		})

		It("should succeed with empty JSON object", func() {
			err := InitializeEventLimits(`{}`, log)

			Expect(err).ToNot(HaveOccurred())
			// Should still have defaults
			Expect(eventLimits).To(HaveLen(3))
		})
	})

	Context("with invalid durations", func() {
		It("should fail with missing unit", func() {
			err := InitializeEventLimits(`{"event":"5"}`, log)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid duration for event 'event'"))
			Expect(err.Error()).To(ContainSubstring("5"))
		})

		It("should fail with wrong unit", func() {
			err := InitializeEventLimits(`{"event":"5minutes"}`, log)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid duration for event 'event'"))
			Expect(err.Error()).To(ContainSubstring("5minutes"))
		})
	})
})

var _ = Describe("logCurrentLimits", func() {
	var (
		log            *logrus.Logger
		hook           *test.Hook
		originalLimits map[string]time.Duration
	)

	BeforeEach(func() {
		// Create logger with test hook to capture output
		log, hook = test.NewNullLogger()
		// Set log level to Debug to capture Debug level logs
		log.SetLevel(logrus.DebugLevel)

		// Save original eventLimits to restore after test
		originalLimits = make(map[string]time.Duration)
		for k, v := range eventLimits {
			originalLimits[k] = v
		}
	})

	AfterEach(func() {
		// Restore original eventLimits
		eventLimits = originalLimits
		hook.Reset()
	})

	Context("with configured limits", func() {
		It("should log at Debug level with all event limits", func() {
			// Setup some event limits
			eventLimits = map[string]time.Duration{
				"event1": time.Hour,
				"event2": 30 * time.Minute,
			}

			logCurrentLimits(log)

			Expect(hook.LastEntry().Level).To(Equal(logrus.DebugLevel))
			Expect(hook.LastEntry().Message).To(Equal("Event rate limits configured"))
			Expect(hook.LastEntry().Data).To(HaveKeyWithValue("event1", "1h0m0s"))
			Expect(hook.LastEntry().Data).To(HaveKeyWithValue("event2", "30m0s"))
		})

		It("should log hardcoded defaults", func() {
			// Use hardcoded defaults
			eventLimits = map[string]time.Duration{
				eventgen.UpgradeAgentFailedEventName:   time.Hour,
				eventgen.UpgradeAgentFinishedEventName: time.Hour,
				eventgen.UpgradeAgentStartedEventName:  time.Hour,
			}

			logCurrentLimits(log)

			Expect(hook.LastEntry().Level).To(Equal(logrus.DebugLevel))
			Expect(hook.LastEntry().Message).To(Equal("Event rate limits configured"))
			Expect(hook.LastEntry().Data).To(HaveLen(3))
			Expect(hook.LastEntry().Data).To(HaveKeyWithValue(eventgen.UpgradeAgentFailedEventName, "1h0m0s"))
		})

		It("should format durations correctly", func() {
			eventLimits = map[string]time.Duration{
				"seconds": 30 * time.Second,
				"minutes": 5 * time.Minute,
				"hours":   2 * time.Hour,
				"mixed":   90 * time.Minute,
			}

			logCurrentLimits(log)

			Expect(hook.LastEntry().Data).To(HaveKeyWithValue("seconds", "30s"))
			Expect(hook.LastEntry().Data).To(HaveKeyWithValue("minutes", "5m0s"))
			Expect(hook.LastEntry().Data).To(HaveKeyWithValue("hours", "2h0m0s"))
			Expect(hook.LastEntry().Data).To(HaveKeyWithValue("mixed", "1h30m0s"))
		})
	})

	Context("with no limits configured", func() {
		It("should log debug message when eventLimits is empty", func() {
			eventLimits = map[string]time.Duration{}

			logCurrentLimits(log)

			Expect(hook.LastEntry().Level).To(Equal(logrus.DebugLevel))
			Expect(hook.LastEntry().Message).To(Equal("No event rate limits configured"))
			Expect(hook.LastEntry().Data).To(BeEmpty())
		})
	})
})

func WithRequestID(requestID string) types.GomegaMatcher {
	return WithTransform(func(e *common.Event) string {
		return e.RequestID.String()
	}, Equal(requestID))
}

func WithMessage(msg *string) types.GomegaMatcher {
	return WithTransform(func(e *common.Event) *string {
		return e.Message
	}, Equal(msg))
}

func WithSeverity(severity *string) types.GomegaMatcher {
	return WithTransform(func(e *common.Event) *string {
		return e.Severity
	}, Equal(severity))
}

func WithProperty(name string, value interface{}) types.GomegaMatcher {
	return WithTransform(func(e *common.Event) interface{} {
		props := make(map[string]interface{})
		_ = json.Unmarshal([]byte(e.Props), &props)
		return props[name]
	}, Equal(value))
}

func WithTime(t time.Time) types.GomegaMatcher {
	return WithTransform(func(e *common.Event) time.Time {
		return time.Time(*e.EventTime)
	}, BeTemporally("~", t, time.Millisecond*100))
}

func TestEvents(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Events test Suite")
}

var _ = BeforeSuite(func() {
	common.InitializeDBTest()
})

var _ = AfterSuite(func() {
	common.TerminateDBTest()
})

var _ = Describe("delegated event access", func() {
	var (
		db                                   *gorm.DB
		dbName                               string
		ctrl                                 *gomock.Controller
		ctx                                  context.Context
		handler                              eventsapi.Handler
		authorization                        *ocm.MockOCMAuthorization
		clusterID, infraEnvID, hostID, subID strfmt.UUID
	)

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		ctrl = gomock.NewController(GinkgoT())
		clusterID = strfmt.UUID(uuid.NewString())
		infraEnvID = strfmt.UUID(uuid.NewString())
		hostID = strfmt.UUID(uuid.NewString())
		subID = strfmt.UUID(uuid.NewString())
		Expect(db.Create(&common.Cluster{Cluster: models.Cluster{
			ID: &clusterID, Kind: swag.String(models.ClusterKindCluster),
			UserName: "owner", OrgID: "org1", AmsSubscriptionID: subID,
		}}).Error).To(Succeed())
		Expect(db.Create(&common.InfraEnv{InfraEnv: models.InfraEnv{
			ID: &infraEnvID, UserName: "engineer", OrgID: "org1", ClusterID: clusterID,
		}}).Error).To(Succeed())
		Expect(db.Create(&common.Host{Host: models.Host{
			ID: &hostID, InfraEnvID: infraEnvID, ClusterID: &clusterID,
		}}).Error).To(Succeed())
		authorization = ocm.NewMockOCMAuthorization(ctrl)
		client := &ocm.Client{Authorization: authorization, Cache: cache.New(time.Minute, time.Minute)}
		client.Cache.Set("assisted-installer-create:engineer", false, cache.DefaultExpiration)
		authorizer := auth.NewAuthzHandler(&auth.Config{AuthType: auth.TypeRHSSO, EnableOrgTenancy: true}, client, logrus.New(), db)
		handler = New(db, authorizer, commontesting.GetDummyNotificationStream(ctrl), logrus.New())
		ctx = context.WithValue(context.Background(), restapi.AuthKey, &ocm.AuthPayload{
			Username: "engineer", Organization: "org1", Role: ocm.UserRole,
		})
		handler.V2AddEvent(ctx, &clusterID, &hostID, &infraEnvID,
			"test-event", models.EventSeverityInfo, "cluster activity", time.Now())
	})

	AfterEach(func() {
		ctrl.Finish()
		common.DeleteTestDB(db, dbName)
	})

	filters := []struct {
		name   string
		params func(clusterID, infraEnvID, hostID strfmt.UUID) *common.V2GetEventsParams
	}{
		{"cluster", func(clusterID, _, _ strfmt.UUID) *common.V2GetEventsParams {
			return common.GetDefaultV2GetEventsParams(&clusterID, nil, nil)
		}},
		{"InfraEnv", func(_, infraEnvID, _ strfmt.UUID) *common.V2GetEventsParams {
			return common.GetDefaultV2GetEventsParams(nil, nil, &infraEnvID)
		}},
		{"host", func(_, _, hostID strfmt.UUID) *common.V2GetEventsParams {
			return common.GetDefaultV2GetEventsParams(nil, []strfmt.UUID{hostID}, nil)
		}},
	}
	for _, filter := range filters {
		It("revokes "+filter.name+" events and their counts with the cluster grant", func() {
			gomock.InOrder(
				authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subID.String(), ocm.Subscription).Return(true, nil),
				authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subID.String(), ocm.Subscription).Return(false, nil),
			)
			params := filter.params(clusterID, infraEnvID, hostID)
			response, err := handler.V2GetEvents(ctx, params)
			Expect(err).NotTo(HaveOccurred())
			Expect(response.Events).To(HaveLen(1))
			response, err = handler.V2GetEvents(ctx, params)
			Expect(err).NotTo(HaveOccurred())
			Expect(response.Events).To(BeEmpty())
			Expect(swag.Int64Value(response.EventCount)).To(BeZero())
			Expect(*response.EventSeverityCount).To(BeEmpty())
		})
	}

	It("returns an error instead of event data or counts when AMS is unavailable", func() {
		authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subID.String(), ocm.Subscription).
			Return(false, errors.New("AMS unavailable"))
		response, err := handler.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(&clusterID, nil, nil))
		Expect(err).To(MatchError("AMS unavailable"))
		Expect(response).To(BeNil())
	})

	It("returns no events or counts for a non-admin unfiltered request, without consulting AMS", func() {
		// Seed an event in another organization to make a leak observable.
		otherCluster := strfmt.UUID(uuid.NewString())
		Expect(db.Create(&common.Cluster{Cluster: models.Cluster{
			ID: &otherCluster, Kind: swag.String(models.ClusterKindCluster),
			UserName: "stranger", OrgID: "org2", AmsSubscriptionID: strfmt.UUID(uuid.NewString()),
		}}).Error).To(Succeed())
		handler.V2AddEvent(ctx, &otherCluster, nil, nil,
			"other-org-event", models.EventSeverityError, "foreign activity", time.Now())

		// No AccessReview expectation is registered: an unfiltered non-admin query
		// must be rejected by prepareEventsTable before any AMS call, returning
		// neither events nor counts (no content or count leak across tenants).
		response, err := handler.V2GetEvents(ctx, common.GetDefaultV2GetEventsParams(nil, nil, nil))
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Events).To(BeEmpty())
		Expect(swag.Int64Value(response.EventCount)).To(BeZero())
		Expect(*response.EventSeverityCount).To(BeEmpty())
	})
})
