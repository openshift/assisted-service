package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	"github.com/kelseyhightower/envconfig"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/client"
	"github.com/openshift/assisted-service/client/events"
	"github.com/openshift/assisted-service/client/installer"
	"github.com/openshift/assisted-service/client/managed_domains"
	"github.com/openshift/assisted-service/client/versions"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/models"
	params "github.com/openshift/assisted-service/pkg/context"
	"github.com/openshift/assisted-service/pkg/ocm"
	"github.com/openshift/assisted-service/restapi"
	"github.com/patrickmn/go-cache"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/thoas/go-funk"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

var _ = Describe("NewAuthzHandler", func() {
	It("Is disabled unless auth type is rhsso", func() {
		cfg := &Config{AuthType: TypeRHSSO}
		handler := NewAuthzHandler(cfg, nil, logrus.New(), nil)
		_, ok := handler.(*AuthzHandler)
		Expect(ok).To(BeTrue())

		cfg = &Config{}
		handler = NewAuthzHandler(cfg, nil, logrus.New(), nil)
		_, ok = handler.(*NoneHandler)
		Expect(ok).To(BeTrue())

		cfg = &Config{AuthType: TypeNone}
		handler = NewAuthzHandler(cfg, nil, logrus.New(), nil)
		_, ok = handler.(*NoneHandler)
		Expect(ok).To(BeTrue())
	})
})

var _ = Describe("Authz email domain", func() {
	tests := []struct {
		name           string
		email          string
		expectedDomain string
	}{
		{
			name:           "Valid email",
			email:          "admin@example.com",
			expectedDomain: "example.com",
		},
		{
			name:           "Valid email with special case, @ in local part",
			email:          "\"@\"dmin@example.com",
			expectedDomain: "example.com",
		},
		{
			name:           "Invalid email address",
			email:          "foobar",
			expectedDomain: ocm.UnknownEmailDomain,
		},
		{
			name:           "Empty value",
			email:          "",
			expectedDomain: ocm.UnknownEmailDomain,
		},
	}

	for _, tt := range tests {
		It(fmt.Sprintf("test %s", tt.name), func() {
			payload := &ocm.AuthPayload{}
			payload.Email = tt.email
			ctx := context.Background()
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)
			domain := ocm.EmailDomainFromContext(ctx)
			Expect(domain).To(Equal(tt.expectedDomain))
		})
	}
})

var _ = Describe("OwnedBy", func() {
	var (
		db      *gorm.DB
		dbName  string
		ctx     context.Context
		handler Authorizer
	)

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		ctx = context.Background()

		//prepare test data
		db.Model(&common.Cluster{}).Create([]map[string]interface{}{
			//Organization 1
			{"ID": strfmt.UUID(uuid.New().String()), "Name": "A", "UserName": "user1", "OrgID": "org1"},
			{"ID": strfmt.UUID(uuid.New().String()), "Name": "B", "UserName": "user2", "OrgID": "org1"},
			//Organization 2
			{"ID": strfmt.UUID(uuid.New().String()), "Name": "A", "UserName": "user1", "OrgID": "org2"},
			//No user data
			{"ID": strfmt.UUID(uuid.New().String()), "Name": "A"},
		})
	})

	AfterEach(func() {
		common.DeleteTestDB(db, dbName)
	})

	Context("authz RHSSO ownership", func() {
		AllRecordsHasUserName := func(records []common.Cluster, username string) bool {
			return len(funk.Filter(records, func(item common.Cluster) bool {
				return item.UserName == username
			}).([]common.Cluster)) == len(records)
		}

		AllRecordsHasName := func(records []common.Cluster, name string) bool {
			return len(funk.Filter(records, func(item common.Cluster) bool {
				return item.Name == name
			}).([]common.Cluster)) == len(records)
		}

		AllRecordsHasOrgId := func(records []common.Cluster, orgId string) bool {
			return len(funk.Filter(records, func(item common.Cluster) bool {
				return item.OrgID == orgId
			}).([]common.Cluster)) == len(records)
		}

		Context("tenancy disabled", func() {

			BeforeEach(func() {
				cfg := &Config{AuthType: TypeRHSSO, EnableOrgTenancy: false}
				handler = NewAuthzHandler(cfg, nil, logrus.New(), db)
			})

			It("admin user - no conditions", func() {
				payload := &ocm.AuthPayload{}
				payload.Role = ocm.AdminRole
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedBy(ctx, db).Find(&records)
				Expect(results.RowsAffected, 4)
			})
			It("admin user - non-empty query", func() {
				payload := &ocm.AuthPayload{}
				payload.Role = ocm.AdminRole
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedBy(ctx, db).Where("name = ?", "A").Find(&records)
				Expect(results.RowsAffected, 3)
				Expect(AllRecordsHasName(records, "A")).To(BeTrue())
			})
			It("admin user - ownerByUser filters by user name", func() {
				payload := &ocm.AuthPayload{}
				payload.Role = ocm.AdminRole
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedByUser(ctx, db, "user1").Find(&records)
				Expect(results.RowsAffected, 2)
				Expect(AllRecordsHasUserName(records, "user1")).To(BeTrue())
			})

			It("non-admin user - empty query should filter by user", func() {
				payload := &ocm.AuthPayload{}
				payload.Username = "user1"
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedBy(ctx, db).Find(&records)
				Expect(results.RowsAffected, 2)
				Expect(AllRecordsHasUserName(records, "user1")).To(BeTrue())
			})
			It("non-admin user - non-empty query should filter by user", func() {
				payload := &ocm.AuthPayload{}
				payload.Username = "user1"
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedBy(ctx, db).Where("name = ?", "A").Find(&records)
				Expect(results.RowsAffected, 2)
				Expect(AllRecordsHasName(records, "A")).To(BeTrue())
				Expect(AllRecordsHasUserName(records, "user1")).To(BeTrue())
			})
			It("non-admin user - ownedByUser filters by user if equals current user", func() {
				payload := &ocm.AuthPayload{}
				payload.Username = "user1"
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedByUser(ctx, db, "user1").Find(&records)
				Expect(results.RowsAffected, 2)
				Expect(AllRecordsHasUserName(records, "user1")).To(BeTrue())
			})
			It("non-admin user - ownedByUser should block if not equals current user", func() {
				payload := &ocm.AuthPayload{}
				payload.Username = "user1"
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedByUser(ctx, db, "user2").Find(&records)
				Expect(results.RowsAffected, 0)
			})
		})
		Context("tenancy enabled", func() {
			BeforeEach(func() {
				cfg := &Config{AuthType: TypeRHSSO, EnableOrgTenancy: true}
				handler = NewAuthzHandler(cfg, nil, logrus.New(), db)
			})
			It("admin user - empty query", func() {
				payload := &ocm.AuthPayload{}
				payload.Role = ocm.AdminRole
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedBy(ctx, db).Find(&records)
				Expect(results.RowsAffected, 4)
			})
			It("admin user - non-empty query", func() {
				payload := &ocm.AuthPayload{}
				payload.Role = ocm.AdminRole
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedBy(ctx, db).Where("name = ?", "A").Find(&records)
				Expect(results.RowsAffected, 3)
				Expect(AllRecordsHasName(records, "A")).To(BeTrue())
			})
			It("non-admin user - empty query should filter by org", func() {
				payload := &ocm.AuthPayload{}
				payload.Organization = "org1"
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedBy(ctx, db).Find(&records)
				Expect(results.RowsAffected, 2)
				Expect(AllRecordsHasOrgId(records, "org1")).To(BeTrue())
			})
			It("non-admin user - non-empty query should filter by org", func() {
				payload := &ocm.AuthPayload{}
				payload.Organization = "org1"
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedBy(ctx, db).Where("name = ?", "A").Find(&records)
				Expect(results.RowsAffected, 1)
				Expect(AllRecordsHasName(records, "A")).To(BeTrue())
				Expect(AllRecordsHasOrgId(records, "org1")).To(BeTrue())
			})
			It("non-admin user - ownedByUser filters by user and org", func() {
				payload := &ocm.AuthPayload{}
				payload.Username = "user2"
				payload.Organization = "org1"
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedByUser(ctx, db, "user1").Find(&records)
				Expect(results.RowsAffected, 1)
				Expect(AllRecordsHasUserName(records, "user1")).To(BeTrue())
			})
			It("non-admin user - ownedByUser should block if user does not exist in the org", func() {
				payload := &ocm.AuthPayload{}
				payload.Username = "user1"
				payload.Organization = "org2"
				ctx = context.WithValue(ctx, restapi.AuthKey, payload)

				var records []common.Cluster
				results := handler.OwnedByUser(ctx, db, "user2").Find(&records)
				Expect(results.RowsAffected, 0)
			})
		})
	})
})

