package services

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/models"
)

func TestSyncAll_TransientRelistOnZeroCalendarConnectionShouldAlertOnlyAtThreshold(t *testing.T) {
	cases := map[string]*fakeGoogle{
		"token 503":        {tokenReplies: []tokenReply{tokenUnavailable}},
		"calendarList 503": {tokenReplies: []tokenReply{tokenOK}, calendarListReply: tokenReply{http.StatusServiceUnavailable, `{"error":{"code":503}}`}},
	}
	for name, fake := range cases {
		t.Run(name, func(t *testing.T) {
			h := newSyncHarness(t, fake, 0)

			for i := 1; i <= 2; i++ {
				h.svc.syncAllCalendars()
				h.assertEmails(t, "transient re-list cycle", 0)
				if got := h.connection(t).SyncStatus; got == models.CalendarSyncStatusFailed {
					t.Fatalf("cycle %d: want connection not failed, got %s %q", i, got, h.connection(t).SyncError)
				}
			}

			h.svc.syncAllCalendars()
			h.assertEmails(t, "third transient re-list cycle", 1)
			h.assertAllEmailsAre(t, emailSyncFailed)
			if conn := h.connection(t); conn.SyncStatus != models.CalendarSyncStatusFailed || !strings.Contains(conn.SyncError, "unreachable") {
				t.Errorf("after threshold: want failed with outage message, got %s %q", conn.SyncStatus, conn.SyncError)
			}
		})
	}
}

func TestSync_TransientThresholdShouldNotOverwriteExistingFailure(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}, 1)
	const authMsg = "Authentication failed. Please reconnect your calendar."
	if err := h.repos.Calendar.UpdateSyncStatus(context.Background(), h.connID, models.CalendarSyncStatusFailed, authMsg, nil); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	for i := 0; i < 4; i++ {
		_ = h.cycle(t)
	}

	h.assertEmails(t, "transient cycles on failed connection", 0)
	if conn := h.connection(t); conn.SyncStatus != models.CalendarSyncStatusFailed || conn.SyncError != authMsg {
		t.Errorf("want existing failure kept (%q), got %s %q", authMsg, conn.SyncStatus, conn.SyncError)
	}
}

func TestSyncAll_ShouldPruneStateForConnectionsThatNoLongerExist(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: tokenReply{http.StatusOK, twoCalendarsList}}, 1)
	const gone = "deleted-connection"
	h.svc.transientFailures[gone] = 2
	h.svc.relistNotBefore[gone] = time.Now().Add(time.Hour)
	h.svc.lastRelisted[gone] = time.Now()

	h.svc.syncAllCalendars()

	if _, ok := h.svc.transientFailures[gone]; ok {
		t.Error("transientFailures: want entry for deleted connection pruned")
	}
	if _, ok := h.svc.relistNotBefore[gone]; ok {
		t.Error("relistNotBefore: want entry for deleted connection pruned")
	}
	if _, ok := h.svc.lastRelisted[gone]; ok {
		t.Error("lastRelisted: want entry for deleted connection pruned")
	}
	if _, ok := h.svc.lastRelisted[h.connID]; !ok {
		t.Error("lastRelisted: want entry for existing connection kept")
	}
}

func TestSyncAll_ShouldPruneStateWhenNoConnectionsRemain(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenOK}}, 1)
	h.svc.transientFailures[h.connID] = 1
	if err := h.repos.Calendar.Delete(context.Background(), h.connID); err != nil {
		t.Fatalf("delete connection: %v", err)
	}

	h.svc.syncAllCalendars()

	if n := len(h.svc.transientFailures); n != 0 {
		t.Errorf("want transientFailures emptied, got %d entries", n)
	}
}

func TestGetBusyTimes_TokenServerErrorShouldNotRetry(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}, 1)
	conn := h.connection(t)
	now := time.Now()

	if _, err := h.svc.calendar.GetBusyTimes(context.Background(), conn.HostID, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("GetBusyTimes: %v", err)
	}

	if got := h.fake.tokenHits.Load(); got != 1 {
		t.Errorf("public booking path: want exactly 1 token endpoint hit, got %d", got)
	}
}

func TestSyncAll_TokenServerErrorShouldRetryInBackgroundSync(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}, calendarListReply: tokenReply{http.StatusOK, twoCalendarsList}}, 1)

	h.svc.syncAllCalendars()

	if got := h.fake.tokenHits.Load(); got != 3 {
		t.Errorf("background sync: want 3 token endpoint hits, got %d", got)
	}
}

func TestStop_ShouldInterruptTokenRetryBackoff(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}, tokenHit: make(chan struct{}, 1)}
	h := newSyncHarness(t, fake, 1)
	h.svc.calendar.tokenRetryBackoff = []time.Duration{time.Hour, time.Hour}

	h.svc.Start()
	select {
	case <-fake.tokenHit:
	case <-time.After(5 * time.Second):
		t.Fatal("sync loop never requested a token")
	}

	stopped := make(chan struct{})
	go func() {
		h.svc.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return while the sync loop waited in token-retry backoff")
	}
}

