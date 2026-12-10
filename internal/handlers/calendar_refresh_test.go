package handlers

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/services"
)

const refreshUnavailableNoticeHTML = "Couldn&#39;t reach your calendar provider just now"

func TestRefreshRedirect_ShouldMapErrorToMessageCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"success", nil, "/dashboard/calendars?success=sync_complete"},
		{"scope", fmt.Errorf("%w: 403", services.ErrCalendarScope), "/dashboard/calendars?error=calendar_scope_missing"},
		{"transient", fmt.Errorf("%w: 503", services.ErrCalendarTransient), "/dashboard/calendars?error=sync_unavailable"},
		{"other", errors.New("boom"), "/dashboard/calendars?error=sync_failed"},
	}
	for _, tc := range cases {
		if got := refreshRedirect(tc.err); got != tc.want {
			t.Errorf("%s: want %s, got %s", tc.name, tc.want, got)
		}
	}
}

// loadTestPartial parses a partial with every partial it may include into
// the handler's cache.
func loadTestPartial(t *testing.T, h *Handlers, name string) {
	t.Helper()
	partials, _ := filepath.Glob("../../templates/partials/*.html")
	tmpl, err := template.New(name).Funcs(templateFuncs()).ParseFiles(partials...)
	if err != nil {
		t.Fatalf("parse partials: %v", err)
	}
	if h.templates == nil {
		h.templates = map[string]*template.Template{}
	}
	h.templates[name] = tmpl
}

func TestRefreshCalendarSync_HTMXTransientShouldShowNoticeAndKeepStatus(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	host, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)
	loadTestPartial(t, h, "calendar_card_partial.html")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	ctx := context.Background()
	conn := &models.CalendarConnection{
		ID: uuid.New().String(), HostID: host.Host.ID, Provider: models.CalendarProviderICloud,
		Name: "iCloud", CalDAVURL: srv.URL + "/dav/", CalDAVUsername: "u", CalDAVPassword: "p",
		SyncStatus: models.CalendarSyncStatusSynced,
		CreatedAt:  models.Now(), UpdatedAt: models.Now(),
	}
	if err := repos.Calendar.Create(ctx, conn); err != nil {
		t.Fatalf("conn: %v", err)
	}

	req := pathValueRequest(http.MethodPost, "/dashboard/calendars/"+conn.ID+"/refresh", "id", conn.ID, "", host)
	req.Header.Set("HX-Request", "true")
	w := httptest.NewRecorder()
	h.Dashboard.RefreshCalendarSync(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), refreshUnavailableNoticeHTML) {
		t.Errorf("want temporary-unavailability notice on the card, body:\n%s", w.Body.String())
	}
	got, _ := repos.Calendar.GetByID(ctx, conn.ID)
	if got.SyncStatus != models.CalendarSyncStatusSynced {
		t.Errorf("want status left synced, got %s %q", got.SyncStatus, got.SyncError)
	}
}

func TestRefreshCalendarSync_HTMXShouldNotRenderAnotherHostsConnection(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	host, _ := seedDashboardCalendarFixture(t, repos)
	other, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)
	loadTestPartial(t, h, "calendar_card_partial.html")

	ctx := context.Background()
	foreign := &models.CalendarConnection{
		ID: uuid.New().String(), HostID: other.Host.ID, Provider: models.CalendarProviderGoogle,
		Name: "victim-secret@example.com", SyncStatus: models.CalendarSyncStatusSynced,
		CreatedAt: models.Now(), UpdatedAt: models.Now(),
	}
	if err := repos.Calendar.Create(ctx, foreign); err != nil {
		t.Fatalf("conn: %v", err)
	}

	req := pathValueRequest(http.MethodPost, "/dashboard/calendars/"+foreign.ID+"/refresh", "id", foreign.ID, "", host)
	req.Header.Set("HX-Request", "true")
	w := httptest.NewRecorder()
	h.Dashboard.RefreshCalendarSync(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("want 404 for another host's connection, got %d", w.Code)
	}
	if strings.Contains(w.Body.String(), foreign.Name) {
		t.Errorf("response leaked another host's connection name:\n%s", w.Body.String())
	}
}