var _ = Describe("HasAccessTo", func() {
	var (
		ctx                                                       context.Context
		db                                                        *gorm.DB
		dbName                                                    string
		ctrl                                                      *gomock.Controller
		mockOcmAuthorization                                      *ocm.MockOCMAuthorization
		authzHandler                                              *AuthzHandler
		id1, id2, id3, id4, id5, subscription, openshiftClusterID strfmt.UUID
	)

	AfterEach(func() {
		common.DeleteTestDB(db, dbName)
	})

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()

		id1 = strfmt.UUID(uuid.New().String())
		id2 = strfmt.UUID(uuid.New().String())
		id3 = strfmt.UUID(uuid.New().String())
		id4 = strfmt.UUID(uuid.New().String())
		id5 = strfmt.UUID(uuid.New().String())
		subscription = strfmt.UUID(uuid.New().String())
		openshiftClusterID = strfmt.UUID(uuid.New().String())

		//prepare test data
		db.Model(&common.Cluster{}).Create([]map[string]interface{}{
			//Organization 1
			{"ID": id1, "Name": "A", "UserName": "user1", "OrgID": "org1", "AmsSubscriptionID": subscription, "Kind": models.ClusterKindCluster, "OpenshiftClusterID": &openshiftClusterID},
			//Organization 2
			{"ID": id2, "Name": "B", "UserName": "user1", "OrgID": "org2", "AmsSubscriptionID": "other", "Kind": models.ClusterKindCluster},
			//Day2 Cluster
			{"ID": id3, "Name": "C", "UserName": "user1", "OrgID": "org1", "kind": models.ClusterKindAddHostsCluster, "OpenshiftClusterID": &openshiftClusterID},
		})
		db.Model(&common.InfraEnv{}).Create([]map[string]interface{}{
			//bound infraEnv
			{"ID": id1, "Name": "A", "UserName": "user1", "OrgID": "org1", "ClusterID": id1},
			//Unbound InfraEnv
			{"ID": id2, "Name": "B", "UserName": "user1", "OrgID": "org1"},
			//day2 cluster bound infraEnv
			{"ID": id3, "Name": "C", "UserName": "user1", "OrgID": "org1", "ClusterID": id3},
			//bound infraEnv created by a delegated engineer (user2) in the same org,
			//bound to a cluster owned by user1 (id1)
			{"ID": id4, "Name": "D", "UserName": "user2", "OrgID": "org1", "ClusterID": id1},
			//bound infraEnv whose creator (user3) is in a different org than the
			//bound cluster's owner (id1 / org1)
			{"ID": id5, "Name": "E", "UserName": "user3", "OrgID": "org2", "ClusterID": id1},
		})
		db.Model(&common.Host{}).Create([]map[string]interface{}{
			//no user with bound infraenv (not an actual case.
			//In real life the user will be the same as the infra-env's)
			{"ID": id1, "InfraEnvID": id2},
			//no user with bound cluster
			{"ID": id2, "InfraEnvID": id1, "ClusterID": id2},
		})
	})

	BeforeEach(func() {
		ctx = context.TODO()
		ctrl = gomock.NewController(GinkgoT())
		cfg := &Config{AuthType: TypeRHSSO, EnableOrgTenancy: true, AllowDeleteWithEditGrant: true}
		mockOcmAuthorization = ocm.NewMockOCMAuthorization(ctrl)
		ocmClient := &ocm.Client{
			Authentication: ocm.NewMockOCMAuthentication(ctrl),
			Authorization:  mockOcmAuthorization,
			Cache:          cache.New(1*time.Minute, 30*time.Minute),
		}

		authzHandler = &AuthzHandler{
			cfg:    cfg,
			log:    logrus.New(),
			db:     db,
			client: ocmClient,
		}
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	BeforeEach(func() {
		// These legacy cases model users that passed the original global create gate.
		for _, username := range []string{"user2", "user3"} {
			authzHandler.client.Cache.Set("assisted-installer-create:"+username, true, cache.DefaultExpiration)
		}
	})

	Context("cluster", func() {
		It("owner can read and write", func() {
			payload := &ocm.AuthPayload{}
			payload.Username = "user1"
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeTrue())
		})

		It("ClusterEditorRole can read and write", func() {
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(true, nil).Times(2)
			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeTrue())
		})

		It("ClusterEditorRole can read and write a day2 cluster", func() {
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(true, nil).Times(2)
			cluster, _ := common.GetClusterFromDB(db, id3, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeTrue())
		})

		It("others can read but not write", func() {
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(false, nil).Times(2)
			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeFalse())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeFalse())
		})
		It("admin can always read and write", func() {
			payload := &ocm.AuthPayload{}
			payload.Role = ocm.AdminRole
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeTrue())

			cluster, _ = common.GetClusterFromDB(db, id2, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeTrue())
		})
		It("read-only-admin can only read clusters", func() {
			payload := &ocm.AuthPayload{}
			payload.Role = ocm.ReadOnlyAdminRole
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Times(0) // The read-only role denies writes before consulting grants.

			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeFalse())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeFalse())

			cluster, _ = common.GetClusterFromDB(db, id2, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeFalse())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeFalse())
		})
	})

	Context("infra-env", func() {
		It("owner can read and write", func() {
			payload := &ocm.AuthPayload{}
			payload.Username = "user1"
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			infraEnv, _ := common.GetInfraEnvFromDB(db, id1)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, DeleteAction)).To(BeTrue())
		})

		It("ClusterEditorRole can read and write", func() {
			By("bound infra-env rules according to cluster")
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(true, nil).Times(2)
			infraEnv, _ := common.GetInfraEnvFromDB(db, id1)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, DeleteAction)).To(BeTrue())

			By("unbound infra-env rules according to infra-env")
			infraEnv, _ = common.GetInfraEnvFromDB(db, id2)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, ReadAction)).To(BeTrue()) //user2 has access rights because of the org
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, UpdateAction)).To(BeFalse())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, DeleteAction)).To(BeFalse())
		})

		It("ClusterEditorRole can read and write an infra-env bound to day2 cluster", func() {
			By("bound infra-env rules according to cluster")
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(true, nil).Times(2)
			infraEnv, _ := common.GetInfraEnvFromDB(db, id3)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, DeleteAction)).To(BeTrue())
		})

		It("others can read but not write", func() {
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(false, nil).Times(2)
			infraEnv, _ := common.GetInfraEnvFromDB(db, id1)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, ReadAction)).To(BeTrue()) //org based access
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, UpdateAction)).To(BeFalse())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, DeleteAction)).To(BeFalse()) //delete is mapped to update
		})

		// cluster-draft-access-delegation enhancement, implementation #3:
		// a bound infra-env the engineer created must stay governed by the bound
		// cluster's grant, so revoking that grant also revokes write access to the
		// engineer's self-created infra-env. Before the fix the creator
		// short-circuit granted write regardless of the cluster grant.
		It("engineer-created bound infra-env loses write access when the cluster grant is revoked", func() {
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			// grant revoked -> AMS denies edit on the bound cluster's subscription
			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(false, nil).Times(2) //update + delete

			// infraEnv id4 was created by user2 but is bound to user1's cluster id1
			infraEnv, _ := common.GetInfraEnvFromDB(db, id4)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, UpdateAction)).To(BeFalse())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, DeleteAction)).To(BeFalse())
		})

		It("engineer-created bound infra-env retains write access while the cluster grant is held", func() {
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(true, nil).Times(2) //update + delete

			infraEnv, _ := common.GetInfraEnvFromDB(db, id4)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, DeleteAction)).To(BeTrue())
		})

		// The creator short-circuit is dropped for reads as well: a bound
		// infra-env read (including the image-url read that mints tokens) follows
		// the bound cluster's access policy, not the infra-env creator. Here the
		// creator (user3) is outside the cluster owner's org, so the cluster check
		// denies the read even though user3 created the infra-env.
		It("creator cannot read its own bound infra-env when the cluster denies access", func() {
			payload := &ocm.AuthPayload{Username: "user3", Organization: "org2"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			infraEnv, _ := common.GetInfraEnvFromDB(db, id5)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, ReadAction)).To(BeFalse())
		})
	})

	Context("host", func() {
		It("owner can read and write according to infra-env ownership", func() {
			payload := &ocm.AuthPayload{}
			payload.Username = "user1"
			payload.Organization = "org1"
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			host, _ := common.GetHostFromDBbyHostId(db, id1)
			Expect(authzHandler.HasAccessTo(ctx, host, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, host, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, host, DeleteAction)).To(BeTrue())
		})

		It("ClusterEditorRole on cluster-bound host can read and write according to cluster rules", func() {
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			//a non realistic example where a user has no access to the cluster record
			//because they are in another org in this case but access review API grants
			//it an editor role.
			host, _ := common.GetHostFromDBbyHostId(db, id2)
			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), "other", gomock.Any()).
				Return(true, nil).Times(2) //delete is mapped to update
			Expect(authzHandler.HasAccessTo(ctx, host, ReadAction)).To(BeFalse())
			Expect(authzHandler.HasAccessTo(ctx, host, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, host, DeleteAction)).To(BeTrue())
		})

		It("ClusterEditorRole on infra-env can read and write according to infra-env rules", func() {
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", gomock.Any(), subscription.String(), gomock.Any()).
				Return(true, nil).Times(0)

			//host is pointing to a non bound infra-env. In this case the access
			//is determined according to the ownership of the infra-env record in the db
			host, _ := common.GetHostFromDBbyHostId(db, id1)
			Expect(authzHandler.HasAccessTo(ctx, host, ReadAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, host, UpdateAction)).To(BeFalse())
			Expect(authzHandler.HasAccessTo(ctx, host, DeleteAction)).To(BeFalse())
		})
	})

	It("non supported object should fail", func() {
		payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
		ctx = context.WithValue(ctx, restapi.AuthKey, payload)

		_, err := authzHandler.HasAccessTo(ctx, &models.Event{}, ReadAction)
		Expect(err).To(HaveOccurred())
	})
})

