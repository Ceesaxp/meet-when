package services

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/repository"
)

// newGoogleFakeCalendarService returns a CalendarService whose Google token
// endpoint and Calendar API base point at an httptest.Server running handler.
// The token endpoint is served at /token and the API base at /calendar/v3.
func newGoogleFakeCalendarService(t *testing.T, handler http.Handler) (*repository.Repositories, *CalendarService) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	_, repos, cal := setupServiceTestDB(t)
	cal.httpClient = srv.Client()
	cal.googleTokenURL = srv.URL + "/token"
	cal.googleAPIBase = srv.URL + "/calendar/v3"
	cal.tokenRetryBackoff = []time.Duration{0, 0}
	return repos, cal
}
