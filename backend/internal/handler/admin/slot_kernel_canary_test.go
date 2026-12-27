//go:build unit

package admin

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// G11: POST /slot-kernel/canary accepts both candidate shapes — the existing
// mimic system-prompt blocks array and a CRAG persona object (persona_preset /
// custom_blocks / caller_system_policy) — and rejects malformed ones.
func TestSlotKernelHandler_UpdateCanaryAcceptsCRAGPersonaCandidate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r, _, h := newSlotKernelAdminTestRouter(t, newSlotKernelAdminTestRepo())
	g := r.Group("/api/v1/admin/slot-kernel")
	g.GET("/canary", h.Canary)
	g.POST("/canary", h.UpdateCanary)

	// CRAG persona object accepted, snapshot exposes CRAG view.
	crag := `{"persona_preset":"custom","custom_blocks":[{"text":"G11_ADMIN_CANARY"}],"caller_system_policy":"preserve"}`
	w := slotKernelAdminDoJSON(t, r, http.MethodPost, "/api/v1/admin/slot-kernel/canary", map[string]any{"candidate": crag, "percent": 25})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var envelope struct {
		Data struct {
			Snapshot struct {
				Active                  bool   `json:"active"`
				Percent                 int    `json:"percent"`
				CandidateKind           string `json:"candidate_kind"`
				CragCandidateConfigured bool   `json:"crag_candidate_configured"`
			} `json:"snapshot"`
			Config struct {
				Candidate string `json:"candidate"`
				Percent   int    `json:"percent"`
			} `json:"config"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope))
	resp := envelope.Data
	require.True(t, resp.Snapshot.Active)
	require.Equal(t, 25, resp.Snapshot.Percent)
	require.Equal(t, "crag-persona", resp.Snapshot.CandidateKind)
	require.True(t, resp.Snapshot.CragCandidateConfigured)
	require.Equal(t, crag, resp.Config.Candidate)

	// The existing mimic blocks array keeps working.
	w = slotKernelAdminDoJSON(t, r, http.MethodPost, "/api/v1/admin/slot-kernel/canary", map[string]any{"candidate": `[{"type":"text","text":"mimic"}]`, "percent": 10})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// Invalid CRAG persona object rejected (unknown key / bad preset / empty).
	for _, bad := range []string{
		`{"persona_preset":"bogus"}`,
		`{"persona_preset":"official_full","oops":true}`,
		`{}`,
		`{"persona_preset":"custom"}`,
	} {
		w = slotKernelAdminDoJSON(t, r, http.MethodPost, "/api/v1/admin/slot-kernel/canary", map[string]any{"candidate": bad, "percent": 10})
		require.Equal(t, http.StatusBadRequest, w.Code, "candidate %s must be rejected: %s", bad, w.Body.String())
	}
}