// googleAPICallsUnderTest runs each Google Calendar API call that classifies
// response errors, against a fresh fake replying with status and body.
func googleAPICallsUnderTest() map[string]func(*CalendarService, *models.CalendarConnection) error {
	ctx := context.Background()
	now := time.Now()
	return map[string]func(*CalendarService, *models.CalendarConnection) error{
		"freeBusy single": func(cal *CalendarService, conn *models.CalendarConnection) error {
			_, err := cal.getGoogleBusyTimes(ctx, conn, now, now.Add(time.Hour))
			return err
		},
		"freeBusy multi": func(cal *CalendarService, conn *models.CalendarConnection) error {
			_, err := cal.getGoogleBusyTimesMulti(ctx, conn, []string{"a@example.com"}, now, now.Add(time.Hour))
			return err
		},
		"calendarList": func(cal *CalendarService, conn *models.CalendarConnection) error {
			_, err := cal.listGoogleCalendars(ctx, conn)
			return err
		},
	}
}

func TestGoogleAPICalls_ShouldClassifyErrorResponses(t *testing.T) {
	type verdict int
	const (
		transient verdict = iota
		scope
		auth
		plain
	)
	cases := []struct {
		name   string
		status int
		body   string
		want   verdict
	}{
		{"403 rateLimitExceeded", http.StatusForbidden, `{"error":{"code":403,"errors":[{"domain":"usageLimits","reason":"rateLimitExceeded"}]}}`, transient},
		{"403 userRateLimitExceeded", http.StatusForbidden, `{"error":{"code":403,"errors":[{"domain":"usageLimits","reason":"userRateLimitExceeded"}]}}`, transient},
		{"403 dailyLimitExceeded", http.StatusForbidden, `{"error":{"code":403,"errors":[{"domain":"usageLimits","reason":"dailyLimitExceeded"}]}}`, transient},
		{"403 quotaExceeded", http.StatusForbidden, `{"error":{"code":403,"errors":[{"domain":"usageLimits","reason":"quotaExceeded"}]}}`, transient},
		{"403 scope insufficient", http.StatusForbidden, googleScopeInsufficientBody, scope},
		{"403 insufficientPermissions", http.StatusForbidden, `{"error":{"errors":[{"reason":"insufficientPermissions"}]}}`, scope},
		{"401", http.StatusUnauthorized, `{}`, auth},
		{"404", http.StatusNotFound, `{"error":{"code":404,"message":"Not Found"}}`, plain},
		{"403 other", http.StatusForbidden, `{"error":{"errors":[{"reason":"forbidden"}]}}`, plain},
	}
	for callName, call := range googleAPICallsUnderTest() {
		for _, tc := range cases {
			repos, cal := newGoogleFakeCalendarService(t, googleAPIReplying(tc.status, tc.body))
			_, conn := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "tok", "")

			err := call(cal, conn)

			isT, isS, isA := errors.Is(err, ErrCalendarTransient), errors.Is(err, ErrCalendarScope), errors.Is(err, ErrCalendarAuth)
			var ok bool
			switch tc.want {
			case transient:
				ok = isT && !isS && !isA
			case scope:
				ok = isS && !isT && !isA
			case auth:
				ok = isA && !isT && !isS
			case plain:
				ok = err != nil && !isT && !isS && !isA &&
					strings.Contains(err.Error(), strconv.Itoa(tc.status)) && strings.Contains(err.Error(), tc.body)
			}
			if !ok {
				t.Errorf("%s %s: want verdict %d, got %v", callName, tc.name, tc.want, err)
			}
		}
	}
}

func TestSync_FreeBusyScopeErrorShouldMarkAccessNotGranted(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, freeBusyReply: calendarListScopeInsufficient}
	h := newSyncHarness(t, fake, 2)

	err := h.cycle(t)

	if !errors.Is(err, ErrCalendarScope) {
		t.Fatalf("want ErrCalendarScope, got %v", err)
	}
	if conn := h.connection(t); !CalendarAccessNotGranted(conn) || conn.SyncError != ScopeNotGrantedMessage {
		t.Errorf("want connection failed with %q, got %s %q", ScopeNotGrantedMessage, conn.SyncStatus, conn.SyncError)
	}
	if got := fake.freeBusyHits.Load(); got != 1 {
		t.Errorf("scope failure is connection-wide: want 1 freeBusy request, got %d", got)
	}
	h.assertEmails(t, "freeBusy scope 403", 1)
	h.assertAllEmailsAre(t, emailAccessNotGranted)
}

const wantNeutralNoCalendars = "No calendars found for this account. Please check the account and reconnect it."

func TestRefreshCalendarSync_NonGoogleZeroCalendarsShouldUseProviderNeutralMessage(t *testing.T) {
	for _, provider := range []models.CalendarProvider{models.CalendarProviderCalDAV, models.CalendarProviderICloud} {
		_, repos, cal := setupServiceTestDB(t)
		_, conn := seedHostAndConnection(t, repos, provider, "", "https://dav.example.com/")

		err := cal.RefreshCalendarSync(context.Background(), conn.HostID, conn.ID)

		if !errors.Is(err, ErrCalendarNoCalendars) {
			t.Fatalf("%s: want ErrCalendarNoCalendars, got %v", provider, err)
		}
		got := reloadConnection(t, cal, conn.ID)
		if got.SyncStatus != models.CalendarSyncStatusFailed || got.SyncError != wantNeutralNoCalendars {
			t.Errorf("%s: want failed with %q, got %s %q", provider, wantNeutralNoCalendars, got.SyncStatus, got.SyncError)
		}
	}
}
