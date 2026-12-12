package versions

import (
	"context"

	"github.com/go-openapi/swag"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/openshift/assisted-service/internal/common"
	"github.com/openshift/assisted-service/models"
	"github.com/pkg/errors"
	"go.uber.org/mock/gomock"
)

var _ = Describe("NewHandler", func() {
	validateNewHandler := func(releaseImages models.ReleaseImages) error {
		_, err := NewHandler(common.GetTestLog(), nil, releaseImages, NewMustGatherVersionCache(), "", nil, nil, nil, true, nil)
		return err
	}

	It("succeeds if no release images are specified", func() {
		releaseImages := models.ReleaseImages{}
		Expect(validateNewHandler(releaseImages)).To(Succeed())
	})

	It("succeeds with valid release images", func() {
		releaseImages := models.ReleaseImages{
			&models.ReleaseImage{
				CPUArchitecture:  swag.String(common.X86CPUArchitecture),
				OpenshiftVersion: swag.String("4.9"),
				URL:              swag.String("release_4.9"),
				Version:          swag.String("4.9-candidate"),
			},
			&models.ReleaseImage{
				CPUArchitecture:  swag.String(common.ARM64CPUArchitecture),
				OpenshiftVersion: swag.String("4.9"),
				URL:              swag.String("release_4.9_arm64"),
				Version:          swag.String("4.9-candidate_arm64"),
			},
		}
		Expect(validateNewHandler(releaseImages)).To(Succeed())
	})

	It("fails when missing CPUArchitecture in Release images", func() {
		releaseImages := models.ReleaseImages{
			&models.ReleaseImage{
				OpenshiftVersion: swag.String("4.9"),
				URL:              swag.String("release_4.9"),
				Version:          swag.String("4.9-candidate"),
			},
		}
		err := validateNewHandler(releaseImages)
		Expect(err).Should(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("cpu_architecture"))
	})

	It("fails when missing URL in Release images", func() {
		releaseImages := models.ReleaseImages{
			&models.ReleaseImage{
				CPUArchitecture:  swag.String(common.X86CPUArchitecture),
				OpenshiftVersion: swag.String("4.9"),
				Version:          swag.String("4.9-candidate"),
			},
		}
		err := validateNewHandler(releaseImages)
		Expect(err).Should(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("url"))
	})

	It("fails when missing Version in Release images", func() {
		releaseImages := models.ReleaseImages{
			&models.ReleaseImage{
				CPUArchitecture:  swag.String(common.X86CPUArchitecture),
				OpenshiftVersion: swag.String("4.9"),
				URL:              swag.String("release_4.9"),
			},
		}
		err := validateNewHandler(releaseImages)
		Expect(err).Should(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("version"))
	})

	It("fails when missing OpenshiftVersion in Release images", func() {
		releaseImages := models.ReleaseImages{
			&models.ReleaseImage{
				CPUArchitecture: swag.String(common.X86CPUArchitecture),
				URL:             swag.String("release_4.9"),
				Version:         swag.String("4.9-candidate"),
			},
		}
		err := validateNewHandler(releaseImages)
		Expect(err).Should(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("version"))
	})

	It("Normalizes CPU architecture", func() {
		releaseImages := models.ReleaseImages{
			&models.ReleaseImage{
				OpenshiftVersion: swag.String("4.14"),
				Version:          swag.String("4.14.1"),
				CPUArchitecture:  swag.String(common.X86CPUArchitecture),
				URL:              swag.String("release_4.14"),
			},
			&models.ReleaseImage{
				OpenshiftVersion: swag.String("4.14"),
				Version:          swag.String("4.14.1"),
				CPUArchitecture:  swag.String(common.AARCH64CPUArchitecture),
				URL:              swag.String("release_4.14"),
			},
		}

		_, err := NewHandler(common.GetTestLog(), nil, releaseImages, NewMustGatherVersionCache(), "", nil, nil, nil, false, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(*releaseImages[0].CPUArchitecture).To(Equal(common.X86CPUArchitecture))
		Expect(*releaseImages[1].CPUArchitecture).To(Equal(common.ARM64CPUArchitecture))
	})

	It("Validates CPU architecture", func() {
		releaseImages := models.ReleaseImages{
			&models.ReleaseImage{
				OpenshiftVersion: swag.String("4.14"),
				Version:          swag.String("4.14.1"),
				CPUArchitecture:  swag.String(common.AMD64CPUArchitecture),
				URL:              swag.String("release_4.14"),
			},
		}

		_, err := NewHandler(common.GetTestLog(), nil, releaseImages, NewMustGatherVersionCache(), "", nil, nil, nil, false, nil)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("getReleaseImageForCluster", func() {
	var (
		ctrl         *gomock.Controller
		mockHandler  *MockHandler
		ctx          = context.Background()
		releaseImage *models.ReleaseImage
		cluster      *common.Cluster
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockHandler = NewMockHandler(ctrl)
		releaseImage = common.TestDefaultConfig.ReleaseImage
		cluster = &common.Cluster{
			PullSecret: "fake-pull-secret",
			Cluster: models.Cluster{
				OpenshiftVersion: common.TestDefaultConfig.OpenShiftVersion,
				CPUArchitecture:  common.TestDefaultConfig.CPUArchitecture,
			},
		}
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	It("looks up by URL when OcpReleaseImage is set", func() {
		cluster.OcpReleaseImage = "registry.mirror.example.com/ocp/release:4.18"
		mockHandler.EXPECT().GetReleaseImageByURL(ctx, cluster.OcpReleaseImage, cluster.PullSecret).Return(releaseImage, nil).Times(1)

		got, err := getReleaseImageForCluster(ctx, mockHandler, cluster, common.ARM64CPUArchitecture)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(releaseImage))
	})

	It("looks up by version and architecture when OcpReleaseImage is empty", func() {
		mockHandler.EXPECT().GetReleaseImage(ctx, cluster.OpenshiftVersion, common.ARM64CPUArchitecture, cluster.PullSecret).Return(releaseImage, nil).Times(1)

		got, err := getReleaseImageForCluster(ctx, mockHandler, cluster, common.ARM64CPUArchitecture)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(releaseImage))
	})

	It("uses the cluster CPU architecture when none is provided", func() {
		mockHandler.EXPECT().GetReleaseImage(ctx, cluster.OpenshiftVersion, cluster.CPUArchitecture, cluster.PullSecret).Return(releaseImage, nil).Times(1)

		got, err := getReleaseImageForCluster(ctx, mockHandler, cluster, "")
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(releaseImage))
	})

	It("propagates lookup errors", func() {
		expected := errors.New("release image not found")
		mockHandler.EXPECT().GetReleaseImage(ctx, cluster.OpenshiftVersion, cluster.CPUArchitecture, cluster.PullSecret).Return(nil, expected).Times(1)

		got, err := getReleaseImageForCluster(ctx, mockHandler, cluster, "")
		Expect(err).To(MatchError(expected))
		Expect(got).To(BeNil())
	})
})
