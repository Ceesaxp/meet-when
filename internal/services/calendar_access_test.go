package services

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/config"
	"github.com/meet-when/meet-when/internal/models"
)

func TestCalendarAccessNotGrantedEmail_ShouldExplainRiskAndFix(t *testing.T) {
	cfg := &config.Config{}
	cfg.Server.BaseURL = "http://test"
	host := &models.Host{Name: "Alex Example"}

	subject, body := calendarAccessNotGrantedEmail(cfg, host, "alex@example.com")

	if want := "Action needed: let MeetWhen see your Google Calendar"; subject != want {
		t.Errorf("subject: want %q, got %q", want, subject)
	}
	for _, want := range []string{
		"Alex Example",
		"http://test/dashboard/calendars",
		`"Reconnect Google Calendar"`,
		"permission to add events but not to see your calendars",
		"clash",
		"Best regards,\nMeet When",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body should contain %q, got:\n%s", want, body)
		}
	}
	if strings.Contains(strings.ToLower(body), "expired") {
		t.Errorf("body must not say the connection expired, got:\n%s", body)
	}
}

func TestSync_TransientThresholdShouldSendSyncFailedEmail(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}, 1)

	for i := 0; i < 3; i++ {
		_ = h.cycle(t)
	}

	h.assertEmails(t, "transient threshold", 1)
	h.assertAllEmailsAre(t, emailSyncFailed)
}

const (
	scopeReadAndEvents = "https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.readonly"
	twoCalendarsList   = `{"items":[{"id":"alex@example.com","summary":"alex@example.com","primary":true,"accessRole":"owner"},{"id":"team@example.com","summary":"Team","accessRole":"owner"}]}`
)

func codeExchangeReply(scope string) tokenReply {
	return tokenReply{http.StatusOK, `{"access_token":"new-at","refresh_token":"new-rt","expires_in":3600,"scope":"` + scope + `"}`}
}

// reconnectFixture seeds a scope-failed Google connection with no calendars
// against a fake Google answering the code exchange with scope.
func reconnectFixture(t *testing.T, scope string) (*CalendarService, *fakeGoogle, *models.Host, *models.CalendarConnection) {
	t.Helper()
	fake := &fakeGoogle{
		tokenReplies:      []tokenReply{codeExchangeReply(scope)},
		calendarListReply: tokenReply{http.StatusOK, twoCalendarsList},
	}
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	host, conn := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "old-at", "")
	if err := repos.Calendar.UpdateSyncStatus(context.Background(), conn.ID, models.CalendarSyncStatusFailed, ScopeNotGrantedMessage, nil); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	return cal, fake, host, conn
}

func reloadConnection(t *testing.T, cal *CalendarService, id string) *models.CalendarConnection {
	t.Helper()
	conn, err := cal.repos.Calendar.GetByID(context.Background(), id)
	if err != nil || conn == nil {
		t.Fatalf("reload connection %s: %v", id, err)
	}
	return conn
}

func assertConnectionCount(t *testing.T, cal *CalendarService, hostID string, want int) {
	t.Helper()
	conns, err := cal.repos.Calendar.GetByHostID(context.Background(), hostID)
	if err != nil {
		t.Fatalf("list connections: %v", err)
	}
	if len(conns) != want {
		t.Errorf("want %d calendar_connections row(s) for host, got %d", want, len(conns))
	}
}

func TestReconnectGoogleCalendar_ShouldRepairExistingConnectionInPlace(t *testing.T) {
	cal, _, host, conn := reconnectFixture(t, scopeReadAndEvents)

	err := cal.ReconnectGoogleCalendar(context.Background(), host.ID, conn.ID, "code", "http://test/cb")

	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	got := reloadConnection(t, cal, conn.ID)
	if got.AccessToken != "new-at" || got.RefreshToken != "new-rt" {
		t.Errorf("want new tokens on the existing row, got access=%q refresh=%q", got.AccessToken, got.RefreshToken)
	}
	if got.TokenExpiry == nil || got.TokenExpiry.Before(time.Now().Add(30*time.Minute)) {
		t.Errorf("want token expiry about an hour ahead, got %v", got.TokenExpiry)
	}
	if got.SyncStatus != models.CalendarSyncStatusSynced || got.SyncError != "" {
		t.Errorf("want synced with no error, got %s %q", got.SyncStatus, got.SyncError)
	}
	// calendar_id is not checked: CalendarRepository.Update does not write
	// it, for ConnectGoogleCalendar either.
	if got.Name != "alex@example.com" {
		t.Errorf("want name from primary calendar, got %q", got.Name)
	}
	pcs, _ := cal.repos.ProviderCalendar.GetByConnectionID(context.Background(), conn.ID)
	if len(pcs) != 2 {
		t.Errorf("want 2 calendars re-listed into the connection, got %d", len(pcs))
	}
	assertConnectionCount(t, cal, host.ID, 1)
}

