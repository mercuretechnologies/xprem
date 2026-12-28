package test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequestBodiesAreBounded(t *testing.T) {
	teardown := setup(t)
	defer teardown()
	mockExpoForRequestUploadUrlTest("staging")

	const (
		api     = "/api/apps/test-app-id/channels"
		publish = "/test-app-id/requestUploadUrl/DO_NOT_USE?runtimeVersion=1&platform=ios"
	)
	for _, tc := range []struct {
		path, token string
		size        int
		answer      string
	}{
		{api, login().Token, 1 << 19, "Channel name is empty"},
		{api, login().Token, 1 << 20, "invalid request body"},
		{publish, "expo_test_token", 15 << 20, "No file names provided"},
		{publish, "expo_test_token", 16 << 20, "Invalid JSON body"},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(strings.Repeat(" ", tc.size)+"{}"))
		r.Header.Set("Authorization", "Bearer "+tc.token)
		serveThroughRouter(w, r)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), tc.answer, "%s, %d bytes", tc.path, tc.size)
	}
}
