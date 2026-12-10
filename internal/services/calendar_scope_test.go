package services

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/models"
)

// googleScopeInsufficientBody is the 403 Google returns when the access token
// lacks the calendar read scope.
const googleScopeInsufficientBody = `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"message":"Insufficient Permission","domain":"global","reason":"insufficientPermissions"}],"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`

var calendarListScopeInsufficient = tokenReply{http.StatusForbidden, googleScopeInsufficientBody}

func TestListGoogleCalendars_ShouldReturnScopeErrorOnInsufficientScope(t *testing.T) {
	for _, body := range []string{
		googleScopeInsufficientBody,
		`{"error":{"details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
		`{"error":{"errors":[{"reason":"insufficientPermissions"}]}}`,
	} {
		repos, cal := newGoogleFakeCalendarService(t, googleAPIReplying(http.StatusForbidden, body))
		_, conn := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "tok", "")

		_, err := cal.listGoogleCalendars(context.Background(), conn)

		if !errors.Is(err, ErrCalendarScope) {
			t.Errorf("body %s: want ErrCalendarScope, got %v", body, err)
			continue
		}
		if !strings.Contains(err.Error(), "403") {
			t.Errorf("want status detail kept in error, got %q", err.Error())
		}
	}
}

func TestListGoogleCalendars_OtherForbiddenShouldNotBeScopeError(t *testing.T) {
	body := `{"error":{"errors":[{"reason":"forbidden"}]}}`
	repos, cal := newGoogleFakeCalendarService(t, googleAPIReplying(http.StatusForbidden, body))
	_, conn := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "tok", "")

	_, err := cal.listGoogleCalendars(context.Background(), conn)

	if err == nil || errors.Is(err, ErrCalendarScope) {
		t.Fatalf("want plain non-scope error, got %v", err)
	}
	if !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("want body kept in error, got %q", err.Error())
	}
}

func TestRefreshCalendarSync_ZeroCalendarsShouldMarkFailedNotSynced(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenOK}}, 0)
	conn := h.connection(t)

	err := h.svc.calendar.RefreshCalendarSync(context.Background(), conn.HostID, conn.ID)

	if !errors.Is(err, ErrCalendarNoCalendars) {
		t.Fatalf("want ErrCalendarNoCalendars, got %v", err)
	}
	got := h.connection(t)
	if got.SyncStatus != models.CalendarSyncStatusFailed {
		t.Errorf("want connection failed, got %s", got.SyncStatus)
	}
	if want := "No calendars found. Please reconnect and allow MeetWhen to see your calendars."; got.SyncError != want {
		t.Errorf("sync error: want %q, got %q", want, got.SyncError)
	}
}

// fakeClock is an injectable clock for CalendarSyncService.now.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func (h *syncHarness) assertConnectionFailedWith(t *testing.T, msgPart string) {
	t.Helper()
	conn := h.connection(t)
	if conn.SyncStatus != models.CalendarSyncStatusFailed || !strings.Contains(conn.SyncError, msgPart) {
		t.Errorf("want connection failed with %q, got %s %q", msgPart, conn.SyncStatus, conn.SyncError)
	}
}

func (h *syncHarness) assertEmails(t *testing.T, phase string, want int) {
	t.Helper()
	if got := h.notifier.emails(); len(got) != want {
		t.Errorf("%s: want %d email(s) in total, got %d: %+v", phase, want, len(got), got)
	}
}

func (h *syncHarness) assertAllEmailsAre(t *testing.T, kind string) {
	t.Helper()
	for _, e := range h.notifier.emails() {
		if e.kind != kind {
			t.Errorf("want only %s emails, got %+v", kind, e)
		}
	}
}

func (h *syncHarness) assertCalendarListHits(t *testing.T, phase string, want int32) {
	t.Helper()
	if got := h.fake.calendarListHits.Load(); got != want {
		t.Errorf("%s: want %d calendarList request(s) in total, got %d", phase, want, got)
	}
}

func TestSyncAll_ScopeInsufficientConnectionShouldEmailExactlyOnceAcrossCyclesAndRestart(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: calendarListScopeInsufficient}
	h := newSyncHarness(t, fake, 0)
	clock := &fakeClock{t: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	h.svc.now = clock.now
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// First cycle: re-list returns 403 scope.
	h.svc.syncAllCalendars()
	h.assertCalendarListHits(t, "first cycle", 1)
	h.assertConnectionFailedWith(t, "Calendar access not granted")
	h.assertEmails(t, "first cycle", 1)
	h.assertAllEmailsAre(t, emailAccessNotGranted)
	if !strings.Contains(logs.String(), "Sync complete: 0 succeeded, 1 failed, 0 transient") {
		t.Errorf("want scope failure counted as failed in summary, got log:\n%s", logs.String())
	}

	// Following cycles within the backoff: no re-list and no sync, so the
	// scope failure message stays.
	for i := 0; i < 4; i++ {
		clock.advance(15 * time.Minute)
		h.svc.syncAllCalendars()
	}
	h.assertCalendarListHits(t, "cycles within backoff", 1)
	h.assertConnectionFailedWith(t, "Calendar access not granted")
	h.assertEmails(t, "cycles within backoff", 1)

	// Just before the 24h backoff ends: still no re-list.
	clock.advance(22*time.Hour + 45*time.Minute) // 23h45m since the 403
	h.svc.syncAllCalendars()
	h.assertCalendarListHits(t, "15 minutes before backoff ends", 1)

	// Backoff expires: re-list is retried and 403s again.
	clock.advance(15 * time.Minute)
	h.svc.syncAllCalendars()
	h.assertCalendarListHits(t, "after backoff", 2)
	h.assertConnectionFailedWith(t, "Calendar access not granted")
	h.assertEmails(t, "after backoff", 1)

	// Restart: a fresh service has no in-memory backoff and re-lists at once.
	restarted := NewCalendarSyncService(h.svc.calendar, nil, h.repos)
	restarted.email = h.notifier
	restarted.syncAllCalendars()
	h.assertCalendarListHits(t, "after restart", 3)
	h.assertEmails(t, "after restart", 1)
	h.assertAllEmailsAre(t, emailAccessNotGranted)
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusFailed {
		t.Errorf("after restart: want connection failed, got %s", got)
	}
}

func TestSyncAll_ScopeInsufficientWithExistingCalendarsShouldMarkFailedAndEmailOnce(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: calendarListScopeInsufficient}
	h := newSyncHarness(t, fake, 2)

	h.svc.syncAllCalendars()

	h.assertConnectionFailedWith(t, "Calendar access not granted")
	h.assertEmails(t, "scope 403 cycle", 1)
	h.assertAllEmailsAre(t, emailAccessNotGranted)
	if got := fake.freeBusyHits.Load(); got != 0 {
		t.Errorf("want syncCalendar skipped on scope failure (no freeBusy), got %d hits", got)
	}
}

func TestNotifySyncFailure_ShouldChooseEmailByErrorType(t *testing.T) {
	cases := map[error]string{
		ErrCalendarScope:       emailAccessNotGranted,
		ErrCalendarNoCalendars: emailAccessNotGranted,
		ErrCalendarAuth:        emailSyncFailed,
	}
	for sentinel, want := range cases {
		h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenOK}}, 0)

		h.svc.notifySyncFailure(context.Background(), h.connection(t), errors.Join(sentinel, errors.New("detail")))

		emails := h.notifier.emails()
		if len(emails) != 1 || emails[0].kind != want {
			t.Errorf("%v: want one %s email, got %+v", sentinel, want, emails)
		}
	}
}

func TestSync_ZeroCalendarsShouldSendAccessNotGrantedEmail(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenOK}}, 0)

	_ = h.cycle(t)

	h.assertEmails(t, "zero calendars", 1)
	h.assertAllEmailsAre(t, emailAccessNotGranted)
}

// seedHostOnly seeds a host and removes the connection seedHostAndConnection
// creates, leaving a host with no calendar connections.
func seedHostOnly(t *testing.T, cal *CalendarService) *models.Host {
	t.Helper()
	host, conn := seedHostAndConnection(t, cal.repos, models.CalendarProviderGoogle, "tok", "")
	if err := cal.repos.Calendar.Delete(context.Background(), conn.ID); err != nil {
		t.Fatalf("delete seeded connection: %v", err)
	}
	return host
}

func connectGoogleWithGrantedScope(t *testing.T, scopeJSON string) (*CalendarService, *models.Host, error) {
	t.Helper()
	fake := &fakeGoogle{tokenReplies: []tokenReply{{http.StatusOK,
		`{"access_token":"at","refresh_token":"rt","expires_in":3600` + scopeJSON + `}`}}}
	_, cal := newGoogleFakeCalendarService(t, fake.handler())
	host := seedHostOnly(t, cal)

	_, err := cal.ConnectGoogleCalendar(context.Background(), GoogleCalendarConnectInput{
		HostID: host.ID, AuthCode: "code", RedirectURI: "http://test/cb",
	})
	return cal, host, err
}

func TestConnectGoogleCalendar_WithoutCalendarReadScopeShouldFailAndCreateNothing(t *testing.T) {
	cases := map[string]string{
		"events only (prod case)": `,"scope":"https://www.googleapis.com/auth/calendar.events"`,
		"prefix of readonly":      `,"scope":"https://www.googleapis.com/auth/calendar.readonlyX openid"`,
		"scope field absent":      ``,
	}
	for name, scopeJSON := range cases {
		cal, host, err := connectGoogleWithGrantedScope(t, scopeJSON)

		if !errors.Is(err, ErrCalendarScope) {
			t.Errorf("%s: want ErrCalendarScope, got %v", name, err)
		}
		conns, lerr := cal.repos.Calendar.GetByHostID(context.Background(), host.ID)
		if lerr != nil {
			t.Fatalf("list connections: %v", lerr)
		}
		if len(conns) != 0 {
			t.Errorf("%s: want no calendar_connections rows, got %d", name, len(conns))
		}
	}
}

func TestConnectGoogleCalendar_WithCalendarReadScopeShouldCreateConnection(t *testing.T) {
	cases := map[string]string{
		"readonly + events": `,"scope":"https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.readonly"`,
		"full calendar":     `,"scope":"https://www.googleapis.com/auth/calendar"`,
	}
	for name, scopeJSON := range cases {
		cal, host, err := connectGoogleWithGrantedScope(t, scopeJSON)

		if err != nil {
			t.Errorf("%s: want success, got %v", name, err)
		}
		conns, _ := cal.repos.Calendar.GetByHostID(context.Background(), host.ID)
		if len(conns) != 1 {
			t.Errorf("%s: want one calendar connection, got %d", name, len(conns))
		}
	}
}

func TestSyncAll_ScopeBackoffShouldKeepExistingCalendarsFailedUntilRelistSucceeds(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: calendarListScopeInsufficient}
	h := newSyncHarness(t, fake, 2) // freeBusy answers 200 by default
	clock := &fakeClock{t: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	h.svc.now = clock.now

	// First cycle: scope 403.
	h.svc.syncAllCalendars()
	h.assertConnectionFailedWith(t, "Calendar access not granted")
	h.assertEmails(t, "first cycle", 1)

	// Cycles inside the backoff: no re-list, no freeBusy, status stays failed.
	for i := 0; i < 4; i++ {
		clock.advance(15 * time.Minute)
		h.svc.syncAllCalendars()
		h.assertConnectionFailedWith(t, "Calendar access not granted")
	}
	h.assertCalendarListHits(t, "cycles within backoff", 1)
	if got := fake.freeBusyHits.Load(); got != 0 {
		t.Errorf("within backoff: want syncCalendar skipped (no freeBusy), got %d hits", got)
	}
	h.assertEmails(t, "cycles within backoff", 1)

	// After the backoff: 403 again, still one email.
	clock.advance(24 * time.Hour)
	h.svc.syncAllCalendars()
	h.assertCalendarListHits(t, "after first backoff", 2)
	h.assertConnectionFailedWith(t, "Calendar access not granted")
	h.assertEmails(t, "after first backoff", 1)

	// Inside the second backoff: still skipped.
	clock.advance(15 * time.Minute)
	h.svc.syncAllCalendars()
	h.assertConnectionFailedWith(t, "Calendar access not granted")
	if got := fake.freeBusyHits.Load(); got != 0 {
		t.Errorf("within second backoff: want no freeBusy, got %d hits", got)
	}

	// Access granted: next re-list after the backoff succeeds, sync runs.
	fake.calendarListReply = tokenReply{http.StatusOK, `{"items":[{"id":"a@example.com","summary":"a","primary":true,"accessRole":"owner"},{"id":"b@example.com","summary":"b","accessRole":"owner"}]}`}
	clock.advance(24 * time.Hour)
	h.svc.syncAllCalendars()
	h.assertCalendarListHits(t, "after recovery", 3)
	if got := fake.freeBusyHits.Load(); got == 0 {
		t.Errorf("after recovery: want syncCalendar to run (freeBusy hit), got none")
	}
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusSynced {
		t.Errorf("after recovery: want synced, got %s", got)
	}
	h.assertEmails(t, "after recovery", 1)

	// Scope state cleared: the next cycle (re-list not yet due) syncs normally.
	clock.advance(15 * time.Minute)
	h.svc.syncAllCalendars()
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusSynced {
		t.Errorf("cycle after recovery: want synced, got %s", got)
	}
}
