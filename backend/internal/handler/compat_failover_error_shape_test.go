package handler

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCompatFailoverErrorShape(t *testing.T) {
	tests := []struct {
		upstream       int
		wantType       string
		wantStatus     int
		wantNonDefault bool
	}{
		{http.StatusTooManyRequests, "rate_limit_error", http.StatusTooManyRequests, true},
		{529, "overloaded_error", http.StatusServiceUnavailable, true},
		{http.StatusServiceUnavailable, "overloaded_error", http.StatusServiceUnavailable, true},
		{http.StatusBadRequest, "invalid_request_error", http.StatusBadRequest, true},
		{http.StatusUnprocessableEntity, "invalid_request_error", http.StatusUnprocessableEntity, true},
		{http.StatusNotFound, "not_found_error", http.StatusNotFound, true},
		{http.StatusInternalServerError, "server_error", http.StatusInternalServerError, false},
		{http.StatusBadGateway, "server_error", http.StatusBadGateway, false},
	}
	for _, tt := range tests {
		errType, status, msg := compatFailoverErrorShape(tt.upstream)
		assert.Equal(t, tt.wantType, errType, "upstream=%d", tt.upstream)
		assert.Equal(t, tt.wantStatus, status, "upstream=%d", tt.upstream)
		assert.NotEmpty(t, msg)
	}
}