// cluster-draft-access-delegation enhancement, implementation #2:
// ALLOW_DELETE_WITH_EDIT_GRANT controls whether an edit (AMS update) grant also
// confers deletion of a non-owner's cluster and its bound resources.
var _ = Describe("delete policy (ALLOW_DELETE_WITH_EDIT_GRANT)", func() {
	var (
		ctx                  context.Context
		db                   *gorm.DB
		dbName               string
		ctrl                 *gomock.Controller
		mockOcmAuthorization *ocm.MockOCMAuthorization
		id1, subscription    strfmt.UUID
	)

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		id1 = strfmt.UUID(uuid.New().String())
		subscription = strfmt.UUID(uuid.New().String())
		db.Model(&common.Cluster{}).Create([]map[string]interface{}{
			{"ID": id1, "Name": "A", "UserName": "user1", "OrgID": "org1", "AmsSubscriptionID": subscription, "Kind": models.ClusterKindCluster},
		})
		db.Model(&common.InfraEnv{}).Create([]map[string]interface{}{
			{"ID": id1, "Name": "A", "UserName": "user1", "OrgID": "org1", "ClusterID": id1},
		})

		ctx = context.TODO()
		ctrl = gomock.NewController(GinkgoT())
		mockOcmAuthorization = ocm.NewMockOCMAuthorization(ctrl)
	})

	AfterEach(func() {
		ctrl.Finish()
		common.DeleteTestDB(db, dbName)
	})

	newHandler := func(allowDeleteWithEditGrant bool) *AuthzHandler {
		return &AuthzHandler{
			cfg: &Config{AuthType: TypeRHSSO, EnableOrgTenancy: true, AllowDeleteWithEditGrant: allowDeleteWithEditGrant},
			log: logrus.New(),
			db:  db,
			client: &ocm.Client{
				Authentication: ocm.NewMockOCMAuthentication(ctrl),
				Authorization:  mockOcmAuthorization,
				Cache:          cache.New(1*time.Minute, 30*time.Minute),
			},
		}
	}

	Context("compatibility default (unset / true): edit grant implies delete", func() {
		It("an update-only grant authorizes deletion (delete mapped to update)", func() {
			authzHandler := newHandler(true)
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			// only the update action is ever queried, for both update and delete
			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", ocm.AMSActionUpdate, subscription.String(), ocm.Subscription).
				Return(true, nil).Times(2)

			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeTrue())
		})
	})

	Context("separate delete permission (false): update-only grant cannot delete", func() {
		It("denies deletion for an update-only grant but still allows updates", func() {
			authzHandler := newHandler(false)
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", ocm.AMSActionUpdate, subscription.String(), ocm.Subscription).
				Return(true, nil).Times(1)
			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", ocm.AMSActionDelete, subscription.String(), ocm.Subscription).
				Return(false, nil).Times(1)

			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, UpdateAction)).To(BeTrue())
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeFalse())
		})

		It("allows deletion for a separate delete grant", func() {
			authzHandler := newHandler(false)
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", ocm.AMSActionDelete, subscription.String(), ocm.Subscription).
				Return(true, nil).Times(1)

			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeTrue())
		})

		It("applies the separate delete permission to bound resources", func() {
			authzHandler := newHandler(false)
			payload := &ocm.AuthPayload{Username: "user2", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			// deletion of a bound infra-env is governed by the bound cluster and
			// must require the delete action, not update
			mockOcmAuthorization.EXPECT().AccessReview(
				gomock.Any(), "user2", ocm.AMSActionDelete, subscription.String(), ocm.Subscription).
				Return(false, nil).Times(1)

			infraEnv, _ := common.GetInfraEnvFromDB(db, id1)
			Expect(authzHandler.HasAccessTo(ctx, infraEnv, DeleteAction)).To(BeFalse())
		})

		It("preserves owner deletion regardless of the delete policy", func() {
			authzHandler := newHandler(false)
			payload := &ocm.AuthPayload{Username: "user1", Organization: "org1"}
			ctx = context.WithValue(ctx, restapi.AuthKey, payload)

			// owner is resolved before any AMS access review
			cluster, _ := common.GetClusterFromDB(db, id1, common.SkipEagerLoading)
			Expect(authzHandler.HasAccessTo(ctx, cluster, DeleteAction)).To(BeTrue())
		})
	})
})

// cluster-draft-access-delegation enhancement, implementation #1 (read scope):
// once the blanket create gate is removed, non-provisioners reach reads. Reads
// must be bounded so a non-provisioner cannot read (and download credentials of)
// every cluster in their organization — only drafts delegated to them via an
// edit grant, plus resources they own. Provisioners keep organization-wide reads.
var _ = Describe("read scope (non-provisioner read model)", func() {
	var (
		db                                              *gorm.DB
		dbName                                          string
		ctrl                                            *gomock.Controller
		mockOcmAuthorization                            *ocm.MockOCMAuthorization
		authzHandler                                    *AuthzHandler
		clusterID, boundIEID, unboundIEID, subscription strfmt.UUID
	)

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		clusterID = strfmt.UUID(uuid.New().String())
		boundIEID = strfmt.UUID(uuid.New().String())
		unboundIEID = strfmt.UUID(uuid.New().String())
		subscription = strfmt.UUID(uuid.New().String())

		db.Model(&common.Cluster{}).Create([]map[string]interface{}{
			{"ID": clusterID, "Name": "A", "UserName": "owner", "OrgID": "org1", "AmsSubscriptionID": subscription, "Kind": models.ClusterKindCluster},
		})
		db.Model(&common.InfraEnv{}).Create([]map[string]interface{}{
			{"ID": boundIEID, "Name": "bound", "UserName": "owner", "OrgID": "org1", "ClusterID": clusterID},
			{"ID": unboundIEID, "Name": "unbound", "UserName": "owner", "OrgID": "org1"},
		})

		ctrl = gomock.NewController(GinkgoT())
		mockOcmAuthorization = ocm.NewMockOCMAuthorization(ctrl)
		authzHandler = &AuthzHandler{
			cfg: &Config{AuthType: TypeRHSSO, EnableOrgTenancy: true, AllowDeleteWithEditGrant: true},
			log: logrus.New(),
			db:  db,
			client: &ocm.Client{
				Authentication: ocm.NewMockOCMAuthentication(ctrl),
				Authorization:  mockOcmAuthorization,
				Cache:          cache.New(1*time.Minute, 30*time.Minute),
			},
		}
	})

	BeforeEach(func() {
		for _, username := range []string{"owner", "member", "engineer"} {
			authzHandler.client.Cache.Set("assisted-installer-create:"+username, false, cache.DefaultExpiration)
		}
		authzHandler.client.Cache.Set("assisted-installer-create:prov", true, cache.DefaultExpiration)
	})

	AfterEach(func() {
		ctrl.Finish()
		common.DeleteTestDB(db, dbName)
	})

	expectGrant := func(user string, allowed bool, times int) {
		mockOcmAuthorization.EXPECT().AccessReview(
			gomock.Any(), user, ocm.AMSActionUpdate, subscription.String(), ocm.Subscription).
			Return(allowed, nil).Times(times)
	}

	Context("cluster reads", func() {
		It("owner reads without any access review", func() {
			p := &ocm.AuthPayload{Username: "owner", Organization: "org1"}
			Expect(authzHandler.hasClusterReadAccess(context.TODO(), clusterID.String(), p)).To(BeTrue())
		})

		It("provisioner reads organization-wide", func() {
			p := &ocm.AuthPayload{Username: "prov", Organization: "org1"}
			Expect(authzHandler.hasClusterReadAccess(context.TODO(), clusterID.String(), p)).To(BeTrue())
		})

		It("provisioner cannot read across organizations", func() {
			p := &ocm.AuthPayload{Username: "prov", Organization: "org2"}
			Expect(authzHandler.hasClusterReadAccess(context.TODO(), clusterID.String(), p)).To(BeFalse())
		})

		It("non-provisioner org member WITHOUT a grant is denied (no org-wide read)", func() {
			expectGrant("member", false, 1)
			p := &ocm.AuthPayload{Username: "member", Organization: "org1"}
			Expect(authzHandler.hasClusterReadAccess(context.TODO(), clusterID.String(), p)).To(BeFalse())
		})

		It("non-provisioner WITH an edit grant may read the delegated draft", func() {
			expectGrant("engineer", true, 1)
			p := &ocm.AuthPayload{Username: "engineer", Organization: "org1"}
			Expect(authzHandler.hasClusterReadAccess(context.TODO(), clusterID.String(), p)).To(BeTrue())
		})
	})

	Context("infra-env reads", func() {
		It("bound infra-env follows the cluster grant: denied without a grant", func() {
			expectGrant("member", false, 1)
			p := &ocm.AuthPayload{Username: "member", Organization: "org1"}
			Expect(authzHandler.checkInfraEnvBasedAccess(context.TODO(), boundIEID.String(), ReadAction, p)).To(BeFalse())
		})

		It("bound infra-env follows the cluster grant: allowed with a grant", func() {
			expectGrant("engineer", true, 1)
			p := &ocm.AuthPayload{Username: "engineer", Organization: "org1"}
			Expect(authzHandler.checkInfraEnvBasedAccess(context.TODO(), boundIEID.String(), ReadAction, p)).To(BeTrue())
		})

		It("unbound infra-env is organization-wide for provisioners", func() {
			p := &ocm.AuthPayload{Username: "prov", Organization: "org1"}
			Expect(authzHandler.checkInfraEnvBasedAccess(context.TODO(), unboundIEID.String(), ReadAction, p)).To(BeTrue())
		})

		It("unbound infra-env is owner-only for non-provisioners", func() {
			p := &ocm.AuthPayload{Username: "member", Organization: "org1"}
			Expect(authzHandler.checkInfraEnvBasedAccess(context.TODO(), unboundIEID.String(), ReadAction, p)).To(BeFalse())

			owner := &ocm.AuthPayload{Username: "owner", Organization: "org1"}
			Expect(authzHandler.checkInfraEnvBasedAccess(context.TODO(), unboundIEID.String(), ReadAction, owner)).To(BeTrue())
		})
	})
})

