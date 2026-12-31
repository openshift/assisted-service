package cluster

import (
	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/models"
	"gorm.io/gorm"
)

func newNamedCluster(name, userName string) common.Cluster {
	id := strfmt.UUID(uuid.New().String())
	return common.Cluster{Cluster: models.Cluster{
		ID:       &id,
		Kind:     swag.String(models.ClusterKindCluster),
		Name:     name,
		UserName: userName,
	}}
}

func storedClusters(db *gorm.DB, name string) []common.Cluster {
	var stored []common.Cluster
	Expect(db.Where("name = ?", name).Find(&stored).Error).NotTo(HaveOccurred())
	return stored
}

// Covers api_tests/test_auth.py::TestAuth::test_users_can_create_cluster_with_same_name.
// Two users can each store a cluster with one shared name. Each cluster keeps its own
// id and owner. Creating the clusters through the API stays in the API test.
var _ = Describe("test_users_can_create_cluster_with_same_name", func() {
	var (
		db     *gorm.DB
		dbName string
	)

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
	})

	AfterEach(func() {
		common.DeleteTestDB(db, dbName)
	})

	It("stores one cluster for each user under the same name", func() {
		const name = "shared-cluster-name"
		first := newNamedCluster(name, "user1")
		second := newNamedCluster(name, "user2")
		Expect(db.Create(&first).Error).NotTo(HaveOccurred())
		Expect(db.Create(&second).Error).NotTo(HaveOccurred())

		stored := storedClusters(db, name)
		Expect(stored).To(HaveLen(2))
		Expect(stored[0].Name).To(Equal(stored[1].Name))
		Expect(stored[0].ID.String()).NotTo(Equal(stored[1].ID.String()))

		owners := map[string]string{}
		for _, cluster := range stored {
			owners[cluster.UserName] = cluster.ID.String()
		}
		Expect(owners).To(HaveKey("user1"))
		Expect(owners).To(HaveKey("user2"))
		Expect(owners["user1"]).NotTo(Equal(owners["user2"]))
	})
})

// Covers api_tests/test_general.py::TestGeneral::test_cluster_unique_name.
// One user can store two clusters with the same name. The clusters share that
// name and keep different ids. Creating the second cluster through the API stays
// in the API test.
var _ = Describe("test_cluster_unique_name", func() {
	var (
		db     *gorm.DB
		dbName string
	)

	BeforeEach(func() {
		db, dbName = common.PrepareTestDB()
	})

	AfterEach(func() {
		common.DeleteTestDB(db, dbName)
	})

	It("stores two clusters with the same name for one user", func() {
		const name = "repeated-cluster-name"
		first := newNamedCluster(name, "user1")
		second := newNamedCluster(name, "user1")
		Expect(db.Create(&first).Error).NotTo(HaveOccurred())
		Expect(db.Create(&second).Error).NotTo(HaveOccurred())

		stored := storedClusters(db, name)
		Expect(stored).To(HaveLen(2))
		Expect(stored[0].Name).To(Equal(name))
		Expect(stored[1].Name).To(Equal(name))
		Expect(stored[0].UserName).To(Equal("user1"))
		Expect(stored[1].UserName).To(Equal("user1"))
		Expect(stored[0].ID.String()).NotTo(Equal(stored[1].ID.String()))
	})
})
