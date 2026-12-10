package services

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/repository"
)

// Kinds of email recordingSyncNotifier distinguishes.
const (
	emailSyncFailed       = "sync_failed"
	emailAccessNotGranted = "access_not_granted"
)

type syncFailedEmail struct {
	kind, hostID, calendarName, errMsg string
}

// recordingSyncNotifier captures calendarSyncNotifier calls.
type recordingSyncNotifier struct {
	mu   sync.Mutex
	sent []syncFailedEmail
}

func (r *recordingSyncNotifier) SendCalendarSyncFailed(_ context.Context, host *models.Host, calendarName, errMsg string) {
	r.record(syncFailedEmail{emailSyncFailed, host.ID, calendarName, errMsg})
}

func (r *recordingSyncNotifier) SendCalendarAccessNotGranted(_ context.Context, host *models.Host, calendarName string) {
	r.record(syncFailedEmail{emailAccessNotGranted, host.ID, calendarName, ""})
}

func (r *recordingSyncNotifier) record(e syncFailedEmail) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, e)
}

func (r *recordingSyncNotifier) emails() []syncFailedEmail {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]syncFailedEmail(nil), r.sent...)
}

// syncHarness wires a CalendarSyncService to the fake Google server with a
// recording notifier and a seeded, previously-synced Google connection.
type syncHarness struct {
	repos    *repository.Repositories
	svc      *CalendarSyncService
	notifier *recordingSyncNotifier
	fake     *fakeGoogle
	connID   string
}

func newSyncHarness(t *testing.T, fake *fakeGoogle, nCalendars int) *syncHarness {
	t.Helper()
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	_, conn := seedExpiredGoogleConnection(t, repos, nCalendars)
	if err := repos.Calendar.UpdateSyncStatus(context.Background(), conn.ID, models.CalendarSyncStatusSynced, "", nil); err != nil {
		t.Fatalf("mark synced: %v", err)
	}
	notifier := &recordingSyncNotifier{}
	svc := NewCalendarSyncService(cal, nil, repos)
	svc.email = notifier
	return &syncHarness{repos: repos, svc: svc, notifier: notifier, fake: fake, connID: conn.ID}
}

// connection reloads the connection row as the sync loop would see it.
func (h *syncHarness) connection(t *testing.T) *models.CalendarConnection {
	t.Helper()
	conn, err := h.repos.Calendar.GetByID(context.Background(), h.connID)
	if err != nil || conn == nil {
		t.Fatalf("reload connection: %v", err)
	}
	return conn
}

// cycle runs one sync-loop iteration for the connection, with the
// background sync's permission to retry token refreshes.
func (h *syncHarness) cycle(t *testing.T) error {
	t.Helper()
	return h.svc.syncCalendar(withTokenRetry(context.Background()), h.connection(t))
}

// expireToken forces the next cycle to refresh the token again.
func (h *syncHarness) expireToken(t *testing.T) {
	t.Helper()
	conn := h.connection(t)
	conn.TokenExpiry = nil
	if err := h.repos.Calendar.Update(context.Background(), conn); err != nil {
		t.Fatalf("expire token: %v", err)
	}
}

func (h *syncHarness) assertNoFailedStatus(t *testing.T) {
	t.Helper()
	if got := h.connection(t).SyncStatus; got == models.CalendarSyncStatusFailed {
		t.Errorf("connection status: want not failed, got %s", got)
	}
	pcs, err := h.repos.ProviderCalendar.GetByConnectionID(context.Background(), h.connID)
	if err != nil {
		t.Fatalf("load provider calendars: %v", err)
	}
	for _, pc := range pcs {
		if pc.SyncStatus == models.CalendarSyncStatusFailed {
			t.Errorf("provider calendar %s: want not failed, got %s", pc.ProviderCalendarID, pc.SyncStatus)
		}
	}
}

func TestSync_TokenServerErrorShouldNotMarkFailedOrEmail(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}, 1)

	err := h.cycle(t)

	if !errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want ErrCalendarTransient, got %v", err)
	}
	h.assertNoFailedStatus(t)
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusSynced {
		t.Errorf("connection status: want previous status synced kept, got %s", got)
	}
	if n := len(h.notifier.emails()); n != 0 {
		t.Errorf("want no emails, got %d", n)
	}
	if got := h.fake.tokenHits.Load(); got != 3 {
		t.Errorf("want 3 token endpoint hits, got %d", got)
	}
}

func TestSync_TokenRecoversOnRetryShouldMarkSynced(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable, tokenOK}}, 1)
	if err := h.repos.Calendar.UpdateSyncStatus(context.Background(), h.connID, models.CalendarSyncStatusUnknown, "", nil); err != nil {
		t.Fatal(err)
	}

	if err := h.cycle(t); err != nil {
		t.Fatalf("want success within one cycle, got %v", err)
	}
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusSynced {
		t.Errorf("want connection synced, got %s", got)
	}
	if n := len(h.notifier.emails()); n != 0 {
		t.Errorf("want no emails, got %d", n)
	}
}

func TestSync_TokenInvalidGrantShouldMarkFailedAndEmailOnce(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenInvalidGrnt}}, 1)

	err := h.cycle(t)

	if !errors.Is(err, ErrCalendarAuth) {
		t.Fatalf("want ErrCalendarAuth, got %v", err)
	}
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusFailed {
		t.Errorf("want connection failed, got %s", got)
	}
	emails := h.notifier.emails()
	if len(emails) != 1 || emails[0].kind != emailSyncFailed || !strings.Contains(emails[0].errMsg, "reconnect") {
		t.Errorf("want exactly one sync-failed reconnect email, got %+v", emails)
	}
	if got := h.fake.tokenHits.Load(); got != 1 {
		t.Errorf("want 1 token endpoint hit (no retry), got %d", got)
	}
}

