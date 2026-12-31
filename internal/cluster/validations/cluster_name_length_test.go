package validations

import (
	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/models"
)

func clusterCreateParams(name string) *models.ClusterCreateParams {
	return &models.ClusterCreateParams{
		Name:             swag.String(name),
		OpenshiftVersion: swag.String("4.14.0"),
		PullSecret:       swag.String("{}"),
	}
}

// test_cluster_name_length checks the API limits of 1 to 54 characters.
// An empty name is rejected on create and on update. One character, 54
// characters, and a numeric name are accepted by the length check and the name format.
var _ = Describe("test_cluster_name_length", func() {
	const (
		minName = "t"
		maxName = "this-is-a-very-long-cluster-name-this-is-a-very-long-s"
		tooLong = "this-is-a-very-long-cluster-name-this-is-a-very-long-sf"
		numeric = "1710"
	)

	It("accepts names from 1 to 54 characters", func() {
		Expect(minName).To(HaveLen(1))
		Expect(maxName).To(HaveLen(54))
		Expect(tooLong).To(HaveLen(55))
		Expect(numeric).To(HaveLen(4))

		Expect(clusterCreateParams("").Validate(strfmt.Default)).To(MatchError(ContainSubstring("name in body should be at least 1 chars long")))
		Expect((&models.V2ClusterUpdateParams{Name: swag.String("")}).Validate(strfmt.Default)).To(MatchError(ContainSubstring("name in body should be at least 1 chars long")))
		Expect((&models.V2ClusterUpdateParams{}).Validate(strfmt.Default)).To(Succeed())

		for _, name := range []string{minName, maxName, numeric} {
			Expect(clusterCreateParams(name).Validate(strfmt.Default)).To(Succeed())
			Expect((&models.V2ClusterUpdateParams{Name: swag.String(name)}).Validate(strfmt.Default)).To(Succeed())
			Expect(ValidateClusterNameFormat(name, string(models.PlatformTypeBaremetal))).To(Succeed())
		}

		Expect(clusterCreateParams(tooLong).Validate(strfmt.Default)).To(MatchError(ContainSubstring("name in body should be at most 54 chars long")))
		Expect((&models.V2ClusterUpdateParams{Name: swag.String(tooLong)}).Validate(strfmt.Default)).To(MatchError(ContainSubstring("name in body should be at most 54 chars long")))
	})
})
