package services

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/models"
)

const emptyMultistatus = `<?xml version="1.0" encoding="utf-8"?><multistatus xmlns="DAV:"></multistatus>`

// newCalDAVFake starts an httptest CalDAV server running handler and returns
// a CalendarService using its client plus a seeded connection pointing at it.
func newCalDAVFake(t *testing.T, provider models.CalendarProvider, handler http.Handler) (*CalendarService, *models.CalendarConnection) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	_, repos, cal := setupServiceTestDB(t)
	cal.httpClient = srv.Client()
	_, conn := seedHostAndConnection(t, repos, provider, "", srv.URL+"/dav/")
	return cal, conn
}

func replyingStatus(status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("upstream says no"))
	})
}

func TestGetCalDAVBusyTimes_ShouldReturnTransientErrorOnRetryableStatus(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusBadGateway, http.StatusTooManyRequests, http.StatusRequestTimeout} {
		cal, conn := newCalDAVFake(t, models.CalendarProviderICloud, replyingStatus(status))
		now := time.Now()

		_, err := cal.getCalDAVBusyTimes(context.Background(), conn, now, now.Add(time.Hour))

		if !errors.Is(err, ErrCalendarTransient) || errors.Is(err, ErrCalendarAuth) {
			t.Errorf("status %d: want transient (not auth) error, got %v", status, err)
		}
	}
}

func TestGetCalDAVBusyTimes_ShouldReturnTransientErrorOnTransportFailureAndTimeout(t *testing.T) {
	now := time.Now()

	cal, conn := newCalDAVFake(t, models.CalendarProviderCalDAV, replyingStatus(http.StatusMultiStatus))
	conn.CalDAVURL = "http://127.0.0.1:1/dav/" // nothing listens on port 1
	if _, err := cal.getCalDAVBusyTimes(context.Background(), conn, now, now.Add(time.Hour)); !errors.Is(err, ErrCalendarTransient) {
		t.Errorf("connection refused: want ErrCalendarTransient, got %v", err)
	}

	release := make(chan struct{})
	cal, conn = newCalDAVFake(t, models.CalendarProviderICloud, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	t.Cleanup(func() { close(release) })
	cal.httpClient.Timeout = 50 * time.Millisecond
	if _, err := cal.getCalDAVBusyTimes(context.Background(), conn, now, now.Add(time.Hour)); !errors.Is(err, ErrCalendarTransient) {
		t.Errorf("client timeout: want ErrCalendarTransient, got %v", err)
	}
}

func TestRefreshCalDAVCalendarList_ShouldReturnTransientErrorOnRetryableStatus(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		cal, conn := newCalDAVFake(t, models.CalendarProviderICloud, replyingStatus(status))

		_, err := cal.refreshCalDAVCalendarList(context.Background(), conn)

		if !errors.Is(err, ErrCalendarTransient) {
			t.Errorf("status %d: want ErrCalendarTransient, got %v", status, err)
		}
	}
}

func TestRefreshCalDAVCalendarList_TransientDiscoveryFailureShouldNotFallBackToConnectionURL(t *testing.T) {
	// Discovery (Depth 0) is unavailable; the listing (Depth 1) answers empty.
	cal, conn := newCalDAVFake(t, models.CalendarProviderICloud, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Depth") == "0" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(emptyMultistatus))
	}))
	ctx := context.Background()
	if _, err := cal.repos.ProviderCalendar.UpsertFromProvider(ctx, conn.ID, conn.CalDAVURL+"work/", "Work", "", true, true); err != nil {
		t.Fatalf("seed provider calendar: %v", err)
	}

	_, err := cal.refreshCalDAVCalendarList(ctx, conn)

	if !errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want ErrCalendarTransient, got %v", err)
	}
	pcs, _ := cal.repos.ProviderCalendar.GetByConnectionID(ctx, conn.ID)
	if len(pcs) != 1 || pcs[0].Name != "Work" {
		t.Errorf("want existing calendars kept on transient discovery failure, got %+v", pcs)
	}
}

func TestSyncAll_CalDAVOutageShouldAlertOnlyAtThresholdWithProviderNeutralMessage(t *testing.T) {
	var hits atomic.Int32
	cal, conn := newCalDAVFake(t, models.CalendarProviderICloud, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	ctx := context.Background()
	if _, err := cal.repos.ProviderCalendar.UpsertFromProvider(ctx, conn.ID, conn.CalDAVURL, "Home", "", true, true); err != nil {
		t.Fatalf("seed provider calendar: %v", err)
	}
	if err := cal.repos.Calendar.UpdateSyncStatus(ctx, conn.ID, models.CalendarSyncStatusSynced, "", nil); err != nil {
		t.Fatalf("mark synced: %v", err)
	}
	notifier := &recordingSyncNotifier{}
	svc := NewCalendarSyncService(cal, nil, cal.repos)
	svc.email = notifier

	for i := 1; i <= 2; i++ {
		svc.syncAllCalendars()
		if got := reloadConnection(t, cal, conn.ID); got.SyncStatus == models.CalendarSyncStatusFailed {
			t.Fatalf("cycle %d: want not failed, got %q", i, got.SyncError)
		}
		if n := len(notifier.emails()); n != 0 {
			t.Fatalf("cycle %d: want no email, got %d", i, n)
		}
	}
	svc.syncAllCalendars()

	got := reloadConnection(t, cal, conn.ID)
	if got.SyncStatus != models.CalendarSyncStatusFailed || !strings.Contains(got.SyncError, "unreachable") || strings.Contains(got.SyncError, "Google") {
		t.Errorf("after threshold: want failed with provider-neutral outage message, got %s %q", got.SyncStatus, got.SyncError)
	}
	if emails := notifier.emails(); len(emails) != 1 || strings.Contains(emails[0].errMsg, "Google") {
		t.Errorf("after threshold: want one provider-neutral outage email, got %+v", emails)
	}
	if hits.Load() == 0 {
		t.Error("want the fake CalDAV server to be called")
	}
}

func TestRefreshCalDAVCalendarList_ShouldReturnTransientErrorOnClientTimeout(t *testing.T) {
	release := make(chan struct{})
	cal, conn := newCalDAVFake(t, models.CalendarProviderICloud, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	t.Cleanup(func() { close(release) })
	cal.httpClient.Timeout = 50 * time.Millisecond

	done := make(chan error, 1)
	go func() {
		_, err := cal.refreshCalDAVCalendarList(context.Background(), conn)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCalendarTransient) {
			t.Errorf("want ErrCalendarTransient on PROPFIND timeout, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PROPFIND ignored the service HTTP client's timeout")
	}
}
