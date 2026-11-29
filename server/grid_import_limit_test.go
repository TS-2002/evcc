package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/evcc-io/evcc/core/site"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gridImportSite records the grid import limit, rejecting what the site rejects
type gridImportSite struct {
	site.API
	power      float64
	validUntil time.Time
}

func (s *gridImportSite) SetGridImportLimit(power float64, validUntil time.Time) error {
	if power > 0 && !validUntil.After(time.Now()) {
		return errors.New("in the past")
	}
	s.power, s.validUntil = power, validUntil
	return nil
}

func (s *gridImportSite) GetGridImportLimit() (float64, time.Time) {
	return s.power, s.validUntil
}

func TestGridImportLimitHandler(t *testing.T) {
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)

	for _, tc := range []struct {
		name, method, value, until string
		status                     int
		power                      float64
	}{
		{"set", http.MethodPost, "5000", until.Format(time.RFC3339), http.StatusOK, 5000},
		{"until required", http.MethodPost, "5000", "", http.StatusBadRequest, 0},
		{"until not RFC 3339", http.MethodPost, "5000", "tomorrow", http.StatusBadRequest, 0},
		{"past until rejected", http.MethodPost, "5000", time.Now().Add(-time.Hour).Format(time.RFC3339), http.StatusBadRequest, 0},
		{"0 clears", http.MethodPost, "0", "", http.StatusOK, 0},
		{"delete clears", http.MethodDelete, "", "", http.StatusOK, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &gridImportSite{power: 1}
			if tc.status == http.StatusBadRequest {
				s.power = 0
			}

			target := "/gridimportlimit"
			if tc.until != "" {
				target += "?until=" + url.QueryEscape(tc.until)
			}

			req := mux.SetURLVars(httptest.NewRequest(tc.method, target, nil), map[string]string{"value": tc.value})
			w := httptest.NewRecorder()
			gridImportLimitHandler(s)(w, req)

			assert.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.power, s.power)
		})
	}
}

func TestGridImportLimitSetter(t *testing.T) {
	s := &gridImportSite{}
	set := gridImportLimitSetter(s.SetGridImportLimit)

	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, set(`{"power": 5000, "validUntil": "`+until.Format(time.RFC3339)+`"}`))
	assert.Equal(t, 5000.0, s.power)
	assert.True(t, until.Equal(s.validUntil))

	require.Error(t, set(`{"power": 5000}`), "end required")
	require.Error(t, set(`5000`), "a bare number has no end")

	for _, payload := range []string{"", "0", "null", "-"} {
		s.power = 1
		require.NoError(t, set(payload))
		assert.Zero(t, s.power, payload)
	}
}
