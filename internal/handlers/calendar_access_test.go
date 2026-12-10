package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/repository"
	"github.com/meet-when/meet-when/internal/services"
)

const calendarAccessBannerMarker = `id="calendar-access-banner"`

// fixtureConnection returns the single calendar connection
// seedDashboardCalendarFixture created for host.
func fixtureConnection(t *testing.T, repos *repository.Repositories, host *services.HostWithTenant) *models.CalendarConnection {
	t.Helper()
	conns, err := repos.Calendar.GetByHostID(context.Background(), host.Host.ID)
	if err != nil || len(conns) != 1 {
		t.Fatalf("want one fixture connection, got %d (err %v)", len(conns), err)
	}
	return conns[0]
}

func setSyncStatus(t *testing.T, repos *repository.Repositories, connID string, status models.CalendarSyncStatus, msg string) {
	t.Helper()
	if err := repos.Calendar.UpdateSyncStatus(context.Background(), connID, status, msg, nil); err != nil {
		t.Fatalf("set sync status: %v", err)
	}
}

func TestParseGoogleCalendarState_ShouldRecogniseAllFormats(t *testing.T) {
	cases := map[string]googleCalendarState{
		"host-1":                    {HostID: "host-1"},
		"host-1:onboarding":         {HostID: "host-1", FromOnboarding: true},
		"host-1:reconnect:conn-9":   {HostID: "host-1", ReconnectConnectionID: "conn-9"},
		"host-1:reconnect:":         {HostID: "host-1:reconnect:"},
		"host-1:reconnect:a:b":      {HostID: "host-1:reconnect:a:b"},
		":onboarding":               {HostID: ":onboarding"},
		"host-1:reconnect:conn-9:x": {HostID: "host-1:reconnect:conn-9:x"},
	}
	for state, want := range cases {
		if got := parseGoogleCalendarState(state); got != want {
			t.Errorf("state %q: want %+v, got %+v", state, want, got)
		}
	}
}

func TestReconnectGoogle_ShouldRedirectOwnConnectionToGoogleWithReconnectState(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	host, _ := seedDashboardCalendarFixture(t, repos)
	conn := fixtureConnection(t, repos, host)
	setSyncStatus(t, repos, conn.ID, models.CalendarSyncStatusFailed, services.ScopeNotGrantedMessage)
	h := createTestHandlers(t, repos)

	w := httptest.NewRecorder()
	h.Dashboard.ReconnectGoogle(w, pathValueRequest(http.MethodGet, "/dashboard/calendars/"+conn.ID+"/reconnect", "id", conn.ID, "", host))

	loc := w.Header().Get("Location")
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "https://accounts.google.com/") {
		t.Fatalf("want 303 to Google, got %d %q", w.Code, loc)
	}
	if want := "state=" + host.Host.ID + ":reconnect:" + conn.ID; !strings.Contains(loc, want) {
		t.Errorf("want %q in auth URL, got %q", want, loc)
	}
}

func TestReconnectGoogle_ShouldRejectConnectionOfAnotherHost(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	owner, _ := seedDashboardCalendarFixture(t, repos)
	conn := fixtureConnection(t, repos, owner)
	setSyncStatus(t, repos, conn.ID, models.CalendarSyncStatusFailed, services.ScopeNotGrantedMessage)
	intruder, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)

	w := httptest.NewRecorder()
	h.Dashboard.ReconnectGoogle(w, pathValueRequest(http.MethodGet, "/dashboard/calendars/"+conn.ID+"/reconnect", "id", conn.ID, "", intruder))

	loc := w.Header().Get("Location")
	if strings.Contains(loc, "accounts.google.com") {
		t.Fatalf("must not start OAuth for another host's connection, got %q", loc)
	}
	if loc != "/dashboard/calendars?error=calendar_not_found" {
		t.Errorf("want redirect to calendars with calendar_not_found, got %d %q", w.Code, loc)
	}
}

