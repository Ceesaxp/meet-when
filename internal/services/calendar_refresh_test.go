package services

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/meet-when/meet-when/internal/models"
)

func refreshConnection(t *testing.T, h *syncHarness) error {
	t.Helper()
	conn := h.connection(t)
	return h.svc.calendar.RefreshConnection(context.Background(), conn.HostID, conn.ID)
}

func TestRefreshConnection_ScopeErrorOnRelistShouldMarkFailedAndSkipSync(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: calendarListScopeInsufficient}
	h := newSyncHarness(t, fake, 2) // freeBusy answers 200 by default

	err := refreshConnection(t, h)

	if !errors.Is(err, ErrCalendarScope) {
		t.Fatalf("want ErrCalendarScope, got %v", err)
	}
	if conn := h.connection(t); conn.SyncStatus != models.CalendarSyncStatusFailed || conn.SyncError != ScopeNotGrantedMessage {
		t.Errorf("want failed with %q, got %s %q", ScopeNotGrantedMessage, conn.SyncStatus, conn.SyncError)
	}
	if got := fake.freeBusyHits.Load(); got != 0 {
		t.Errorf("want sync skipped after scope error (no freeBusy), got %d hits", got)
	}
}

func TestRefreshConnection_TransientErrorOnRelistShouldLeaveStatusAndSkipSync(t *testing.T) {
	cases := map[string]*fakeGoogle{
		"token 503":        {tokenReplies: []tokenReply{tokenUnavailable}},
		"calendarList 503": {tokenReplies: []tokenReply{tokenOK}, calendarListReply: tokenReply{http.StatusServiceUnavailable, `{}`}},
	}
	for name, fake := range cases {
		t.Run(name, func(t *testing.T) {
			h := newSyncHarness(t, fake, 0) // zero calendars: a sync would mark it failed

			err := refreshConnection(t, h)

			if !errors.Is(err, ErrCalendarTransient) {
				t.Fatalf("want ErrCalendarTransient, got %v", err)
			}
			if conn := h.connection(t); conn.SyncStatus != models.CalendarSyncStatusSynced || conn.SyncError != "" {
				t.Errorf("want previous synced status kept, got %s %q", conn.SyncStatus, conn.SyncError)
			}
			if got := fake.tokenHits.Load(); got > 1 {
				t.Errorf("manual refresh is interactive: want at most 1 token hit, got %d", got)
			}
		})
	}
}

func TestRefreshConnection_SuccessfulRelistShouldSync(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}, calendarListReply: tokenReply{http.StatusOK, twoCalendarsList}}
	h := newSyncHarness(t, fake, 0)

	if err := refreshConnection(t, h); err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if got := fake.freeBusyHits.Load(); got == 0 {
		t.Error("want sync to run after re-list (freeBusy hit), got none")
	}
	if got := h.connection(t).SyncStatus; got != models.CalendarSyncStatusSynced {
		t.Errorf("want synced, got %s", got)
	}
}

func TestRefreshConnection_OtherRelistErrorShouldStillSync(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenOK}} // calendarList answers 404
	h := newSyncHarness(t, fake, 2)

	if err := refreshConnection(t, h); err != nil {
		t.Fatalf("want sync over existing calendars to succeed, got %v", err)
	}
	if got := fake.freeBusyHits.Load(); got == 0 {
		t.Error("want sync to run despite non-scope, non-transient re-list error")
	}
}

func TestRefreshConnection_UnknownConnectionShouldBeNotFound(t *testing.T) {
	h := newSyncHarness(t, &fakeGoogle{tokenReplies: []tokenReply{tokenOK}}, 1)
	conn := h.connection(t)

	err := h.svc.calendar.RefreshConnection(context.Background(), "another-host", conn.ID)

	if !errors.Is(err, ErrCalendarNotFound) {
		t.Errorf("want ErrCalendarNotFound, got %v", err)
	}
}