var _ = Describe("IsAdmin", func() {
	var (
		ctx     context.Context
		handler Authorizer
		payload *ocm.AuthPayload
	)

	BeforeEach(func() {
		ctx = context.Background()
		cfg := &Config{AuthType: TypeRHSSO}
		handler = NewAuthzHandler(cfg, nil, logrus.New(), nil)
		payload = &ocm.AuthPayload{}
	})

	It("admin user", func() {
		payload.Role = ocm.AdminRole
		ctx = context.WithValue(ctx, restapi.AuthKey, payload)
		isAdmin := handler.IsAdmin(ctx)

		Expect(isAdmin).Should(Equal(true))
	})
	It("readonly admin user", func() {
		payload.Role = ocm.ReadOnlyAdminRole
		ctx = context.WithValue(ctx, restapi.AuthKey, payload)
		isAdmin := handler.IsAdmin(ctx)

		Expect(isAdmin).Should(Equal(true))
	})
	It("non-admin user", func() {
		ctx = context.WithValue(ctx, restapi.AuthKey, payload)
		isAdmin := handler.IsAdmin(ctx)

		Expect(isAdmin).Should(Equal(false))
	})
})

var _ = Describe("authz", func() {
	var (
		server      *httptest.Server
		userClient  *client.AssistedInstall
		agentClient *client.AssistedInstall
		ctx         = context.TODO()
		log         = logrus.New()
		t           = GinkgoT()
		authzCache  = cache.New(time.Hour, 30*time.Minute)
	)

	log.SetOutput(io.Discard)

	var ctrl *gomock.Controller
	var mockOcmAuthz *ocm.MockOCMAuthorization
	var adminUsers []string

	passAccessReview := func(times int) {
		mockOcmAuthz.EXPECT().AccessReview(
			gomock.Any(),
			gomock.Any(),
			gomock.Any(),
			gomock.Any(),
			gomock.Any()).Return(true, nil).Times(times)
	}
	failAccessReview := func(times int) {
		mockOcmAuthz.EXPECT().AccessReview(
			gomock.Any(),
			gomock.Any(),
			gomock.Any(),
			gomock.Any(),
			gomock.Any()).Return(false, nil).Times(times)
	}

	passCapabilityReview := func(times int) {
		mockOcmAuthz.EXPECT().CapabilityReview(
			gomock.Any(),
			gomock.Any(),
			gomock.Any(),
			gomock.Any()).Return(true, nil).Times(times)
	}

	failCapabilityReview := func(times int) {
		mockOcmAuthz.EXPECT().CapabilityReview(
			gomock.Any(),
			gomock.Any(),
			gomock.Any(),
			gomock.Any()).Return(false, nil).Times(times)
	}

	mockUserAuth := func(token string) (interface{}, error) {
		payload := &ocm.AuthPayload{}
		payload.Username = "test@user"
		payload.FirstName = "jon"
		payload.LastName = "doe"
		payload.Email = "test@user"
		if funk.Contains(adminUsers, "test@user") {
			payload.Role = ocm.AdminRole
			return payload, nil
		}
		isReadOnlyAdmin, err := mockOcmAuthz.CapabilityReview(
			ctx,
			"",
			"",
			"")
		if err != nil {
			return nil, err
		}
		if isReadOnlyAdmin {
			payload.Role = ocm.ReadOnlyAdminRole
		} else {
			payload.Role = ocm.UserRole
		}
		return payload, nil
	}

	mockAgentAuth := func(token string) (interface{}, error) {
		payload := &ocm.AuthPayload{}
		payload.Username = ""
		payload.FirstName = ""
		payload.LastName = ""
		payload.Email = ""
		payload.Role = ocm.UserRole
		return payload, nil
	}

	userToken, JwkCert := GetTokenAndCert(false)
	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockOcmAuthz = ocm.NewMockOCMAuthorization(ctrl)
		authzCache.Flush()
		h, err := restapi.Handler(
			restapi.Config{
				AuthAgentAuth: mockAgentAuth,
				AuthUserAuth:  mockUserAuth,
				Authorizer: NewAuthzHandler(
					&Config{
						AuthType:   TypeRHSSO,
						JwkCertURL: "",
						JwkCert:    string(JwkCert),
					},
					&ocm.Client{
						Authorization: mockOcmAuthz,
						Cache:         authzCache,
					},
					log.WithField("pkg", "auth"), nil).CreateAuthorizer(),
				InstallerAPI:      fakeInventory{},
				EventsAPI:         &fakeEventsAPI{},
				Logger:            logrus.Printf,
				VersionsAPI:       fakeVersionsAPI{},
				ManagedDomainsAPI: fakeManagedDomainsAPI{},
				InnerMiddleware:   nil,
			})
		Expect(err).To(BeNil())

		server = httptest.NewServer(h)

		srvUrl := &url.URL{
			Scheme: client.DefaultSchemes[0],
			Host:   strings.TrimPrefix(server.URL, "http://"),
			Path:   client.DefaultBasePath,
		}
		userClient = client.New(
			client.Config{
				URL:      srvUrl,
				AuthInfo: UserAuthHeaderWriter("bearer " + userToken),
			})
		agentClient = client.New(
			client.Config{
				URL:      srvUrl,
				AuthInfo: AgentAuthHeaderWriter("fake_pull_secret"),
			})
	})

	AfterEach(func() {
		server.Close()
		ctrl.Finish()
		authzCache.Flush()
	})

	verifyResponseErrorCode := func(err error, expectUnauthorizedCode bool) {
		expectedCode := "403"
		if expectUnauthorizedCode {
			expectedCode = "401"
		}
		assert.Contains(t, err.Error(), expectedCode)
	}

	It("should store payload in cache", func() {
		assert.Equal(t, shouldStorePayloadInCache(nil), true)
		err := common.NewApiError(http.StatusUnauthorized, errors.New(""))
		assert.Equal(t, shouldStorePayloadInCache(err), true)
	})

	It("should not store payload in cache", func() {
		err1 := common.NewApiError(http.StatusInternalServerError, errors.New(""))
		assert.Equal(t, shouldStorePayloadInCache(err1), false)
		err2 := errors.New("internal error")
		assert.Equal(t, shouldStorePayloadInCache(err2), false)
	})

	It("pass access review from cache", func() {
		By("get cluster first attempt, store user in cache", func() {
			passAccessReview(1)
			passCapabilityReview(1)
			err := getCluster(ctx, userClient)
			Expect(err).To(BeNil())
		})
		By("get cluster second attempt, get user from cache", func() {
			passCapabilityReview(1)
			defer authzCache.Flush()
			err := getCluster(ctx, userClient)
			Expect(err).To(BeNil())
		})
	})

	It("access review failure", func() {
		// The global create right is now enforced only on creation-style routes
		// (not on reads of existing resources). A failed access review therefore
		// blocks cluster registration. See cluster-draft-access-delegation #1.
		failAccessReview(1)
		failCapabilityReview(1) // -> UserRole
		defer authzCache.Flush()
		err := registerCluster(ctx, userClient)
		verifyResponseErrorCode(err, false)
	})

	tests := []struct {
		name                   string
		allowedRoles           []ocm.RoleType
		apiCall                func(ctx context.Context, cli *client.AssistedInstall) error
		expectUnauthorizedCode int
		agentAuthSupport       bool
	}{
		{
			name:                   "register cluster",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                registerCluster,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "list clusters",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                listClusters,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "get cluster",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                getCluster,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "update cluster",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                updateCluster,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "deregister cluster",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                deregisterCluster,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "download cluster files",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                downloadClusterFiles,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "get presigned for cluster files",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                getPresignedForClusterFiles,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "get credentials",
			allowedRoles:           []ocm.RoleType{ocm.UserRole},
			apiCall:                getCredentials,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "download cluster kubeconfig",
			allowedRoles:           []ocm.RoleType{ocm.UserRole},
			apiCall:                downloadClusterKubeconfig,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "get cluster install config",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                getClusterInstallConfig,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "update cluster install config",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                updateClusterInstallConfig,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "upload cluster ingress cert",
			apiCall:                uploadClusterIngressCert,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "install cluster",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                installCluster,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "cancel installation",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                cancelInstallation,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "reset cluster",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                resetCluster,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "complete installation",
			apiCall:                completeInstallation,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "register host",
			apiCall:                registerHost,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "lists hosts",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                listHosts,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "get host",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                getHost,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "deregister host",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                deregisterHost,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "update host install progress",
			apiCall:                updateHostInstallProgress,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "get next steps",
			apiCall:                getNextSteps,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "post step reply",
			apiCall:                postStepReply,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "upload host logs",
			apiCall:                uploadHostLogs,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "download host logs",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                downloadHostLogs,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "upload logs",
			apiCall:                uploadLogs,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "download cluster logs",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                downloadClusterLogs,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "list events",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                listEvents,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "list managed domains",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                listManagedDomains,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "list component versions",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                listComponentVersions,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "list supported openshift versions",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                listSupportedOpenshiftVersions,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "register add hosts cluster",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                registerAddHostsCluster,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:                   "get discovery ignition",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.ReadOnlyAdminRole, ocm.UserRole},
			apiCall:                v2DownloadInfraEnvFiles,
			agentAuthSupport:       true,
			expectUnauthorizedCode: http.StatusUnauthorized,
		},
		{
			name:                   "Update discovery ignition",
			allowedRoles:           []ocm.RoleType{ocm.AdminRole, ocm.UserRole},
			apiCall:                updateDiscoveryIgnition,
			expectUnauthorizedCode: http.StatusForbidden,
		},
		{
			name:         "List support features",
			allowedRoles: []ocm.RoleType{ocm.AdminRole, ocm.UserRole, ocm.ReadOnlyAdminRole},
			apiCall:      GetSupportedFeatures,
		},
		{
			name:         "List support architectures",
			allowedRoles: []ocm.RoleType{ocm.AdminRole, ocm.UserRole, ocm.ReadOnlyAdminRole},
			apiCall:      GetSupportedArchitectures,
		},
	}

	for _, tt := range tests {
		It(fmt.Sprintf("test %s", tt.name), func() {
			userAuthSupport := len(tt.allowedRoles) > 0
			By(fmt.Sprintf("%s: with user scope", tt.name), func() {
				userRoleSupport := funk.Contains(tt.allowedRoles, ocm.UserRole)
				if userAuthSupport {
					failCapabilityReview(1)
					if userRoleSupport {
						passAccessReview(1)
					}
				}
				defer authzCache.Flush()
				err := tt.apiCall(ctx, userClient)
				if userRoleSupport {
					assert.Equal(t, err, nil)
				} else {
					assert.NotEqual(t, err, nil)
					assert.Contains(t, err.Error(), strconv.Itoa(tt.expectUnauthorizedCode))

				}
			})
			By(fmt.Sprintf("%s: with read-only-admin scope", tt.name), func() {
				readOnlyAdminRoleSupport := funk.Contains(tt.allowedRoles, ocm.ReadOnlyAdminRole)
				if userAuthSupport {
					passCapabilityReview(1)
					if readOnlyAdminRoleSupport {
						passAccessReview(1)
					}
				}
				defer authzCache.Flush()
				err := tt.apiCall(ctx, userClient)
				if readOnlyAdminRoleSupport {
					assert.Equal(t, err, nil)
				} else {
					assert.NotEqual(t, err, nil)
					assert.Contains(t, err.Error(), strconv.Itoa(tt.expectUnauthorizedCode))
				}
			})
			By(fmt.Sprintf("%s: with admin scope", tt.name), func() {
				adminUsers = []string{"test@user"}
				defer func() {
					adminUsers = []string{}
				}()
				adminRoleSupport := funk.Contains(tt.allowedRoles, ocm.AdminRole)
				if userAuthSupport {
					if adminRoleSupport {
						passAccessReview(1)
					}
				}
				defer authzCache.Flush()
				err := tt.apiCall(ctx, userClient)
				if adminRoleSupport {
					assert.Equal(t, err, nil)
				} else {
					assert.NotEqual(t, err, nil)
					assert.Contains(t, err.Error(), strconv.Itoa(tt.expectUnauthorizedCode))
				}
			})
			By(fmt.Sprintf("%s: with agent auth", tt.name), func() {
				if tt.agentAuthSupport {
					passAccessReview(1)
				}
				defer authzCache.Flush()
				err := tt.apiCall(ctx, agentClient)
				if tt.agentAuthSupport {
					assert.Equal(t, err, nil)
				} else {
					assert.NotEqual(t, err, nil)
					assert.Contains(t, err.Error(), strconv.Itoa(http.StatusUnauthorized))
				}
			})
		})
	}
})

