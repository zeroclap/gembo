package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

func TestHandlerWithoutJWTSecretAcceptsNoToken(t *testing.T) {
	h := NewHandler(base.NewRegistry(), nil)

	req := httptest.NewRequest(http.MethodGet, "/v1/exchanges", nil)
	req.Header.Set("Authorization", "Bearer "+tokenSignedWith(""))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("token signed with an empty key: status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}
