package handlers

import (
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meet-when/meet-when/internal/services"
)

const scopeMissingMessage = "Google didn&#39;t give MeetWhen permission to see your calendars."

// loadTestPage parses one page template with the layouts and partials into
// the handler's cache, mirroring loadTemplates for tests run from this dir.
func loadTestPage(t *testing.T, h *Handlers, page string) {
	t.Helper()
	layouts, _ := filepath.Glob("../../templates/layouts/*.html")
	partials, _ := filepath.Glob("../../templates/partials/*.html")
	files := append([]string{filepath.Join("../../templates/pages", page)}, append(layouts, partials...)...)
	tmpl, err := template.New(page).Funcs(templateFuncs()).ParseFiles(files...)
	if err != nil {
		t.Fatalf("parse %s: %v", page, err)
	}
	if h.templates == nil {
		h.templates = map[string]*template.Template{}
	}
	h.templates[page] = tmpl
}

func TestGoogleConnectErrorRedirect_ShouldUseScopeCodeForScopeError(t *testing.T) {
	scopeErr := fmt.Errorf("%w: granted scopes %q", services.ErrCalendarScope, "calendar.events")
	cases := []struct {
		err            error
		fromOnboarding bool
		want           string
	}{
		{scopeErr, true, "/onboarding/step/2?error=calendar_scope_missing"},
		{scopeErr, false, "/dashboard/calendars?error=calendar_scope_missing"},
		{errors.New("boom"), true, "/onboarding/step/2?error=connection_failed"},
		{errors.New("boom"), false, "/dashboard/calendars?error=connection_failed"},
	}
	for _, tc := range cases {
		if got := googleConnectErrorRedirect(tc.err, tc.fromOnboarding); got != tc.want {
			t.Errorf("err=%v onboarding=%v: want %s, got %s", tc.err, tc.fromOnboarding, tc.want, got)
		}
	}
}

func TestOnboardingStep2_ShouldShowScopeMissingMessage(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	host, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)
	loadTestPage(t, h, "onboarding.html")

	req := pathValueRequest(http.MethodGet, "/onboarding/step/2?error=calendar_scope_missing", "step", "2", "", host)
	w := httptest.NewRecorder()
	h.Onboarding.Step(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), scopeMissingMessage) {
		t.Errorf("want scope-missing message on onboarding step 2, body:\n%s", w.Body.String())
	}
}

func TestDashboardCalendars_ShouldShowScopeMissingMessage(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	host, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)
	loadTestPage(t, h, "dashboard_calendars.html")

	req := requestWithHost(http.MethodGet, "/dashboard/calendars?error=calendar_scope_missing", "", host)
	w := httptest.NewRecorder()
	h.Dashboard.Calendars(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), scopeMissingMessage) {
		t.Errorf("want scope-missing message on calendars page, body:\n%s", w.Body.String())
	}
}

func TestDashboardCalendars_ShouldShowNoFlashWithoutErrorCode(t *testing.T) {
	_, repos, cleanup := setupTestDatabase(t)
	defer cleanup()
	host, _ := seedDashboardCalendarFixture(t, repos)
	h := createTestHandlers(t, repos)
	loadTestPage(t, h, "dashboard_calendars.html")

	w := httptest.NewRecorder()
	h.Dashboard.Calendars(w, requestWithHost(http.MethodGet, "/dashboard/calendars", "", host))

	if strings.Contains(w.Body.String(), scopeMissingMessage) {
		t.Errorf("scope-missing message shown without error code")
	}
}