func registerCluster(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2RegisterCluster(
		ctx,
		&installer.V2RegisterClusterParams{
			NewClusterParams: &models.ClusterCreateParams{
				Name:             swag.String("test"),
				OpenshiftVersion: swag.String(common.TestDefaultConfig.OpenShiftVersion),
				PullSecret:       swag.String(`{\"auths\":{\"cloud.openshift.com\":{\"auth\":\"dXNlcjpwYXNzd29yZAo=\",\"email\":\"r@r.com\"}}}`),
			},
		})
	return err
}

func listClusters(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2ListClusters(ctx, &installer.V2ListClustersParams{})
	return err
}

func getCluster(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2GetCluster(
		ctx,
		&installer.V2GetClusterParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func updateCluster(ctx context.Context, cli *client.AssistedInstall) error {
	dnsDomain := "a.com"
	_, err := cli.Installer.V2UpdateCluster(
		ctx,
		&installer.V2UpdateClusterParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			ClusterUpdateParams: &models.V2ClusterUpdateParams{
				BaseDNSDomain: &dnsDomain,
			}})
	return err
}

func deregisterCluster(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2DeregisterCluster(
		ctx,
		&installer.V2DeregisterClusterParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func downloadClusterFiles(ctx context.Context, cli *client.AssistedInstall) error {
	file, err := os.CreateTemp("", "test")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	_, err = cli.Installer.V2DownloadClusterFiles(
		ctx,
		&installer.V2DownloadClusterFilesParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			FileName:  "bootstrap.ign",
		},
		file)
	return err
}

func getPresignedForClusterFiles(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2GetPresignedForClusterFiles(
		ctx,
		&installer.V2GetPresignedForClusterFilesParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			FileName:  "bootstrap.ign",
		})
	return err
}

func getCredentials(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2GetCredentials(
		ctx,
		&installer.V2GetCredentialsParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func downloadClusterKubeconfig(ctx context.Context, cli *client.AssistedInstall) error {
	file, err := os.CreateTemp("", "test")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	_, err = cli.Installer.V2DownloadClusterCredentials(
		ctx,
		&installer.V2DownloadClusterCredentialsParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			FileName:  "kubeconfig",
		},
		file)
	return err
}

func getClusterInstallConfig(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2GetClusterInstallConfig(
		ctx,
		&installer.V2GetClusterInstallConfigParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func updateClusterInstallConfig(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2UpdateClusterInstallConfig(
		ctx,
		&installer.V2UpdateClusterInstallConfigParams{
			ClusterID:           strfmt.UUID(uuid.New().String()),
			InstallConfigParams: `{"controlPlane": {"hyperthreading": "Disabled"}}`,
		})
	return err
}

func uploadClusterIngressCert(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2UploadClusterIngressCert(
		ctx,
		&installer.V2UploadClusterIngressCertParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func installCluster(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2InstallCluster(
		ctx,
		&installer.V2InstallClusterParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func cancelInstallation(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2CancelInstallation(
		ctx,
		&installer.V2CancelInstallationParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func resetCluster(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2ResetCluster(
		ctx,
		&installer.V2ResetClusterParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func completeInstallation(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2CompleteInstallation(
		ctx,
		&installer.V2CompleteInstallationParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			CompletionParams: &models.CompletionParams{
				IsSuccess: swag.Bool(true),
				ErrorInfo: "",
			},
		})
	return err
}

func registerHost(ctx context.Context, cli *client.AssistedInstall) error {
	hostId := strfmt.UUID(uuid.New().String())
	_, err := cli.Installer.V2RegisterHost(
		ctx,
		&installer.V2RegisterHostParams{
			InfraEnvID: strfmt.UUID(uuid.New().String()),
			NewHostParams: &models.HostCreateParams{
				HostID: &hostId,
			},
		})
	return err
}

func listHosts(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2ListHosts(
		ctx,
		&installer.V2ListHostsParams{
			InfraEnvID: strfmt.UUID(uuid.New().String()),
		})
	return err
}

func getHost(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2GetHost(
		ctx,
		&installer.V2GetHostParams{
			InfraEnvID: strfmt.UUID(uuid.New().String()),
			HostID:     strfmt.UUID(uuid.New().String()),
		})
	return err
}

func deregisterHost(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2DeregisterHost(
		ctx,
		&installer.V2DeregisterHostParams{
			InfraEnvID: strfmt.UUID(uuid.New().String()),
			HostID:     strfmt.UUID(uuid.New().String()),
		})
	return err
}

func updateHostInstallProgress(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2UpdateHostInstallProgress(
		ctx,
		&installer.V2UpdateHostInstallProgressParams{
			InfraEnvID: strfmt.UUID(uuid.New().String()),
			HostID:     strfmt.UUID(uuid.New().String()),
			HostProgress: &models.HostProgress{
				CurrentStage: models.HostStageStartingInstallation,
			},
		})
	return err
}

func getNextSteps(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2GetNextSteps(
		ctx,
		&installer.V2GetNextStepsParams{
			InfraEnvID: strfmt.UUID(uuid.New().String()),
			HostID:     strfmt.UUID(uuid.New().String()),
		})
	return err
}

func postStepReply(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.V2PostStepReply(
		ctx,
		&installer.V2PostStepReplyParams{
			InfraEnvID: strfmt.UUID(uuid.New().String()),
			HostID:     strfmt.UUID(uuid.New().String()),
		})
	return err
}

func uploadHostLogs(ctx context.Context, cli *client.AssistedInstall) error {
	hostId := strfmt.UUID(uuid.New().String())
	file, err := os.CreateTemp("", "test")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	_, err = cli.Installer.V2UploadLogs(
		ctx,
		&installer.V2UploadLogsParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			HostID:    &hostId,
			Upfile:    file,
			LogsType:  string(models.LogsTypeHost),
		})
	return err
}

func downloadHostLogs(ctx context.Context, cli *client.AssistedInstall) error {
	logsType := string(models.LogsTypeHost)
	hostId := strfmt.UUID(uuid.New().String())
	file, err := os.CreateTemp("", "test")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	_, err = cli.Installer.V2DownloadClusterLogs(
		ctx,
		&installer.V2DownloadClusterLogsParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			HostID:    &hostId,
			LogsType:  &logsType,
		},
		file)
	return err
}

func uploadLogs(ctx context.Context, cli *client.AssistedInstall) error {
	file, err := os.CreateTemp("", "test")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	hostId := strfmt.UUID(uuid.New().String())
	_, err = cli.Installer.V2UploadLogs(
		ctx,
		&installer.V2UploadLogsParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			HostID:    &hostId,
			LogsType:  string(models.LogsTypeController),
			Upfile:    file,
		})
	return err
}

func downloadClusterLogs(ctx context.Context, cli *client.AssistedInstall) error {
	logsType := string(models.LogsTypeController)
	file, err := os.CreateTemp("", "test")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	_, err = cli.Installer.V2DownloadClusterLogs(
		ctx,
		&installer.V2DownloadClusterLogsParams{
			ClusterID: strfmt.UUID(uuid.New().String()),
			LogsType:  &logsType,
		},
		file)
	return err
}

func listEvents(ctx context.Context, cli *client.AssistedInstall) error {
	clusterId := strfmt.UUID(uuid.New().String())
	hostId := strfmt.UUID(uuid.New().String())
	_, err := cli.Events.V2ListEvents(
		ctx,
		&events.V2ListEventsParams{
			ClusterID: &clusterId,
			HostIds:   []strfmt.UUID{hostId},
		})
	return err
}

func listManagedDomains(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.ManagedDomains.V2ListManagedDomains(
		ctx,
		&managed_domains.V2ListManagedDomainsParams{})
	return err
}

func listComponentVersions(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Versions.V2ListComponentVersions(
		ctx,
		&versions.V2ListComponentVersionsParams{})
	return err
}

func listSupportedOpenshiftVersions(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Versions.V2ListSupportedOpenshiftVersions(
		ctx,
		&versions.V2ListSupportedOpenshiftVersionsParams{})
	return err
}

func registerAddHostsCluster(ctx context.Context, cli *client.AssistedInstall) error {
	clusterName := "add-hosts-cluster"
	apiVIPDnsname := "api-vip.redhat.com"
	openshiftClusterID := strfmt.UUID(uuid.New().String())
	_, err := cli.Installer.V2ImportCluster(
		ctx,
		&installer.V2ImportClusterParams{
			NewImportClusterParams: &models.ImportClusterParams{
				APIVipDnsname:      &apiVIPDnsname,
				Name:               &clusterName,
				OpenshiftVersion:   common.TestDefaultConfig.OpenShiftVersion,
				OpenshiftClusterID: &openshiftClusterID,
			},
		})
	return err
}

func v2DownloadInfraEnvFiles(ctx context.Context, cli *client.AssistedInstall) error {
	file, err := os.CreateTemp("", "test")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	_, err = cli.Installer.V2DownloadInfraEnvFiles(
		ctx,
		&installer.V2DownloadInfraEnvFilesParams{
			InfraEnvID: strfmt.UUID(uuid.New().String()),
			FileName:   "discovery.ign",
		},
		file)
	return err
}

func updateDiscoveryIgnition(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.UpdateInfraEnv(
		ctx,
		&installer.UpdateInfraEnvParams{
			InfraEnvID:           strfmt.UUID(uuid.New().String()),
			InfraEnvUpdateParams: &models.InfraEnvUpdateParams{IgnitionConfigOverride: ""},
		})
	return err
}

func GetSupportedFeatures(ctx context.Context, cli *client.AssistedInstall) error {
	featureParams := &installer.GetSupportedFeaturesParams{OpenshiftVersion: common.TestDefaultConfig.OpenShiftVersion}
	_, err := cli.Installer.GetSupportedFeatures(ctx, featureParams)
	return err
}

func GetSupportedArchitectures(ctx context.Context, cli *client.AssistedInstall) error {
	_, err := cli.Installer.GetSupportedArchitectures(ctx, &installer.GetSupportedArchitecturesParams{OpenshiftVersion: common.TestDefaultConfig.OpenShiftVersion})
	return err
}

var _ = Describe("imageTokenAuthorizer", func() {
	var (
		a   *AuthzHandler
		ctx context.Context
	)

	BeforeEach(func() {
		log := logrus.New()
		log.SetOutput(io.Discard)
		a = &AuthzHandler{log: log.WithField("pkg", "auth")}
		ctx = context.Background()
	})

	It("succeeds when the request id matches the claim id", func() {
		id := "ed172693-7c24-4add-8dfc-2bfa536b0cbb"
		claims := jwt.MapClaims{"sub": id}
		ctx = context.WithValue(ctx, restapi.AuthKey, claims)
		ctx = params.SetParam(ctx, "infra_env_id", id)

		Expect(a.imageTokenAuthorizer(ctx)).To(Succeed())
	})

	It("fails if the auth payload is missing", func() {
		id := "ed172693-7c24-4add-8dfc-2bfa536b0cbb"
		ctx = params.SetParam(ctx, "infra_env_id", id)

		Expect(a.imageTokenAuthorizer(ctx)).NotTo(Succeed())
	})

	It("fails if the claims are the wrong type", func() {
		id := "ed172693-7c24-4add-8dfc-2bfa536b0cbb"
		claims := map[string]string{"sub": id}
		ctx = context.WithValue(ctx, restapi.AuthKey, claims)
		ctx = params.SetParam(ctx, "infra_env_id", id)

		Expect(a.imageTokenAuthorizer(ctx)).NotTo(Succeed())
	})

	It("fails if the sub claim is missing", func() {
		ctx = context.WithValue(ctx, restapi.AuthKey, jwt.MapClaims{})
		ctx = params.SetParam(ctx, "infra_env_id", "ed172693-7c24-4add-8dfc-2bfa536b0cbb")
		Expect(a.imageTokenAuthorizer(ctx)).NotTo(Succeed())
	})

	It("fails if the infraEnv ID isn't in the request", func() {
		id := "ed172693-7c24-4add-8dfc-2bfa536b0cbb"
		claims := jwt.MapClaims{"sub": id}
		ctx = context.WithValue(ctx, restapi.AuthKey, claims)

		Expect(a.imageTokenAuthorizer(ctx)).NotTo(Succeed())
	})

	It("fails if the request id doesn't match the claim id", func() {
		claims := jwt.MapClaims{"sub": "ed172693-7c24-4add-8dfc-2bfa536b0cbb"}
		ctx = context.WithValue(ctx, restapi.AuthKey, claims)
		ctx = params.SetParam(ctx, "infra_env_id", "76c37ebc-94e5-4ddf-bcf8-3cf27c5edab6")

		Expect(a.imageTokenAuthorizer(ctx)).NotTo(Succeed())
	})
})

// Finding 1: request-scoped memoization must bound AMS AccessReview calls when a
// single request authorizes many resources, without caching across requests
// (which would delay revocation).
var _ = Describe("request-scoped AMS access-review memoization", func() {
	var (
		db            *gorm.DB
		dbName        string
		ctrl          *gomock.Controller
		authorization *ocm.MockOCMAuthorization
		handler       *AuthzHandler
		subA, subB    strfmt.UUID
		payload       *ocm.AuthPayload
	)

	// create inserts a cluster owned by "owner" (so the engineer is never the
	// strict owner) bound to the given subscription, and returns its ID.
	createCluster := func(sub strfmt.UUID) strfmt.UUID {
		id := strfmt.UUID(uuid.NewString())
		Expect(db.Create(&common.Cluster{Cluster: models.Cluster{
			ID: &id, Kind: swag.String(models.ClusterKindCluster),
			UserName: "owner", OrgID: "org1", AmsSubscriptionID: sub,
		}}).Error).To(Succeed())
		return id
	}

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		ctrl = gomock.NewController(GinkgoT())
		authorization = ocm.NewMockOCMAuthorization(ctrl)
		subA = strfmt.UUID(uuid.NewString())
		subB = strfmt.UUID(uuid.NewString())
		handler = &AuthzHandler{
			cfg:    &Config{AuthType: TypeRHSSO, EnableOrgTenancy: true},
			db:     db,
			log:    logrus.New(),
			client: &ocm.Client{Authorization: authorization, Cache: cache.New(time.Minute, time.Minute)},
		}
		// The engineer is not a provisioner, forcing the per-subscription grant path.
		handler.client.Cache.Set("assisted-installer-create:engineer", false, cache.DefaultExpiration)
		payload = &ocm.AuthPayload{Username: "engineer", Organization: "org1", Role: ocm.UserRole}
	})

	AfterEach(func() {
		ctrl.Finish()
		common.DeleteTestDB(db, dbName)
	})

	It("issues a single AccessReview per distinct subscription within one request", func() {
		// Three clusters share subA, two share subB -> six clusters, two subs.
		clusters := []strfmt.UUID{
			createCluster(subA), createCluster(subA), createCluster(subA),
			createCluster(subB), createCluster(subB),
		}
		// Exactly one review per distinct subscription, not one per cluster.
		authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subA.String(), ocm.Subscription).
			Return(true, nil).Times(1)
		authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subB.String(), ocm.Subscription).
			Return(true, nil).Times(1)

		ctx := context.WithValue(context.Background(), restapi.AuthKey, payload)
		ctx = ContextWithAccessReviewCache(ctx)
		for _, id := range clusters {
			allowed, err := handler.HasAccessTo(ctx, &common.Cluster{Cluster: models.Cluster{ID: &id}}, ReadAction)
			Expect(err).NotTo(HaveOccurred())
			Expect(allowed).To(BeTrue())
		}
	})

	It("issues one AccessReview per resource when no request cache is present", func() {
		id1 := createCluster(subA)
		id2 := createCluster(subA)
		// Without a request-scoped cache each read consults AMS independently.
		authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subA.String(), ocm.Subscription).
			Return(true, nil).Times(2)

		ctx := context.WithValue(context.Background(), restapi.AuthKey, payload)
		for _, id := range []strfmt.UUID{id1, id2} {
			allowed, err := handler.HasAccessTo(ctx, &common.Cluster{Cluster: models.Cluster{ID: &id}}, ReadAction)
			Expect(err).NotTo(HaveOccurred())
			Expect(allowed).To(BeTrue())
		}
	})

	It("does not cache across requests, so revocation takes effect on the next request", func() {
		id := createCluster(subA)
		gomock.InOrder(
			authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subA.String(), ocm.Subscription).
				Return(true, nil).Times(1),
			authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subA.String(), ocm.Subscription).
				Return(false, nil).Times(1),
		)
		obj := func() *common.Cluster { return &common.Cluster{Cluster: models.Cluster{ID: &id}} }

		// First request (fresh cache): granted.
		ctx1 := ContextWithAccessReviewCache(context.WithValue(context.Background(), restapi.AuthKey, payload))
		Expect(handler.HasAccessTo(ctx1, obj(), ReadAction)).To(BeTrue())

		// Second request (fresh cache): grant revoked, denied immediately.
		ctx2 := ContextWithAccessReviewCache(context.WithValue(context.Background(), restapi.AuthKey, payload))
		Expect(handler.HasAccessTo(ctx2, obj(), ReadAction)).To(BeFalse())
	})

	It("coalesces the update and read reviews of a single object into one AccessReview", func() {
		id := createCluster(subA)
		// checkUpdateAccessToObj-style sequence: update check then read check on the
		// same object. With a request cache this is one AMS review, not two.
		authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subA.String(), ocm.Subscription).
			Return(true, nil).Times(1)

		ctx := ContextWithAccessReviewCache(context.WithValue(context.Background(), restapi.AuthKey, payload))
		obj := &common.Cluster{Cluster: models.Cluster{ID: &id}}
		Expect(handler.HasAccessTo(ctx, obj, UpdateAction)).To(BeTrue())
		Expect(handler.HasAccessTo(ctx, obj, ReadAction)).To(BeTrue())
	})
})

