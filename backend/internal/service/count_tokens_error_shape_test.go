package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCountTokensErrorShape(t *testing.T) {
	tests := []struct {
		upstream   int
		wantStatus int
		wantType   string
	}{
		{http.StatusBadRequest, http.StatusBadRequest, "invalid_request_error"},
		{http.StatusUnprocessableEntity, http.StatusUnprocessableEntity, "invalid_request_error"},
		{http.StatusNotFound, http.StatusNotFound, "not_found_error"},
		{http.StatusTooManyRequests, http.StatusTooManyRequests, "rate_limit_error"},
		{529, http.StatusServiceUnavailable, "overloaded_error"},
		{http.StatusServiceUnavailable, http.StatusServiceUnavailable, "overloaded_error"},
		{http.StatusBadGateway, http.StatusServiceUnavailable, "overloaded_error"},
		{http.StatusInternalServerError, http.StatusServiceUnavailable, "overloaded_error"},
		{http.StatusForbidden, http.StatusBadGateway, "upstream_error"},
	}
	for _, tt := range tests {
		status, errType, msg := countTokensErrorShape(tt.upstream)
		assert.Equal(t, tt.wantStatus, status, "upstream=%d", tt.upstream)
		assert.Equal(t, tt.wantType, errType, "upstream=%d", tt.upstream)
		assert.NotEmpty(t, msg, "upstream=%d", tt.upstream)
	}
}