func TestSync_TokenLevelFailureShouldStopIteratingProviderCalendars(t *testing.T) {
	cases := map[string]struct {
		reply   tokenReply
		maxHits int32
	}{
		"transient": {tokenUnavailable, 3},
		"auth":      {tokenInvalidGrnt, 1},
	}
	for name, tc := range cases {
		h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tc.reply}}, 3)

		_ = h.cycle(t)

		if got := h.fake.tokenHits.Load(); got > tc.maxHits {
			t.Errorf("%s: want at most %d token endpoint hits for 3 provider calendars, got %d", name, tc.maxHits, got)
		}
	}
}

func TestSync_FreeBusyServerErrorShouldBeTransient(t *testing.T) {
	fake := &fakeGoogle{
		tokenReplies:  []tokenReply{tokenOK},
		freeBusyReply: tokenReply{http.StatusServiceUnavailable, `{"error":{"code":503,"message":"Backend Error"}}`},
	}
	h := newSyncHarness(t, fake, 2)

	err := h.cycle(t)

	if !errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want ErrCalendarTransient, got %v", err)
	}
	h.assertNoFailedStatus(t)
	if n := len(h.notifier.emails()); n != 0 {
		t.Errorf("want no emails, got %d", n)
	}
}

func TestGetBusyTimes_TransientFreeBusyFailureShouldNotMarkProviderCalendarsFailed(t *testing.T) {
	fake := &fakeGoogle{
		tokenReplies:  []tokenReply{tokenOK},
		freeBusyReply: tokenReply{http.StatusServiceUnavailable, `{}`},
	}
	h := newSyncHarness(t, fake, 2)
	conn := h.connection(t)

	now := time.Now()
	if _, err := h.svc.calendar.GetBusyTimes(context.Background(), conn.HostID, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("GetBusyTimes: %v", err)
	}

	h.assertNoFailedStatus(t)
}

func TestSyncCalendarLegacy_TransientFailureShouldKeepStatusAndReturnError(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}
	h := newSyncHarness(t, fake, 0)

	err := h.svc.calendar.SyncCalendar(context.Background(), h.connection(t))

	if !errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want ErrCalendarTransient returned, got %v", err)
	}
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusSynced {
		t.Errorf("want previous status synced kept, got %s", got)
	}
}

func TestSync_ConsecutiveTransientCyclesShouldAlertOnceAtThreshold(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}
	h := newSyncHarness(t, fake, 1)

	for i := 1; i <= 2; i++ {
		_ = h.cycle(t)
		if n := len(h.notifier.emails()); n != 0 {
			t.Fatalf("after transient cycle %d: want no emails, got %d", i, n)
		}
		h.assertNoFailedStatus(t)
	}

	_ = h.cycle(t)
	emails := h.notifier.emails()
	if len(emails) != 1 || emails[0].kind != emailSyncFailed || !strings.Contains(emails[0].errMsg, "unreachable") {
		t.Fatalf("after 3rd transient cycle: want exactly one unreachable email, got %+v", emails)
	}
	conn := h.connection(t)
	if conn.SyncStatus != models.CalendarSyncStatusFailed || !strings.Contains(conn.SyncError, "45+ minutes") {
		t.Errorf("after 3rd transient cycle: want failed with outage message, got %s %q", conn.SyncStatus, conn.SyncError)
	}

	_ = h.cycle(t)
	if n := len(h.notifier.emails()); n != 1 {
		t.Errorf("after 4th transient cycle: want still one email, got %d", n)
	}
}

func TestSync_SuccessAfterTransientOutageShouldResetCounter(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{
		tokenUnavailable, tokenUnavailable, tokenUnavailable, // cycle 1
		tokenUnavailable, tokenUnavailable, tokenUnavailable, // cycle 2
		tokenUnavailable, tokenUnavailable, tokenUnavailable, // cycle 3 -> alert
		tokenOK,          // cycle 4 -> recovers
		tokenUnavailable, // cycle 5 -> transient again
	}}
	h := newSyncHarness(t, fake, 1)

	for i := 0; i < 3; i++ {
		_ = h.cycle(t)
	}
	if n := len(h.notifier.emails()); n != 1 {
		t.Fatalf("want one outage email after 3 transient cycles, got %d", n)
	}

	if err := h.cycle(t); err != nil {
		t.Fatalf("recovery cycle: %v", err)
	}
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusSynced {
		t.Errorf("after recovery: want synced, got %s", got)
	}

	h.expireToken(t)
	if err := h.cycle(t); !errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want a transient failure after recovery, got %v", err)
	}
	if n := len(h.notifier.emails()); n != 1 {
		t.Errorf("single transient after recovery: want no new email (total 1), got %d", n)
	}
	h.assertNoFailedStatus(t)

	// Counter restarted at the recovery: two more transients reach the
	// threshold again and alert a second time.
	_ = h.cycle(t)
	_ = h.cycle(t)
	if n := len(h.notifier.emails()); n != 2 {
		t.Errorf("new outage of 3 cycles after recovery: want a second email (total 2), got %d", n)
	}
}

func TestSyncAllCalendars_ShouldReportTransientFailuresSeparately(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}, 1)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	h.svc.syncAllCalendars()

	if !strings.Contains(buf.String(), "Sync complete: 0 succeeded, 0 failed, 1 transient") {
		t.Errorf("want summary line counting the transient failure separately, got log:\n%s", buf.String())
	}
}
