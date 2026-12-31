package host

import (
	"github.com/go-openapi/strfmt"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/internal/common"
	eventgen "github.com/openshift/assisted-service/internal/common/events"
	"github.com/openshift/assisted-service/models"
)

// test_prepare_installation_unable_download_image covers the host check that
// fails when a release image cannot be pulled, and the host event emitted
// when that validation changes from success to failure.
var _ = Describe("test_prepare_installation_unable_download_image", func() {
	const releaseImage = "quay.io/openshift-release-dev/ocp-release:4.14.0-x86_64"

	imageStatus := func(result models.ContainerImageAvailabilityResult) string {
		raw, err := common.MarshalImageStatuses(common.ImageStatuses{
			releaseImage: {
				Name:   releaseImage,
				Result: result,
			},
		})
		Expect(err).NotTo(HaveOccurred())
		return raw
	}

	It("fails container-images-available when the release image cannot be pulled", func() {
		v := &validator{log: common.GetTestLog()}
		status, message := v.sucessfullOrUnknownContainerImagesAvailability(&validationContext{
			host: &models.Host{ImagesStatus: imageStatus(models.ContainerImageAvailabilityResultFailure)},
		})
		Expect(status).To(Equal(ValidationFailure))
		Expect(message).To(ContainSubstring("Failed to fetch container images needed for installation from " + releaseImage))

		hostID := strfmt.UUID(uuid.New().String())
		infraEnvID := strfmt.UUID(uuid.New().String())
		clusterID := strfmt.UUID(uuid.New().String())
		event := eventgen.NewHostValidationFailedEvent(
			hostID, infraEnvID, &clusterID, "master-0",
			string(models.HostValidationIDContainerImagesAvailable),
			"that used to succeed is now failing",
		)
		Expect(event.GetName()).To(Equal(eventgen.HostValidationFailedEventName))
		Expect(event.FormatMessage()).To(ContainSubstring(
			"validation 'container-images-available' that used to succeed is now failing"))

		status, message = v.sucessfullOrUnknownContainerImagesAvailability(&validationContext{
			host: &models.Host{ImagesStatus: imageStatus(models.ContainerImageAvailabilityResultSuccess)},
		})
		Expect(status).To(Equal(ValidationSuccess))
		Expect(message).To(ContainSubstring("pulled successfully"))
	})
})
