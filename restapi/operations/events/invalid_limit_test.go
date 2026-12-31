package events

import (
	"net/http"
	"net/http/httptest"

	"github.com/go-openapi/errors"
	"github.com/go-openapi/strfmt"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
)

// Covers api_tests/test_events_pagination.py::TestEventsPagination::test_events_invalid_limit.
// A limit query value that is not an int64 is rejected. The API test expects HTTP 400
// and is skipped for MGMT-14952. The service writes HTTP 422 for this validation error.
// Preparing a cluster stays in the API test.
var _ = Describe("test_events_invalid_limit", func() {
	It("rejects a limit that is not an int64", func() {
		params := NewV2ListEventsParams()
		err := params.bindLimit([]string{"invalid"}, true, strfmt.Default)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("int64"))
		Expect(err.Error()).To(ContainSubstring("invalid"))
		Expect(params.Limit).To(BeNil())

		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v2/events?limit=invalid", nil)
		errors.ServeError(recorder, request, err)
		Expect(recorder.Code).To(Equal(http.StatusUnprocessableEntity))
	})
})