func TestReconnectGoogleCalendar_WithoutReadScopeShouldFailAndChangeNothing(t *testing.T) {
	cal, fake, host, conn := reconnectFixture(t, "https://www.googleapis.com/auth/calendar.events")

	err := cal.ReconnectGoogleCalendar(context.Background(), host.ID, conn.ID, "code", "http://test/cb")

	if !errors.Is(err, ErrCalendarScope) {
		t.Fatalf("want ErrCalendarScope, got %v", err)
	}
	got := reloadConnection(t, cal, conn.ID)
	if got.AccessToken != "old-at" || got.RefreshToken != "rt" {
		t.Errorf("want tokens unchanged, got access=%q refresh=%q", got.AccessToken, got.RefreshToken)
	}
	if got.SyncStatus != models.CalendarSyncStatusFailed || got.SyncError != ScopeNotGrantedMessage {
		t.Errorf("want status unchanged (failed, scope message), got %s %q", got.SyncStatus, got.SyncError)
	}
	if n := fake.calendarListHits.Load(); n != 0 {
		t.Errorf("want no calendar re-list, got %d", n)
	}
	assertConnectionCount(t, cal, host.ID, 1)
}

func TestReconnectGoogleCalendar_AnotherHostsConnectionShouldBeNotFound(t *testing.T) {
	cal, fake, _, conn := reconnectFixture(t, scopeReadAndEvents)
	other, otherConn := seedHostAndConnection(t, cal.repos, models.CalendarProviderGoogle, "other-at", "")

	err := cal.ReconnectGoogleCalendar(context.Background(), other.ID, conn.ID, "code", "http://test/cb")

	if !errors.Is(err, ErrCalendarNotFound) {
		t.Fatalf("want ErrCalendarNotFound, got %v", err)
	}
	if got := reloadConnection(t, cal, conn.ID); got.AccessToken != "old-at" {
		t.Errorf("want victim connection tokens unchanged, got %q", got.AccessToken)
	}
	if got := reloadConnection(t, cal, otherConn.ID); got.AccessToken != "other-at" {
		t.Errorf("want other host's own connection unchanged, got %q", got.AccessToken)
	}
	if n := fake.tokenHits.Load(); n != 0 {
		t.Errorf("want the code not exchanged for a foreign connection, got %d token request(s)", n)
	}
}

func TestReconnectGoogleCalendar_NonGoogleConnectionShouldBeNotFound(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{codeExchangeReply(scopeReadAndEvents)}}
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	host, conn := seedHostAndConnection(t, repos, models.CalendarProviderCalDAV, "", "https://dav.example.com/")

	err := cal.ReconnectGoogleCalendar(context.Background(), host.ID, conn.ID, "code", "http://test/cb")

	if !errors.Is(err, ErrCalendarNotFound) {
		t.Fatalf("want ErrCalendarNotFound, got %v", err)
	}
}

func TestReconnectGoogleCalendar_NoCalendarsShouldLeaveConnectionFailed(t *testing.T) {
	cal, fake, host, conn := reconnectFixture(t, scopeReadAndEvents)
	fake.calendarListReply = tokenReply{http.StatusOK, `{"items":[]}`}

	err := cal.ReconnectGoogleCalendar(context.Background(), host.ID, conn.ID, "code", "http://test/cb")

	if !errors.Is(err, ErrCalendarNoCalendars) {
		t.Fatalf("want ErrCalendarNoCalendars, got %v", err)
	}
	if got := reloadConnection(t, cal, conn.ID); got.SyncStatus != models.CalendarSyncStatusFailed {
		t.Errorf("want connection still failed, got %s", got.SyncStatus)
	}
	assertConnectionCount(t, cal, host.ID, 1)
}

func TestCalendarAccessNotGranted_ShouldMatchOnlyFailedGoogleAccessErrors(t *testing.T) {
	conn := func(p models.CalendarProvider, s models.CalendarSyncStatus, msg string) *models.CalendarConnection {
		return &models.CalendarConnection{Provider: p, SyncStatus: s, SyncError: msg}
	}
	google, caldav := models.CalendarProviderGoogle, models.CalendarProviderCalDAV
	failed, synced := models.CalendarSyncStatusFailed, models.CalendarSyncStatusSynced
	cases := map[string]struct {
		conn *models.CalendarConnection
		want bool
	}{
		"google scope failed":        {conn(google, failed, ScopeNotGrantedMessage), true},
		"google no calendars failed": {conn(google, failed, NoCalendarsMessage), true},
		"google other failure":       {conn(google, failed, "Authentication failed. Please reconnect your calendar."), false},
		"google synced":              {conn(google, synced, ""), false},
		"caldav no calendars failed": {conn(caldav, failed, NoCalendarsMessage), false},
		"nil":                        {nil, false},
	}
	for name, tc := range cases {
		if got := CalendarAccessNotGranted(tc.conn); got != tc.want {
			t.Errorf("%s: want %v, got %v", name, tc.want, got)
		}
	}
}

