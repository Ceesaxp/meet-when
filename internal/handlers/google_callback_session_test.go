package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/repository"
	"github.com/meet-when/meet-when/internal/services"
)

// fakeGoogleTransport stands in for http.DefaultTransport, which the
// CalendarService's HTTP client uses, so callback tests never reach the
// network. It records every request and answers the token exchange and the
// calendar list with canned replies.
type fakeGoogleTransport struct {
	mu    sync.Mutex
	paths []string
}

func (f *fakeGoogleTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.Host+r.URL.Path)
	f.mu.Unlock()

	status, body := http.StatusNotFound, `{}`
	switch {
	case r.URL.Host == "oauth2.googleapis.com" && r.URL.Path == "/token":
		status, body = http.StatusOK, `{"access_token":"new-at","refresh_token":"new-rt","expires_in":3600,"scope":"https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.readonly"}`
	case strings.HasSuffix(r.URL.Path, "/users/me/calendarList"):
		status, body = http.StatusOK, `{"items":[{"id":"alex@example.com","summary":"alex@example.com","primary":true,"accessRole":"owner"}]}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

func (f *fakeGoogleTransport) tokenHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.paths {
		if p == "oauth2.googleapis.com/token" {
			n++
		}
	}
	return n
}

// installFakeGoogle replaces http.DefaultTransport for the test.
func installFakeGoogle(t *testing.T) *fakeGoogleTransport {
	t.Helper()
	fake := &fakeGoogleTransport{}
	orig := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = orig })
	return fake
}

// loginCookie creates a live session for host and returns its cookie.
func loginCookie(t *testing.T, repos *repository.Repositories, host *services.HostWithTenant) *http.Cookie {
	t.Helper()
	token := uuid.New().String()
	err := repos.Session.Create(context.Background(), &models.Session{
		ID: uuid.New().String(), HostID: host.Host.ID, Token: token,
		ExpiresAt: models.NewSQLiteTime(time.Now().Add(time.Hour)),
		CreatedAt: models.Now(),
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return &http.Cookie{Name: "session", Value: token}
}

func googleCallbackRequest(state string, cookie *http.Cookie) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=c&state="+state, nil)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	return r
}

func connectionCount(t *testing.T, repos *repository.Repositories, hostID string) int {
	t.Helper()
	conns, err := repos.Calendar.GetByHostID(context.Background(), hostID)
	if err != nil {
		t.Fatalf("list connections: %v", err)
	}
	return len(conns)
}

func TestGoogleCallback_ConnectStateForAnotherHostShouldBeRejectedWithoutCodeExchange(t *testing.T) {
	for _, suffix := range []string{"", ":onboarding"} {
		_, repos, cleanup := setupTestDatabase(t)
		fake := installFakeGoogle(t)
		victim, _ := seedDashboardCalendarFixture(t, repos)
		attacker, _ := seedDashboardCalendarFixture(t, repos)
		h := createTestHandlers(t, repos)

		w := httptest.NewRecorder()
		h.Auth.GoogleCallback(w, googleCallbackRequest(victim.Host.ID+suffix, loginCookie(t, repos, attacker)))

		if loc := w.Header().Get("Location"); loc != "/dashboard/calendars?error=connection_failed" {
			t.Errorf("state suffix %q: want connection_failed redirect, got %d %q", suffix, w.Code, loc)
		}
		if n := connectionCount(t, repos, victim.Host.ID); n != 1 {
			t.Errorf("state suffix %q: want victim's connections untouched (1), got %d", suffix, n)
		}
		if n := connectionCount(t, repos, attacker.Host.ID); n != 1 {
			t.Errorf("state suffix %q: want attacker's connections untouched (1), got %d", suffix, n)
		}
		if n := fake.tokenHits(); n != 0 {
			t.Errorf("state suffix %q: Google token endpoint must not be hit, got %d hits", suffix, n)
		}
		cleanup()
	}
}

func TestGoogleCallback_ReconnectStateForAnotherHostShouldNotTouchTheConnection(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	fake := installFakeGoogle(t)
	victim, _ := seedDashboardCalendarFixture(t, repos)
	conn := fixtureConnection(t, repos, victim)
	setSyncStatus(t, repos, conn.ID, models.CalendarSyncStatusFailed, services.ScopeNotGrantedMessage)
	attacker, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)

	w := httptest.NewRecorder()
	h.Auth.GoogleCallback(w, googleCallbackRequest(victim.Host.ID+":reconnect:"+conn.ID, loginCookie(t, repos, attacker)))

	if loc := w.Header().Get("Location"); loc != "/dashboard/calendars?error=connection_failed" {
		t.Errorf("want connection_failed redirect, got %d %q", w.Code, loc)
	}
	got, _ := repos.Calendar.GetByID(context.Background(), conn.ID)
	if got.AccessToken != conn.AccessToken || got.RefreshToken != conn.RefreshToken {
		t.Errorf("want tokens unchanged, got access=%q refresh=%q", got.AccessToken, got.RefreshToken)
	}
	if got.SyncStatus != models.CalendarSyncStatusFailed || got.SyncError != services.ScopeNotGrantedMessage {
		t.Errorf("want sync status unchanged, got %s %q", got.SyncStatus, got.SyncError)
	}
	if n := fake.tokenHits(); n != 0 {
		t.Errorf("Google token endpoint must not be hit, got %d hits", n)
	}
}

func TestGoogleCallback_WithoutSessionShouldRedirectToLogin(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	fake := installFakeGoogle(t)
	host, _ := seedDashboardCalendarFixture(t, repos)
	conn := fixtureConnection(t, repos, host)
	h := createTestHandlers(t, repos)

	for _, state := range []string{host.Host.ID, host.Host.ID + ":onboarding", host.Host.ID + ":reconnect:" + conn.ID} {
		for name, cookie := range map[string]*http.Cookie{
			"no cookie":     nil,
			"invalid token": {Name: "session", Value: "not-a-session"},
		} {
			w := httptest.NewRecorder()
			h.Auth.GoogleCallback(w, googleCallbackRequest(state, cookie))

			if loc := w.Header().Get("Location"); loc != "/auth/login" {
				t.Errorf("state %q, %s: want redirect to /auth/login, got %d %q", state, name, w.Code, loc)
			}
		}
	}
	if n := connectionCount(t, repos, host.Host.ID); n != 1 {
		t.Errorf("want connections untouched (1), got %d", n)
	}
	if n := fake.tokenHits(); n != 0 {
		t.Errorf("Google token endpoint must not be hit, got %d hits", n)
	}
}

func TestGoogleCallback_WithMatchingSessionShouldConnect(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	fake := installFakeGoogle(t)
	host, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)

	w := httptest.NewRecorder()
	h.Auth.GoogleCallback(w, googleCallbackRequest(host.Host.ID, loginCookie(t, repos, host)))

	if loc := w.Header().Get("Location"); loc != "/dashboard/calendars?success=calendar_connected" {
		t.Errorf("want calendar_connected redirect, got %d %q", w.Code, loc)
	}
	if n := fake.tokenHits(); n != 1 {
		t.Errorf("want one code exchange, got %d", n)
	}
	if n := connectionCount(t, repos, host.Host.ID); n != 2 {
		t.Errorf("want a second connection for the host, got %d", n)
	}
}

func TestGoogleCallback_WithMatchingSessionShouldReconnectInPlace(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	fake := installFakeGoogle(t)
	host, _ := seedDashboardCalendarFixture(t, repos)
	conn := fixtureConnection(t, repos, host)
	setSyncStatus(t, repos, conn.ID, models.CalendarSyncStatusFailed, services.ScopeNotGrantedMessage)
	h := createTestHandlers(t, repos)

	w := httptest.NewRecorder()
	h.Auth.GoogleCallback(w, googleCallbackRequest(host.Host.ID+":reconnect:"+conn.ID, loginCookie(t, repos, host)))

	if loc := w.Header().Get("Location"); loc != "/dashboard/calendars?success=calendar_reconnected" {
		t.Errorf("want calendar_reconnected redirect, got %d %q", w.Code, loc)
	}
	if n := fake.tokenHits(); n != 1 {
		t.Errorf("want one code exchange, got %d", n)
	}
	got, _ := repos.Calendar.GetByID(context.Background(), conn.ID)
	if got.AccessToken != "new-at" || got.SyncStatus != models.CalendarSyncStatusSynced {
		t.Errorf("want connection repaired in place, got access=%q status=%s", got.AccessToken, got.SyncStatus)
	}
}