func TestGoogleCallback_ReconnectForAnotherHostsConnectionShouldNotTouchIt(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	owner, _ := seedDashboardCalendarFixture(t, repos)
	conn := fixtureConnection(t, repos, owner)
	setSyncStatus(t, repos, conn.ID, models.CalendarSyncStatusFailed, services.ScopeNotGrantedMessage)
	intruder, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)

	// The ownership check runs before the code exchange, so no Google call.
	w := httptest.NewRecorder()
	h.Auth.GoogleCallback(w, googleCallbackRequest(intruder.Host.ID+":reconnect:"+conn.ID, loginCookie(t, repos, intruder)))

	if loc := w.Header().Get("Location"); loc != "/dashboard/calendars?error=calendar_not_found" {
		t.Errorf("want calendar_not_found redirect, got %d %q", w.Code, loc)
	}
	conns, _ := repos.Calendar.GetByHostID(context.Background(), intruder.Host.ID)
	if len(conns) != 1 {
		t.Errorf("want no connection created for the intruder, got %d", len(conns))
	}
}

func TestCalendarAccessBanner_ShouldRenderForAccessFailuresOnly(t *testing.T) {
	cases := []struct {
		name       string
		status     models.CalendarSyncStatus
		msg        string
		wantBanner bool
	}{
		{"scope failed", models.CalendarSyncStatusFailed, services.ScopeNotGrantedMessage, true},
		{"no calendars failed", models.CalendarSyncStatusFailed, services.NoCalendarsMessage, true},
		{"healthy", models.CalendarSyncStatusSynced, "", false},
		{"other failure", models.CalendarSyncStatusFailed, "Authentication failed. Please reconnect your calendar.", false},
	}
	pages := map[string]func(h *Handlers) http.HandlerFunc{
		"dashboard_home.html":      func(h *Handlers) http.HandlerFunc { return h.Dashboard.Home },
		"dashboard_calendars.html": func(h *Handlers) http.HandlerFunc { return h.Dashboard.Calendars },
	}
	for page, handler := range pages {
		for _, tc := range cases {
			_, repos, cleanup := setupTestDatabase(t)
			host, _ := seedDashboardCalendarFixture(t, repos)
			conn := fixtureConnection(t, repos, host)
			setSyncStatus(t, repos, conn.ID, tc.status, tc.msg)
			h := createTestHandlers(t, repos)
			loadTestPage(t, h, page)

			w := httptest.NewRecorder()
			handler(h)(w, requestWithHost(http.MethodGet, "/dashboard", "", host))
			cleanup()

			body := w.Body.String()
			if w.Code != http.StatusOK {
				t.Fatalf("%s/%s: want 200, got %d: %s", page, tc.name, w.Code, body)
			}
			hasBanner := strings.Contains(body, calendarAccessBannerMarker)
			if hasBanner != tc.wantBanner {
				t.Errorf("%s/%s: want banner=%v, got %v", page, tc.name, tc.wantBanner, hasBanner)
				continue
			}
			if !tc.wantBanner {
				continue
			}
			for _, want := range []string{
				`href="/dashboard/calendars/` + conn.ID + `/reconnect"`,
				"Reconnect Google Calendar",
			} {
				if !strings.Contains(body, want) {
					t.Errorf("%s/%s: banner should contain %q", page, tc.name, want)
				}
			}
		}
	}
}

func TestDashboardCalendars_ShouldShowReconnectedFlash(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	host, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)
	loadTestPage(t, h, "dashboard_calendars.html")

	w := httptest.NewRecorder()
	h.Dashboard.Calendars(w, requestWithHost(http.MethodGet, "/dashboard/calendars?success=calendar_reconnected", "", host))

	if !strings.Contains(w.Body.String(), `alert-success`) || !strings.Contains(w.Body.String(), "Google Calendar reconnected") {
		t.Errorf("want reconnected success flash, body:\n%s", w.Body.String())
	}
}

func TestReconnectGoogle_ConnectionNotAccessBlockedShouldRedirectWithError(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	host, _ := seedDashboardCalendarFixture(t, repos)
	conn := fixtureConnection(t, repos, host)
	setSyncStatus(t, repos, conn.ID, models.CalendarSyncStatusSynced, "")
	h := createTestHandlers(t, repos)

	w := httptest.NewRecorder()
	h.Dashboard.ReconnectGoogle(w, pathValueRequest(http.MethodGet, "/dashboard/calendars/"+conn.ID+"/reconnect", "id", conn.ID, "", host))

	loc := w.Header().Get("Location")
	if strings.Contains(loc, "accounts.google.com") {
		t.Fatalf("must not start OAuth for a healthy connection, got %q", loc)
	}
	if loc != "/dashboard/calendars?error=calendar_not_found" {
		t.Errorf("want redirect to calendars with calendar_not_found, got %d %q", w.Code, loc)
	}
}
