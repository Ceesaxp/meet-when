package services

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/models"
)

var calendarListUnavailable = tokenReply{http.StatusServiceUnavailable, `{"error":{"code":503}}`}

func (h *syncHarness) assertLastEmailIs(t *testing.T, phase, kind string) {
	t.Helper()
	emails := h.notifier.emails()
	if len(emails) == 0 || emails[len(emails)-1].kind != kind {
		t.Errorf("%s: want the last email to be %s, got %+v", phase, kind, emails)
	}
}

func TestSyncAll_ScopeFailureAfterOutageAlertShouldSendAccessEmailOnce(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: calendarListUnavailable}
	h := newSyncHarness(t, fake, 1)
	clock := &fakeClock{t: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	h.svc.now = clock.now

	// Google is unreachable for three cycles: the outage alert marks the
	// connection failed and sends the sync-failed email.
	for i := 0; i < 3; i++ {
		h.svc.syncAllCalendars()
		clock.advance(15 * time.Minute)
	}
	h.assertConnectionFailedWith(t, "unreachable")
	h.assertEmails(t, "outage threshold", 1)
	h.assertAllEmailsAre(t, emailSyncFailed)

	// Google recovers, but the grant lacks calendar read access.
	fake.calendarListReply = calendarListScopeInsufficient
	h.svc.syncAllCalendars()
	h.assertConnectionFailedWith(t, "Calendar access not granted")
	h.assertEmails(t, "scope 403 after outage", 2)
	h.assertLastEmailIs(t, "scope 403 after outage", emailAccessNotGranted)

	// Cycles within the backoff, after it expires, and after a restart
	// send nothing more.
	for i := 0; i < 4; i++ {
		clock.advance(15 * time.Minute)
		h.svc.syncAllCalendars()
	}
	clock.advance(24 * time.Hour)
	h.svc.syncAllCalendars()
	restarted := NewCalendarSyncService(h.svc.calendar, nil, h.repos)
	restarted.email = h.notifier
	restarted.syncAllCalendars()
	h.assertCalendarListHits(t, "after backoff and restart", 6)
	h.assertEmails(t, "after backoff and restart", 2)
}

func TestSync_NoCalendarsAfterOutageAlertShouldSendAccessEmailOnce(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenOK}}, 0)
	if err := h.repos.Calendar.UpdateSyncStatus(context.Background(), h.connID, models.CalendarSyncStatusFailed, transientOutageMessage(models.CalendarProviderGoogle), nil); err != nil {
		t.Fatalf("mark failed for outage: %v", err)
	}

	_ = h.cycle(t)
	h.assertEmails(t, "no calendars after outage", 1)
	h.assertAllEmailsAre(t, emailAccessNotGranted)

	_ = h.cycle(t)
	h.assertEmails(t, "next cycle", 1)
}

func TestSync_OtherFailureOnAlreadyFailedConnectionShouldNotEmail(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenInvalidGrnt}}, 1)
	if err := h.repos.Calendar.UpdateSyncStatus(context.Background(), h.connID, models.CalendarSyncStatusFailed, transientOutageMessage(models.CalendarProviderGoogle), nil); err != nil {
		t.Fatalf("mark failed for outage: %v", err)
	}

	_ = h.cycle(t)

	h.assertEmails(t, "auth failure on failed connection", 0)
}

// A manual Refresh that hits the scope 403 writes the access-not-granted
// status itself, so the dashboard banner shows at once. The background cycle
// then finds the connection already access-blocked and sends no email: the
// host has already seen the banner. Accepted trade-off.
func TestSyncAll_AfterManualRefreshScopeFailureShouldNotEmail(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: calendarListScopeInsufficient}
	h := newSyncHarness(t, fake, 2)

	_ = refreshConnection(t, h)
	h.assertConnectionFailedWith(t, "Calendar access not granted")

	h.svc.syncAllCalendars()

	h.assertConnectionFailedWith(t, "Calendar access not granted")
	h.assertEmails(t, "background cycle after manual refresh", 0)
}