// Finding 3: an empty username must never be treated as ownership.
var _ = Describe("empty username ownership guard", func() {
	var (
		db     *gorm.DB
		dbName string
	)

	BeforeEach(func() { db, dbName = common.PrepareTestDB() })
	AfterEach(func() { common.DeleteTestDB(db, dbName) })

	It("does not match a record whose owner column is empty", func() {
		handler := &AuthzHandler{
			cfg: &Config{AuthType: TypeRHSSO, EnableOrgTenancy: true},
			db:  db, log: logrus.New(),
		}
		id := strfmt.UUID(uuid.NewString())
		// A record with an empty user_name must not be "owned" by an empty-username caller.
		Expect(db.Create(&common.Cluster{Cluster: models.Cluster{
			ID: &id, Kind: swag.String(models.ClusterKindCluster), UserName: "", OrgID: "org1",
		}}).Error).To(Succeed())

		owned, err := handler.isObjectOwnedByUser(id.String(), &common.Cluster{}, &ocm.AuthPayload{Username: ""})
		Expect(err).NotTo(HaveOccurred())
		Expect(owned).To(BeFalse())
	})
})

var _ = Describe("RHSSO draft delegation requests", func() {
	var (
		db                           *gorm.DB
		dbName                       string
		ctrl                         *gomock.Controller
		authorization                *ocm.MockOCMAuthorization
		handler                      *AuthzHandler
		server                       *httptest.Server
		clusterID, infraEnvID, subID strfmt.UUID
		grant, provisioner           atomic.Bool
		amsUnavailable               atomic.Bool
		createUnavailable            atomic.Bool
	)

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
		ctrl = gomock.NewController(GinkgoT())
		authorization = ocm.NewMockOCMAuthorization(ctrl)
		clusterID = strfmt.UUID(uuid.NewString())
		infraEnvID = strfmt.UUID(uuid.NewString())
		subID = strfmt.UUID(uuid.NewString())
		grant.Store(false)
		provisioner.Store(false)
		amsUnavailable.Store(false)
		createUnavailable.Store(false)
		Expect(db.Create(&common.Cluster{Cluster: models.Cluster{
			ID: &clusterID, Kind: swag.String(models.ClusterKindCluster),
			UserName: "owner", OrgID: "org1", AmsSubscriptionID: subID,
		}}).Error).NotTo(HaveOccurred())
		Expect(db.Create(&common.InfraEnv{InfraEnv: models.InfraEnv{
			ID: &infraEnvID, UserName: "engineer", OrgID: "org1", ClusterID: clusterID,
		}}).Error).NotTo(HaveOccurred())

		handler = &AuthzHandler{
			cfg: &Config{AuthType: TypeRHSSO, EnableOrgTenancy: true, AllowDeleteWithEditGrant: false},
			db:  db, log: logrus.New(),
			client: &ocm.Client{Authorization: authorization, Cache: cache.New(time.Minute, time.Minute)},
		}
		authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionCreate, "", ocm.BareMetalClusterResource).
			DoAndReturn(func(context.Context, string, string, string, string) (bool, error) {
				if createUnavailable.Load() {
					return false, errors.New("AMS unavailable")
				}
				return provisioner.Load(), nil
			}).AnyTimes()
		authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionUpdate, subID.String(), ocm.Subscription).
			DoAndReturn(func(context.Context, string, string, string, string) (bool, error) {
				if amsUnavailable.Load() {
					return false, errors.New("AMS unavailable")
				}
				return grant.Load(), nil
			}).AnyTimes()
		authorization.EXPECT().AccessReview(gomock.Any(), "engineer", ocm.AMSActionDelete, subID.String(), ocm.Subscription).
			Return(false, nil).AnyTimes()
		// Pull-secret authentication caches and reuses this payload between requests.
		agentPayload := &ocm.AuthPayload{Username: "engineer", Organization: "org1", Role: ocm.UserRole}
		h, err := restapi.Handler(restapi.Config{
			AuthUserAuth: func(string) (interface{}, error) {
				return &ocm.AuthPayload{Username: "engineer", Organization: "org1", Role: ocm.UserRole}, nil
			},
			AuthAgentAuth: func(string) (interface{}, error) { return agentPayload, nil },
			Authorizer:    handler.CreateAuthorizer(), InstallerAPI: fakeInventory{},
			InnerMiddleware: params.ContextHandler(), Logger: func(string, ...interface{}) {},
		})
		Expect(err).NotTo(HaveOccurred())
		server = httptest.NewServer(h)
	})

	AfterEach(func() {
		server.Close()
		ctrl.Finish()
		common.DeleteTestDB(db, dbName)
	})

	request := func(method, path, body string) int {
		req, err := http.NewRequest(method, server.URL+"/api/assisted-install/v2"+path, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer engineer")
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode
	}

	It("hides an unassigned cluster and its credentials from an organization member", func() {
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusNotFound))
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String()+"/credentials", "")).To(Equal(http.StatusNotFound))
	})

	It("permits a delegated read and install without allowing cluster creation", func() {
		grant.Store(true)
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusOK))
		Expect(request(http.MethodPost, "/clusters/"+clusterID.String()+"/actions/install", "")).To(Equal(http.StatusAccepted))
		Expect(request(http.MethodPost, "/clusters", `{}`)).To(Equal(http.StatusForbidden))
		Expect(request(http.MethodPost, "/clusters/import", `{}`)).To(Equal(http.StatusForbidden))
	})

	It("requires separate delete permission for an update-only delegate", func() {
		grant.Store(true)
		Expect(request(http.MethodDelete, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusForbidden))
		Expect(request(http.MethodDelete, "/infra-envs/"+infraEnvID.String(), "")).To(Equal(http.StatusForbidden))
	})

	It("revokes reads and image URL generation on an engineer-created bound InfraEnv", func() {
		grant.Store(true)
		Expect(request(http.MethodGet, "/infra-envs/"+infraEnvID.String(), "")).To(Equal(http.StatusOK))
		grant.Store(false)
		Expect(request(http.MethodGet, "/infra-envs/"+infraEnvID.String(), "")).To(Equal(http.StatusNotFound))
		Expect(request(http.MethodGet, "/infra-envs/"+infraEnvID.String()+"/downloads/image-url", "")).To(Equal(http.StatusNotFound))
	})

	It("applies the same grant requirement to internal reads", func() {
		ctx := context.WithValue(context.Background(), restapi.AuthKey, &ocm.AuthPayload{
			Username: "engineer", Organization: "org1", Role: ocm.UserRole,
		})
		cluster, err := common.GetClusterFromDB(db, clusterID, common.SkipEagerLoading)
		Expect(err).NotTo(HaveOccurred())
		Expect(handler.HasAccessTo(ctx, cluster, ReadAction)).To(BeFalse())
		infraEnv, err := common.GetInfraEnvFromDB(db, infraEnvID)
		Expect(err).NotTo(HaveOccurred())
		Expect(handler.HasAccessTo(ctx, infraEnv, ReadAction)).To(BeFalse())
	})

	It("fails closed when AMS is unavailable", func() {
		grant.Store(true)
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusOK))
		amsUnavailable.Store(true)
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusInternalServerError))
	})

	It("does not cache a failed global access review", func() {
		createUnavailable.Store(true)
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusInternalServerError))
		createUnavailable.Store(false)
		grant.Store(true)
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusOK))
	})

	It("does not request an unscoped grant when the cluster has no subscription", func() {
		Expect(db.Model(&common.Cluster{}).Where("id = ?", clusterID).Update("ams_subscription_id", "").Error).To(Succeed())
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusNotFound))
	})

	It("does not treat an empty organization as shared ownership", func() {
		Expect(db.Model(&common.Cluster{}).Where("id = ?", clusterID).Update("org_id", "").Error).To(Succeed())
		provisioner.Store(true)
		ctx := context.WithValue(context.Background(), restapi.AuthKey, &ocm.AuthPayload{
			Username: "engineer", Role: ocm.UserRole,
		})
		obj := &common.Cluster{Cluster: models.Cluster{ID: &clusterID}}
		Expect(handler.HasAccessTo(ctx, obj, ReadAction)).To(BeFalse())
	})

	It("keeps read-only administrators read-only even on their own cluster", func() {
		ctx := context.WithValue(context.Background(), restapi.AuthKey, &ocm.AuthPayload{
			Username: "owner", Organization: "org1", Role: ocm.ReadOnlyAdminRole,
		})
		obj := &common.Cluster{Cluster: models.Cluster{ID: &clusterID}}
		Expect(handler.HasAccessTo(ctx, obj, ReadAction)).To(BeTrue())
		Expect(handler.HasAccessTo(ctx, obj, UpdateAction)).To(BeFalse())
		Expect(handler.HasAccessTo(ctx, obj, DeleteAction)).To(BeFalse())
	})

	It("preserves organization-wide reads for provisioners", func() {
		provisioner.Store(true)
		Expect(request(http.MethodGet, "/clusters/"+clusterID.String(), "")).To(Equal(http.StatusOK))
	})

	It("safely authorizes concurrent requests sharing a cached agent identity", func() {
		grant.Store(true)
		const count = 8
		statuses := make(chan int, count)
		requestErrors := make(chan error, count)
		for i := 0; i < count; i++ {
			go func() {
				req, err := http.NewRequest(http.MethodGet, server.URL+"/api/assisted-install/v2/clusters/"+clusterID.String(), nil)
				if err != nil {
					requestErrors <- err
					return
				}
				req.Header.Set("X-Secret-Key", "test-pull-secret")
				resp, err := server.Client().Do(req)
				if err != nil {
					requestErrors <- err
					return
				}
				defer resp.Body.Close()
				if _, err = io.Copy(io.Discard, resp.Body); err != nil {
					requestErrors <- err
					return
				}
				statuses <- resp.StatusCode
			}()
		}
		for i := 0; i < count; i++ {
			select {
			case err := <-requestErrors:
				Expect(err).NotTo(HaveOccurred())
			case status := <-statuses:
				Expect(status).To(Equal(http.StatusOK))
			}
		}
	})
})

var _ = Describe("delete grant configuration", func() {
	It("defaults to preserving edit-grant deletion when unset", func() {
		// A unique prefix avoids depending on the developer's service configuration.
		var cfg Config
		Expect(envconfig.Process("DRAFT_DELEGATION_DEFAULT_TEST", &cfg)).To(Succeed())
		Expect(cfg.AllowDeleteWithEditGrant).To(BeTrue())
	})
})