func TestNotifySyncFailure_NonGoogleNoCalendarsShouldSendSyncFailedEmail(t *testing.T) {
	_, repos, cal := setupServiceTestDB(t)
	_, conn := seedHostAndConnection(t, repos, models.CalendarProviderCalDAV, "", "https://dav.example.com/")
	notifier := &recordingSyncNotifier{}
	svc := NewCalendarSyncService(cal, nil, repos)
	svc.email = notifier

	svc.notifySyncFailure(context.Background(), conn, ErrCalendarNoCalendars)

	emails := notifier.emails()
	if want := "No calendars found for this account. Please check the account and reconnect it."; len(emails) != 1 || emails[0].kind != emailSyncFailed || emails[0].errMsg != want {
		t.Errorf("want one sync-failed email with the provider-neutral no-calendars message, got %+v", emails)
	}
}

func TestSyncAll_ShouldClearScopeBlockWhenConnectionNoLongerFailed(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: calendarListScopeInsufficient}
	h := newSyncHarness(t, fake, 2)
	clock := &fakeClock{t: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	h.svc.now = clock.now

	h.svc.syncAllCalendars()
	h.assertConnectionFailedWith(t, "Calendar access not granted")

	// The host reconnects: the row is repaired and no longer failed.
	if err := h.repos.Calendar.UpdateSyncStatus(context.Background(), h.connID, models.CalendarSyncStatusSynced, "", nil); err != nil {
		t.Fatal(err)
	}
	fake.calendarListReply = tokenReply{http.StatusOK, twoCalendarsList}

	// Well inside the 24h backoff, the next cycle re-lists and syncs.
	clock.advance(15 * time.Minute)
	h.svc.syncAllCalendars()

	h.assertCalendarListHits(t, "cycle after reconnect", 2)
	if got := fake.freeBusyHits.Load(); got == 0 {
		t.Errorf("cycle after reconnect: want syncCalendar to run (freeBusy hit), got none")
	}
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusSynced {
		t.Errorf("cycle after reconnect: want synced, got %s", got)
	}
	h.assertEmails(t, "cycle after reconnect", 1)
}

func TestReconnectGoogleCalendar_ConnectionNotAccessBlockedShouldBeRejectedWithoutTokenExchange(t *testing.T) {
	cases := map[string]struct {
		status models.CalendarSyncStatus
		msg    string
	}{
		"synced":                 {models.CalendarSyncStatusSynced, ""},
		"failed for an outage":   {models.CalendarSyncStatusFailed, transientOutageMessage(models.CalendarProviderGoogle)},
		"failed with auth":       {models.CalendarSyncStatusFailed, "Authentication failed. Please reconnect your calendar."},
		"never synced (unknown)": {models.CalendarSyncStatusUnknown, ""},
	}
	for name, tc := range cases {
		cal, fake, host, conn := reconnectFixture(t, scopeReadAndEvents)
		if _, err := cal.repos.ProviderCalendar.UpsertFromProvider(context.Background(), conn.ID, "keep@example.com", "Keep", "", true, true); err != nil {
			t.Fatalf("%s: seed provider calendar: %v", name, err)
		}
		if err := cal.repos.Calendar.UpdateSyncStatus(context.Background(), conn.ID, tc.status, tc.msg, nil); err != nil {
			t.Fatalf("%s: set status: %v", name, err)
		}

		err := cal.ReconnectGoogleCalendar(context.Background(), host.ID, conn.ID, "code", "http://test/cb")

		if !errors.Is(err, ErrCalendarNotFound) {
			t.Errorf("%s: want ErrCalendarNotFound, got %v", name, err)
		}
		if n := fake.tokenHits.Load(); n != 0 {
			t.Errorf("%s: want the code not exchanged, got %d token request(s)", name, n)
		}
		got := reloadConnection(t, cal, conn.ID)
		if got.AccessToken != "old-at" || got.RefreshToken != "rt" {
			t.Errorf("%s: want tokens unchanged, got access=%q refresh=%q", name, got.AccessToken, got.RefreshToken)
		}
		if got.SyncStatus != tc.status || got.SyncError != tc.msg {
			t.Errorf("%s: want status unchanged (%s %q), got %s %q", name, tc.status, tc.msg, got.SyncStatus, got.SyncError)
		}
		pcs, _ := cal.repos.ProviderCalendar.GetByConnectionID(context.Background(), conn.ID)
		if len(pcs) != 1 || pcs[0].ProviderCalendarID != "keep@example.com" {
			t.Errorf("%s: want provider calendars untouched, got %d", name, len(pcs))
		}
	}
}
