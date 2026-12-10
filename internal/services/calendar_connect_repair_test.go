package services

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/meet-when/meet-when/internal/models"
)

func connectGoogle(t *testing.T, cal *CalendarService, hostID string) (*models.CalendarConnection, error) {
	t.Helper()
	return cal.ConnectGoogleCalendar(context.Background(), GoogleCalendarConnectInput{
		HostID: hostID, AuthCode: "code", RedirectURI: "http://test/cb",
	})
}

func TestConnectGoogleCalendar_ShouldRepairAccessBlockedConnectionInPlace(t *testing.T) {
	cal, _, host, blocked := reconnectFixture(t, scopeReadAndEvents)

	got, err := connectGoogle(t, cal, host.ID)

	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if got == nil || got.ID != blocked.ID {
		t.Errorf("want the blocked connection %s returned, got %+v", blocked.ID, got)
	}
	assertConnectionCount(t, cal, host.ID, 1)
	repaired := reloadConnection(t, cal, blocked.ID)
	if repaired.AccessToken != "new-at" || repaired.RefreshToken != "new-rt" {
		t.Errorf("want new tokens on the blocked row, got access=%q refresh=%q", repaired.AccessToken, repaired.RefreshToken)
	}
	if repaired.SyncStatus != models.CalendarSyncStatusSynced || repaired.SyncError != "" {
		t.Errorf("want synced with no error, got %s %q", repaired.SyncStatus, repaired.SyncError)
	}
	pcs, _ := cal.repos.ProviderCalendar.GetByConnectionID(context.Background(), blocked.ID)
	if len(pcs) != 2 {
		t.Errorf("want 2 calendars listed into the repaired connection, got %d", len(pcs))
	}
}

func TestConnectGoogleCalendar_WithHealthyConnectionShouldCreateAnother(t *testing.T) {
	fake := &fakeGoogle{
		tokenReplies:      []tokenReply{codeExchangeReply(scopeReadAndEvents)},
		calendarListReply: tokenReply{http.StatusOK, twoCalendarsList},
	}
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	host, healthy := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "old-at", "")
	if err := repos.Calendar.UpdateSyncStatus(context.Background(), healthy.ID, models.CalendarSyncStatusSynced, "", nil); err != nil {
		t.Fatalf("mark synced: %v", err)
	}

	got, err := connectGoogle(t, cal, host.ID)

	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if got == nil || got.ID == healthy.ID {
		t.Errorf("want a new connection, got %+v", got)
	}
	assertConnectionCount(t, cal, host.ID, 2)
	if kept := reloadConnection(t, cal, healthy.ID); kept.AccessToken != "old-at" {
		t.Errorf("want healthy connection untouched, got access=%q", kept.AccessToken)
	}
}

func TestConnectGoogleCalendar_WithSeveralBlockedShouldRepairOnlyTheOldest(t *testing.T) {
	cal, _, host, newer := reconnectFixture(t, scopeReadAndEvents)
	ctx := context.Background()
	older := &models.CalendarConnection{
		ID: uuid.New().String(), HostID: host.ID, Provider: models.CalendarProviderGoogle,
		Name: "Older", AccessToken: "older-at", RefreshToken: "older-rt",
		CreatedAt: models.NewSQLiteTime(time.Now().Add(-48 * time.Hour)), UpdatedAt: models.Now(),
	}
	if err := cal.repos.Calendar.Create(ctx, older); err != nil {
		t.Fatalf("create older: %v", err)
	}
	if err := cal.repos.Calendar.UpdateSyncStatus(ctx, older.ID, models.CalendarSyncStatusFailed, NoCalendarsMessage, nil); err != nil {
		t.Fatalf("mark older failed: %v", err)
	}

	got, err := connectGoogle(t, cal, host.ID)

	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if got == nil || got.ID != older.ID {
		t.Errorf("want the oldest blocked connection %s repaired, got %+v", older.ID, got)
	}
	assertConnectionCount(t, cal, host.ID, 2)
	if r := reloadConnection(t, cal, older.ID); r.AccessToken != "new-at" || r.SyncStatus != models.CalendarSyncStatusSynced {
		t.Errorf("want oldest repaired, got access=%q status=%s", r.AccessToken, r.SyncStatus)
	}
	if r := reloadConnection(t, cal, newer.ID); r.AccessToken != "old-at" || !CalendarAccessNotGranted(r) {
		t.Errorf("want newer blocked connection left as is, got access=%q status=%s %q", r.AccessToken, r.SyncStatus, r.SyncError)
	}
}
